package coordination

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	kubejson "k8s.io/apimachinery/pkg/util/json"
	"k8s.io/client-go/dynamic"
	"k8s.io/client-go/metadata"
	kubeclient "sigs.k8s.io/controller-runtime/pkg/client"

	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
)

// ErrNotDelivered means the handoff is not an assignment delivered to this
// cell under its own name, or it is being deleted. The worker sends nothing.
var ErrNotDelivered = errors.New("coordination: the handoff is not an assignment for this cell")

// Cell is one cell's view of its delivered handoffs. Execution is split by
// least privilege: a per-operation worker Job runs one assignment and can
// read only its own handoff; the observer is the only writer of handoff
// status, and reports only what the site store holds.
type Cell struct {
	CredentialMetadata   metadata.Interface
	ApprovalBMCNamespace string
	ApprovalProviders    map[string]kubeclient.Reader
	LaunchAccount        string
	KubernetesJournal    bool
	Enrollment           *site.MemberEnrollment
	memberLedger         string
	MemberHandoff        string
	approval             *approvalSelection
	ReadBoot             func(context.Context) (*CommissioningBoot, error)
	fixtureSeeds         bool // Enabled only by in-package tests; never configurable by a deployment.

	API       dynamic.Interface
	Namespace string
	Name      string
	Member    *site.MemberBinding
	Now       func() time.Time
	// Delivery reads the site enrollment's delivery declaration, once per
	// observer pass. An error publishes no declaration.
	Delivery func() ([]custody.OfferedMethod, error)
}

func (c *Cell) now() time.Time {
	if c.Now != nil {
		return c.Now().UTC()
	}
	return time.Now().UTC()
}

func (c *Cell) api() dynamic.ResourceInterface {
	return c.API.Resource(Resource).Namespace(c.Namespace)
}

// assignment validates one delivered assignment handoff.
func (c *Cell) assignment(object *unstructured.Unstructured) (site.Assignment, Spec, error) {
	spec, err := decode(object, nil)
	if err != nil || spec.Cell != c.Name || object.GetLabels()[CellLabel] != c.Name || object.GetLabels()[RoleLabel] != RoleAssignment || object.GetDeletionTimestamp() != nil {
		return site.Assignment{}, spec, ErrNotDelivered
	}
	var assignment site.Assignment
	if err := json.Unmarshal([]byte(spec.AssignmentJSON), &assignment); err != nil || assignment.Device != spec.Device || object.GetName() != AssignmentName(assignment) {
		return site.Assignment{}, spec, ErrNotDelivered
	}
	// The handoff names a payload object exactly when the admitted inputs
	// name a payload, and only under its derived name.
	want := ""
	if assignment.Sealed() != nil {
		want = PayloadName(assignment)
	}
	if _, obsolete := assignment.Snapshot.Extra[custody.LegacyRunningHostApprovalUIDKey]; obsolete {
		return site.Assignment{}, spec, ErrNotDelivered
	}
	if spec.Payload != want {
		return site.Assignment{}, spec, ErrNotDelivered
	}
	if c.Member != nil && (c.Member.Cell != c.Name || !c.Member.Accepts(assignment)) {
		return site.Assignment{}, spec, ErrNotDelivered
	}
	if c.approval != nil {
		if c.MemberHandoff != object.GetName() || c.Namespace != object.GetNamespace() || c.approval.uid != string(object.GetUID()) || c.approval.digest != Digest(spec.AssignmentJSON) || c.Enrollment == nil || *c.Enrollment != c.approval.entry || c.Member == nil || *c.Member != c.approval.entry.Binding {
			return site.Assignment{}, spec, ErrNotDelivered
		}
	} else if e := c.Enrollment; e != nil && (c.Member == nil || *c.Member != e.RetainedBinding() || !e.AcceptsSnapshot(assignment)) {
		return site.Assignment{}, spec, ErrNotDelivered
	}
	return assignment, spec, nil
}

// SelectMember treats a delivered name as a lookup hint, never as enrollment.
func (c *Cell) SelectMember(ctx context.Context, name, ledger, root, project string, observer bool) (*site.Store, error) {
	obj, err := c.api().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	spec, err := decode(obj, nil)
	if err != nil || spec.Cell != c.Name || obj.GetLabels()[CellLabel] != c.Name || obj.GetDeletionTimestamp() != nil {
		return nil, ErrNotDelivered
	}
	var entry site.MemberEnrollment
	var store *site.Store
	if spec.AssignmentJSON != "" {
		assignment, _, err := c.assignment(obj)
		if err != nil {
			return nil, err
		}
		if _, bound := assignment.Snapshot.Extra[custody.RunningHostAuthorityUIDKey]; bound {
			if ledger != "" || obj.GetName() != name {
				return nil, ErrNotDelivered
			}
			return c.selectApproval(ctx, obj, spec, assignment, root, project, observer)
		}
	}
	if c.KubernetesJournal {
		if ledger == "" {
			return nil, ErrNotDelivered
		}
		entry, store, err = site.SelectJournalMember(ctx, c.API.Resource(site.JournalResource).Namespace(c.Namespace), ledger, root, project, c.Name, spec.Device)
	} else {
		entry, store, err = site.SelectMember(ledger, root, project, c.Name, spec.Device)
	}
	if err != nil {
		return nil, err
	}
	selected := *c
	binding := entry.RetainedBinding()
	selected.Member = &binding
	selected.Enrollment = &entry
	selected.memberLedger = ledger
	selected.MemberHandoff = name
	switch obj.GetLabels()[RoleLabel] {
	case RoleAssignment:
		if _, _, err := selected.assignment(obj); err != nil {
			return nil, err
		}
	case RoleReport:
		if !observer || name != ReportName(spec.Device) || spec.AssignmentJSON != "" {
			return nil, ErrNotDelivered
		}
		selected.MemberHandoff = ""
	default:
		return nil, ErrNotDelivered
	}
	*c = selected
	return store, nil
}

func (c *Cell) revalidateMember(store *site.Store) error {
	if c.approval != nil {
		if !store.BoundTo(c.approval.entry.Binding) || c.Enrollment == nil || *c.Enrollment != c.approval.entry {
			return ErrNotDelivered
		}
		return nil
	}
	if c.Enrollment == nil {
		return nil
	}
	if c.Member == nil || *c.Member != c.Enrollment.RetainedBinding() {
		return ErrNotDelivered
	}
	return store.RevalidateMember(c.memberLedger, *c.Enrollment)
}

// Work runs the named handoff's assignment through the site runner. A
// DeviceRecovery only raises the fence and confirms the older worker
// stopped. Work never writes status.
func (c *Cell) Work(ctx context.Context, name string, runner *site.Runner) error {
	if runner == nil {
		return ErrNotDelivered
	}
	return c.WorkWithRunner(ctx, name, runner.Store, func() (*site.Runner, error) { return runner, nil })
}

func (c *Cell) WorkWithRunner(ctx context.Context, name string, store *site.Store, configure func() (*site.Runner, error)) error {
	if c.approval != nil && c.approval.observer {
		return ErrNotDelivered
	}
	if c.Member != nil && c.MemberHandoff != "" && c.MemberHandoff != name {
		return ErrNotDelivered
	}
	object, err := c.api().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	assignment, _, err := c.assignment(object)
	if err != nil {
		return err
	}
	var recheck func(context.Context) error
	if c.approval != nil {
		recheck = func(ctx context.Context) error { return c.checkApproval(ctx, false) }
		if err := recheck(ctx); err != nil {
			return err
		}
	} else if c.LaunchAccount != "" {
		if c.Enrollment == nil {
			return ErrNotDelivered
		}
		launch, err := c.launch(object, *c.Enrollment)
		if err != nil || launch.Account != c.LaunchAccount {
			return ErrNotDelivered
		}
		recheck = func(ctx context.Context) error {
			current, err := c.api().Get(ctx, name, metav1.GetOptions{})
			if err != nil {
				return err
			}
			currentLaunch, err := c.launch(current, *c.Enrollment)
			if err != nil || currentLaunch.Account != c.LaunchAccount {
				return ErrNotDelivered
			}
			return ctx.Err()
		}
	}
	if !c.fixtureSeeds && assignment.Sealed() != nil {
		return ErrBootstrapUnsupported
	}
	if c.Member != nil {
		if err := c.revalidateMember(store); err != nil {
			return err
		}
		if store == nil || !store.BoundTo(*c.Member) {
			return ErrNotDelivered
		}
		if assignment.Operation.Kind == "DeviceRecovery" {
			return (&site.Runner{Store: store, Site: c.Name, Now: c.Now, AuthorizeAdmission: recheck}).Fence(ctx, assignment)
		}
	}
	if configure == nil {
		return ErrNotDelivered
	}
	runner, err := configure()
	if err != nil {
		return err
	}
	if runner == nil || runner.Store == nil || runner.Store != store {
		return ErrNotDelivered
	}
	if recheck != nil {
		runner.AuthorizeAdmission = recheck
	}
	if c.Member != nil {
		if err := c.revalidateMember(store); err != nil {
			return err
		}
	}
	if assignment.Operation.Kind == "DeviceRecovery" {
		return runner.Fence(ctx, assignment)
	}
	// Federation can deliver the handoff before the payload object. The
	// worker exits to be retried, and stores no result, until it arrives.
	if assignment.Sealed() != nil {
		if runner.Payloads == nil {
			return ErrNotDelivered
		}
		payload, err := runner.Payloads.Get(ctx, assignment)
		if err != nil {
			return err
		}
		if payload == nil {
			return ErrPayloadPending
		}
	}
	_, err = runner.Run(ctx, assignment)
	return err
}

// ErrPayloadPending means the assignment's payload object has not reached
// the cell yet. The worker sends nothing and is retried.
var ErrPayloadPending = errors.New("coordination: the bootstrap payload has not reached the cell")

// HandoffPayloads reads an assignment's payload from the one
// MachineAllocationPayload federation delivered for it. The worker may get
// exactly that object, and may list, watch, change or delete none. The cell
// keeps the payload only until the coordinator answers the result: the hub
// then deletes its object, and federation deletes the cell's copy. So
// Delete and Prune have nothing a worker can do.
type HandoffPayloads struct {
	API       dynamic.Interface
	Namespace string
	Cell      string
}

var _ site.Payloads = HandoffPayloads{}

func (s HandoffPayloads) Get(ctx context.Context, assignment site.Assignment) (*site.Payload, error) {
	object, err := s.API.Resource(PayloadResource).Namespace(s.Namespace).Get(ctx, PayloadName(assignment), metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if cell, _, _ := unstructured.NestedString(object.Object, "spec", "cell"); cell != s.Cell || object.GetLabels()[CellLabel] != s.Cell || object.GetLabels()[RoleLabel] != RolePayload {
		return nil, ErrNotDelivered
	}
	// A payload that does not decode was not delivered by the hub; the
	// worker refuses the handoff rather than retry it.
	encoded, _, _ := unstructured.NestedString(object.Object, "spec", "payload")
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		return nil, ErrNotDelivered
	}
	var payload site.Payload
	if err := json.Unmarshal(data, &payload); err != nil {
		return nil, ErrNotDelivered
	}
	return &payload, nil
}

func (HandoffPayloads) Delete(context.Context, site.Assignment) error { return nil }

func (HandoffPayloads) Prune(context.Context, string) error { return nil }

// declaration reads the delivery declaration for one pass, or nil.
func (c *Cell) declaration() (*DeliveryDeclaration, error) {
	if c.Member != nil {
		return nil, nil
	}
	if c.Delivery == nil {
		return nil, errors.New("coordination: the cell has no delivery declaration")
	}
	methods, err := c.Delivery()
	if err != nil {
		return nil, err
	}
	data, err := json.Marshal(methods)
	if err != nil {
		return nil, err
	}
	return &DeliveryDeclaration{Methods: string(data)}, nil
}

// Publish writes the observation of one handoff: the Device's stored fences,
// the site's delivery declaration on a report, and, for an assignment, its
// stored result. It deletes the site's copy of a result the coordinator
// answered.
func (c *Cell) Publish(ctx context.Context, object *unstructured.Unstructured, store *site.Store, results *site.Results) error {
	declared, _ := c.declaration()
	return c.publish(ctx, object, store, results, declared)
}

func (c *Cell) publish(ctx context.Context, object *unstructured.Unstructured, store *site.Store, results *site.Results, declared *DeliveryDeclaration) error {
	if c.approval != nil && (!c.approval.observer || object.GetName() != c.MemberHandoff || object.GetLabels()[RoleLabel] != RoleAssignment) {
		return ErrNotDelivered
	}
	if err := c.revalidateMember(store); err != nil {
		return err
	}
	observation := Observation{Cell: c.Name}
	var device string
	switch object.GetLabels()[RoleLabel] {
	case RoleAssignment:
		assignment, spec, err := c.assignment(object)
		if err != nil {
			return err
		}
		device, observation.AssignmentDigest = assignment.Device, Digest(spec.AssignmentJSON)
		result, found, err := results.Get(assignment.Device, assignment.Operation, assignment.Fence)
		if err != nil {
			return err
		}
		if found && assignment.Snapshot.Extra[custody.PhysicalRouteKey] != "" && result.AssignmentDigest != observation.AssignmentDigest {
			found = false
		}
		if found && object.GetLabels()[AnsweredLabel] == "true" {
			if err := results.Forget(assignment.Device, result); err != nil {
				return err
			}
		} else if found {
			observation.Result = &result
		}
	case RoleReport:
		spec, err := decode(object, nil)
		if err != nil || spec.Cell != c.Name || object.GetLabels()[CellLabel] != c.Name || spec.AssignmentJSON != "" || object.GetName() != ReportName(spec.Device) {
			return ErrNotDelivered
		}
		device, observation.Delivery = spec.Device, declared
		if c.Member != nil {
			if device != c.Member.Device || c.Name != c.Member.Cell || object.GetDeletionTimestamp() != nil {
				return ErrNotDelivered
			}
			observation.ProviderProject, observation.DeviceUID, observation.Delivery = c.Member.Project, c.Member.UID, nil
		}
	default:
		return ErrNotDelivered
	}
	report, err := store.PeekFence(device)
	if err != nil {
		return err
	}
	observation.Fence = FenceReport{Seen: report.Seen, Stopped: report.Stopped}
	if c.Member != nil && object.GetLabels()[RoleLabel] == RoleReport {
		if report.RecoveryDigest != "" && !store.BoundTo(*c.Member) {
			return ErrNotDelivered
		}
		observation.Fence.RecoveryDigest = report.RecoveryDigest
		if c.ReadBoot != nil {
			boot, err := c.ReadBoot(ctx)
			if validationErr := c.revalidateMember(store); validationErr != nil {
				return validationErr
			}
			latest, readErr := store.PeekFence(device)
			if readErr != nil {
				return readErr
			}
			if latest != report {
				return errors.New("coordination: fence changed during boot observation")
			}
			if err == nil {
				observation.CommissioningBoot = boot
			}
		}
	}
	observation.ObservedAt = c.now()
	return c.writeObservation(ctx, object, &observation)
}

func (c *Cell) writeObservation(ctx context.Context, object *unstructured.Unstructured, observation *Observation) error {
	data, err := json.Marshal(CellStatus{Observation: observation})
	if err != nil {
		return err
	}
	var status map[string]any
	if err := kubejson.Unmarshal(data, &status); err != nil {
		return err
	}
	object.Object["status"] = status
	_, err = c.api().UpdateStatus(ctx, object, metav1.UpdateOptions{})
	return err
}

// Observe republishes every handoff of this cell on a fixed interval, so the
// coordinator can check that fence reports are fresh. onError must not log
// handoff contents.
func (c *Cell) Observe(ctx context.Context, interval time.Duration, store *site.Store, results *site.Results, onError func(string, error)) error {
	for {
		if c.Member != nil {
			names := []string{ReportName(c.Member.Device)}
			if c.approval != nil {
				names = []string{c.MemberHandoff}
			} else if c.MemberHandoff != "" {
				names = append(names, c.MemberHandoff)
			}
			for _, name := range names {
				obj, err := c.api().Get(ctx, name, metav1.GetOptions{})
				if err == nil {
					err = c.publish(ctx, obj, store, results, nil)
				}
				if err != nil {
					onError(name, err)
				}
			}
		} else {
			list, err := c.api().List(ctx, metav1.ListOptions{LabelSelector: CellLabel + "=" + c.Name})
			if err != nil {
				onError("", err)
			} else {
				// One read per pass, so an invalid declaration is reported once.
				declared, err := c.declaration()
				if err != nil {
					onError("delivery declaration", err)
				}
				for index := range list.Items {
					if err := c.publish(ctx, &list.Items[index], store, results, declared); err != nil {
						onError(list.Items[index].GetName(), err)
					}
				}
			}
		}
		timer := time.NewTimer(interval)
		select {
		case <-ctx.Done():
			timer.Stop()
			return ctx.Err()
		case <-timer.C:
		}
	}
}
