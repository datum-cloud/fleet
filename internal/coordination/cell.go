package coordination

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/types"
	kubejson "k8s.io/apimachinery/pkg/util/json"
	"k8s.io/client-go/dynamic"

	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
)

// ErrNotDelivered means the handoff is not an assignment delivered to this
// cell under its own name, or it is being deleted. The worker sends nothing.
var ErrNotDelivered = errors.New("coordination: the handoff is not an assignment for this cell")

// Cell is one cell's view of its delivered handoffs. One site process per
// cell owns the site store: it runs every delivered assignment in that
// process and is the only writer of handoff status, where it reports only
// what its store holds.
type Cell struct {
	fixtureSeeds bool // Enabled only by in-package tests; never configurable by a deployment.

	API       dynamic.Interface
	Namespace string
	Name      string
	Now       func() time.Time
	// Delivery reads the site enrollment's delivery declaration, once per
	// pass. An error publishes no declaration.
	Delivery func() ([]custody.OfferedMethod, error)

	mu       sync.Mutex
	running  map[string]bool
	rejected map[types.UID]bool
	workers  sync.WaitGroup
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
	if spec.Payload != want {
		return site.Assignment{}, spec, ErrNotDelivered
	}
	return assignment, spec, nil
}

// Work runs the named handoff's assignment through the site runner and
// returns when it stored a result or stopped. A DeviceRecovery only raises
// the fence and confirms the older worker stopped. Work never writes status.
func (c *Cell) Work(ctx context.Context, name string, runner *site.Runner) error {
	if runner == nil {
		return ErrNotDelivered
	}
	object, err := c.api().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	return c.work(ctx, object, runner)
}

func (c *Cell) work(ctx context.Context, object *unstructured.Unstructured, runner *site.Runner) error {
	assignment, _, err := c.assignment(object)
	if err != nil {
		return err
	}
	if !c.fixtureSeeds && assignment.Sealed() != nil {
		return ErrBootstrapUnsupported
	}
	if assignment.Operation.Kind == "DeviceRecovery" {
		return runner.Fence(ctx, assignment)
	}
	// Federation can deliver the handoff before the payload object. The
	// worker stops to be started again, and stores no result, until it
	// arrives.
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

// dispatch starts a worker for every delivered assignment that has no
// worker, no stored result and no answer yet. A handoff that is not this
// cell's, or is below the Device's stored fence, is refused once and never
// started again. Any other worker that stops without a result is started
// again on a later pass.
func (c *Cell) dispatch(ctx context.Context, items []unstructured.Unstructured, runner *site.Runner, onError func(string, error)) {
	for index := range items {
		object := &items[index]
		name, uid := object.GetName(), object.GetUID()
		if object.GetLabels()[RoleLabel] != RoleAssignment || object.GetLabels()[AnsweredLabel] == "true" {
			continue
		}
		c.mu.Lock()
		skip := c.running[name] || c.rejected[uid]
		c.mu.Unlock()
		if skip {
			continue
		}
		if assignment, _, err := c.assignment(object); err == nil {
			if _, found, err := runner.Results.Get(assignment.Device, assignment.Operation, assignment.Fence); err != nil || found {
				continue
			}
			// A recovery stores no result: it is done once its fence is
			// confirmed stopped.
			if _, stopped, err := runner.Store.Peek(assignment.Device); assignment.Operation.Kind == "DeviceRecovery" && err == nil && stopped >= assignment.Fence {
				continue
			}
		}
		c.mu.Lock()
		if c.running == nil {
			c.running, c.rejected = map[string]bool{}, map[types.UID]bool{}
		}
		c.running[name] = true
		c.mu.Unlock()
		c.workers.Add(1)
		// The pass goes on to publish into the listed object.
		handoff := object.DeepCopy()
		go func() {
			defer c.workers.Done()
			err := c.work(ctx, handoff, runner)
			c.mu.Lock()
			delete(c.running, name)
			if errors.Is(err, ErrNotDelivered) || errors.Is(err, site.ErrStaleFence) {
				c.rejected[uid] = true
			}
			c.mu.Unlock()
			if err != nil && !errors.Is(err, site.ErrAlreadyRunning) && ctx.Err() == nil {
				onError(name, err)
			}
		}()
	}
}

// ErrPayloadPending means the assignment's payload object has not reached
// the cell yet. The worker sends nothing and is retried.
var ErrPayloadPending = errors.New("coordination: the bootstrap payload has not reached the cell")

// HandoffPayloads reads an assignment's payload from the one
// MachineAllocationPayload federation delivered for it. The site gets
// exactly that object, and lists, watches, changes or deletes none. The cell
// keeps the payload only until the coordinator answers the result: the hub
// then deletes its object, and federation deletes the cell's copy. So
// Delete and Prune have nothing the site can do.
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
	default:
		return ErrNotDelivered
	}
	seen, stopped, err := store.Peek(device)
	if err != nil {
		return err
	}
	observation.Fence = FenceReport{Seen: seen, Stopped: stopped}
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

// Serve is the cell's site process. On a fixed interval it lists this cell's
// handoffs, starts a worker for each new assignment while dispatch answers
// true, which it is asked every pass,
// and republishes every handoff, so the coordinator can check that fence
// reports are fresh. It returns once the context ended and every worker
// stopped. onError must not log handoff contents.
func (c *Cell) Serve(ctx context.Context, interval time.Duration, runner *site.Runner, dispatch func() bool, onError func(string, error)) error {
	defer c.workers.Wait()
	for {
		list, err := c.api().List(ctx, metav1.ListOptions{LabelSelector: CellLabel + "=" + c.Name})
		if err != nil {
			onError("", err)
		} else {
			if dispatch() {
				c.dispatch(ctx, list.Items, runner, onError)
			}
			// One read per pass, so an invalid declaration is reported once.
			declared, err := c.declaration()
			if err != nil {
				onError("delivery declaration", err)
			}
			for index := range list.Items {
				if err := c.publish(ctx, &list.Items[index], runner.Store, runner.Results, declared); err != nil {
					onError(list.Items[index].GetName(), err)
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
