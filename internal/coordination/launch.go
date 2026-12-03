package coordination

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/site"
	auth "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
)

type MemberLaunch struct {
	Handoff             string    `json:"handoff"`
	UID                 string    `json:"handoffUID"`
	Assignment          string    `json:"assignmentSHA256"`
	Enrollment          string    `json:"enrollmentSHA256"`
	Account             string    `json:"serviceAccount"`
	Deadline            time.Time `json:"deadline"`
	CredentialNamespace string    `json:"credentialNamespace,omitempty"`
	CredentialName      string    `json:"credentialName,omitempty"`
}

func (c *Cell) DesiredLaunches(ctx context.Context, ledger, project string) ([]MemberLaunch, error) {
	objects, err := c.api().List(ctx, metav1.ListOptions{LabelSelector: CellLabel + "=" + c.Name + "," + RoleLabel + "=" + RoleAssignment})
	if err != nil {
		return nil, err
	}
	desired := []MemberLaunch{}
	if c.ApprovalProviders != nil {
		if ledger != "" {
			return nil, ErrNotDelivered
		}
		for _, object := range objects.Items {
			launch, err := c.CurrentLaunch(ctx, "", project, object.GetName())
			if errors.Is(err, ErrNotDelivered) {
				continue
			}
			if err != nil {
				return nil, err
			}
			if launch.UID != string(object.GetUID()) {
				return nil, ErrNotDelivered
			}
			desired = append(desired, launch)
		}
		return desired, nil
	}
	err = site.WithPublishedMembers(ledger, project, c.Name, func(entries map[string]site.MemberEnrollment) error {
		for _, object := range objects.Items {
			live, err := c.api().Get(ctx, object.GetName(), metav1.GetOptions{})
			if err != nil {
				return err
			}
			if live.GetUID() != object.GetUID() {
				return errors.New("handoff changed during scan")
			}
			spec, err := decode(live, nil)
			if err != nil {
				return err
			}
			entry, enrolled := entries[spec.Device]
			if !enrolled {
				continue
			}
			launch, err := c.launch(live, entry)
			if errors.Is(err, ErrNotDelivered) {
				continue
			}
			if err != nil {
				return err
			}
			desired = append(desired, launch)
		}
		return ctx.Err()
	})
	if err != nil {
		return nil, err
	}
	return desired, nil
}

func (c *Cell) launch(object *unstructured.Unstructured, entry site.MemberEnrollment) (MemberLaunch, error) {
	if entry.JournalUID == "" {
		return MemberLaunch{}, ErrNotDelivered
	}
	selected := *c
	binding := entry.RetainedBinding()
	selected.Member, selected.Enrollment = &binding, &entry
	assignment, spec, err := selected.assignment(object)
	now := c.now()
	if err != nil || assignment.Validate() != nil || object.GetUID() == "" || object.GetNamespace() != c.Namespace || object.GetLabels()[AnsweredLabel] == "true" || now.Before(assignment.AdmittedAt) || !now.Before(assignment.Deadline) || assignment.InputDigest != "sha256:"+Digest(string(assignment.Inputs)) {
		return MemberLaunch{}, ErrNotDelivered
	}
	var status CellStatus
	if _, err := decode(object, &status); err != nil {
		return MemberLaunch{}, err
	}
	if observed := status.Observation; observed != nil && (observed.Result != nil || observed.Fence.Seen > assignment.Fence) {
		return MemberLaunch{}, ErrNotDelivered
	}
	launch := MemberLaunch{Handoff: object.GetName(), UID: string(object.GetUID()), Assignment: Digest(spec.AssignmentJSON), Enrollment: binding.EnrollmentID, Deadline: assignment.Deadline}
	parts, _ := json.Marshal([]string{"fleet-member-launch-v1", c.Namespace, launch.Handoff, launch.UID, launch.Assignment, launch.Enrollment})
	sum := Digest(string(parts))
	launch.Account = launch.Handoff + "." + sum[:32] + "." + sum[32:]
	if assignment.Operation.Kind == "DeviceCommissioning" {
		launch.CredentialNamespace = entry.CredentialNamespace
		launch.CredentialName = entry.BoundCredentialName()
	}
	return launch, nil
}

// CurrentLaunch uses the first GET only as a lookup hint. The second GET and
// binding check run under the read-only ledger publication lock.
func (c *Cell) CurrentLaunch(ctx context.Context, ledger, project, name string) (MemberLaunch, error) {
	if c.ApprovalProviders != nil {
		if ledger != "" {
			return MemberLaunch{}, ErrNotDelivered
		}
		launch, _, _, err := c.approvalLaunch(ctx, project, name)
		return launch, err
	}
	obj, err := c.api().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return MemberLaunch{}, err
	}
	hint, err := decode(obj, nil)
	if err != nil {
		return MemberLaunch{}, err
	}
	var launch MemberLaunch
	err = site.WithPublishedMember(ledger, project, c.Name, hint.Device, func(entry site.MemberEnrollment) error {
		live, err := c.api().Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		if live.GetUID() != obj.GetUID() || live.GetName() != name {
			return errors.New("handoff changed during selection")
		}
		launch, err = c.launch(live, entry)
		return err
	})
	return launch, err
}

const ApprovalReviewResource = "runninghostapprovals"

func ApprovalReviewAttributes(namespace, handoff string, sshIntent bool) *auth.ResourceAttributes {
	attrs := &auth.ResourceAttributes{Group: Resource.Group, Version: Resource.Version, Resource: ApprovalReviewResource, Namespace: namespace, Name: handoff, Verb: "get"}
	if sshIntent {
		attrs.Subresource = "sshintent"
	}
	return attrs
}

// AllowsCredential is a one-request grant. No reusable RBAC binding exists.
func (c *Cell) AllowsCredential(ctx context.Context, ledger, project, workerNamespace string, request auth.SubjectAccessReviewSpec) bool {
	attrs := request.ResourceAttributes
	prefix := "system:serviceaccount:" + workerNamespace + ":"
	account, ok := strings.CutPrefix(request.User, prefix)
	if !ok || workerNamespace == "" || attrs == nil || request.NonResourceAttributes != nil || attrs.Verb != "get" || attrs.Namespace == "" || attrs.Name == "" {
		return false
	}
	name, _, ok := strings.Cut(account, ".")
	if !ok || !strings.HasPrefix(name, "op-") || len(name) != 43 {
		return false
	}
	secret := attrs.Group == "" && (attrs.Version == "" || attrs.Version == "v1") && attrs.Resource == "secrets" && attrs.Subresource == ""
	virtual := attrs.Group == Resource.Group && attrs.Version == Resource.Version && attrs.Resource == ApprovalReviewResource && attrs.Namespace == c.Namespace && attrs.Name == name && (attrs.Subresource == "" || attrs.Subresource == "sshintent")
	if !secret && !(virtual && c.ApprovalProviders != nil) {
		return false
	}
	podNames, podUIDs := request.Extra["authentication.kubernetes.io/pod-name"], request.Extra["authentication.kubernetes.io/pod-uid"]
	if len(podNames) != 1 || podNames[0] == "" || len(podUIDs) != 1 || podUIDs[0] == "" {
		return false
	}
	pod, err := c.API.Resource(schema.GroupVersionResource{Version: "v1", Resource: "pods"}).Namespace(workerNamespace).Get(ctx, podNames[0], metav1.GetOptions{})
	if err != nil || string(pod.GetUID()) != podUIDs[0] || pod.GetDeletionTimestamp() != nil {
		return false
	}
	actual, _, _ := unstructured.NestedString(pod.Object, "spec", "serviceAccountName")
	phase, _, _ := unstructured.NestedString(pod.Object, "status", "phase")
	if actual != account || phase != "Running" {
		return false
	}
	if c.ApprovalProviders != nil {
		if ledger != "" || !sshWorkerPod(pod, c.Name, name, account) {
			return false
		}
		launch, assignment, binding, err := c.approvalLaunch(ctx, project, name)
		if err != nil || launch.Account != account {
			return false
		}
		member := site.MemberBinding{Project: project, Cell: c.Name, Device: assignment.Device, UID: binding.DeviceUID, EnrollmentID: binding.JournalBindingID}
		journal := c.API.Resource(site.JournalResource).Namespace(c.Namespace)
		check := func() bool {
			switch {
			case virtual && attrs.Subresource == "":
				return true
			case virtual && attrs.Subresource == "sshintent", secret && attrs.Namespace == binding.SSHSecret.Namespace && attrs.Name == binding.SSHSecret.Name:
				return site.CheckBoundSSHIntent(ctx, journal, member, binding.JournalUID, assignment) == nil
			case secret && attrs.Namespace == binding.BMCSecret.Namespace && attrs.Name == binding.BMCSecret.Name:
				return site.CheckBoundBMCClaim(ctx, journal, member, binding.JournalUID, assignment) == nil
			default:
				return false
			}
		}
		if !check() {
			return false
		}
		live, err := c.API.Resource(schema.GroupVersionResource{Version: "v1", Resource: "pods"}).Namespace(workerNamespace).Get(ctx, podNames[0], metav1.GetOptions{})
		if err != nil || live.GetUID() != pod.GetUID() || live.GetResourceVersion() != pod.GetResourceVersion() || live.GetDeletionTimestamp() != nil {
			return false
		}
		last, _, current, err := c.approvalLaunch(ctx, project, name)
		return err == nil && last == launch && current == binding && check() && c.now().Before(launch.Deadline) && ctx.Err() == nil
	}
	if _, err := c.credentialAuthority(ctx, "legacy-v1"); err != nil {
		return false
	}
	launch, err := c.CurrentLaunch(ctx, ledger, project, name)
	if err != nil || launch.Account != account || !c.now().Before(launch.Deadline) {
		return false
	}
	if launch.CredentialNamespace == attrs.Namespace && launch.CredentialName == attrs.Name {
		return true
	}
	if attrs.Namespace == site.SSHNamespace {
		return sshWorkerPod(pod, c.Name, name, account) && c.checkSSH(ctx, ledger, project, name, account, func(entry site.MemberEnrollment) bool {
			return entry.SSH.Namespace == attrs.Namespace && entry.SSH.Name == attrs.Name
		}) == nil
	}
	return false
}

func sshWorkerPod(pod *unstructured.Unstructured, cell, handoff, account string) bool {
	containers, _, _ := unstructured.NestedSlice(pod.Object, "spec", "containers")
	if len(containers) != 1 {
		return false
	}
	container, ok := containers[0].(map[string]any)
	if !ok {
		return false
	}
	if _, override := container["command"]; override {
		return false
	}
	for _, key := range []string{"initContainers", "ephemeralContainers"} {
		others, _, err := unstructured.NestedSlice(pod.Object, "spec", key)
		if err != nil || len(others) != 0 {
			return false
		}
	}
	args, _, _ := unstructured.NestedStringSlice(container, "args")
	if !slices.Equal(args, []string{"site-worker", "--cell", cell, "--handoff", handoff, "--launch-account", account}) {
		return false
	}
	env, _, _ := unstructured.NestedSlice(container, "env")
	matches := 0
	for _, item := range env {
		field, _ := item.(map[string]any)
		if field["name"] == "FLEET_BURNIN_METHOD" {
			if field["value"] != ops.RunningHostSSH {
				return false
			}
			matches++
		}
	}
	return matches == 1
}

func (c *Cell) CheckWorkerSSH(ctx context.Context, entry site.MemberEnrollment) error {
	if c.approval != nil {
		if c.approval.entry != entry {
			return ErrNotDelivered
		}
		return c.checkApproval(ctx, true)
	}
	return c.checkSSH(ctx, c.memberLedger, entry.Binding.Project, c.MemberHandoff, c.LaunchAccount, func(current site.MemberEnrollment) bool { return current == entry })
}

func (c *Cell) checkSSH(ctx context.Context, ledger, project, name, account string, matches func(site.MemberEnrollment) bool) error {
	if account == "" || name == "" {
		return ErrNotDelivered
	}
	obj, err := c.api().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return err
	}
	hint, err := decode(obj, nil)
	if err != nil {
		return err
	}
	return site.WithPublishedMember(ledger, project, c.Name, hint.Device, func(entry site.MemberEnrollment) error {
		if entry.SSH == (site.SSHEnrollment{}) || !matches(entry) {
			return ErrNotDelivered
		}
		live, err := c.api().Get(ctx, name, metav1.GetOptions{})
		if err != nil {
			return err
		}
		launch, err := c.launch(live, entry)
		if err != nil || live.GetUID() != obj.GetUID() || launch.Account != account {
			return ErrNotDelivered
		}
		assignment, _, err := c.assignment(live)
		if err != nil || !runningHostAssignment(assignment) {
			return ErrNotDelivered
		}
		if err := site.CheckSSHIntent(ctx, c.API.Resource(site.JournalResource).Namespace(c.Namespace), entry, assignment); err != nil {
			return err
		}
		if !c.now().Before(launch.Deadline) {
			return ErrNotDelivered
		}
		return ctx.Err()
	})
}

func runningHostAssignment(assignment site.Assignment) bool {
	var spec ops.DeviceCommissioningSpec
	_, device, _ := strings.Cut(assignment.Device, "/")
	return assignment.Operation.Kind == "DeviceCommissioning" && json.Unmarshal(assignment.Inputs, &spec) == nil && spec.DeviceRef.Name == device && device != "" && ops.RunningHostBound(spec.Plan.Content.BurnIn.Method)
}
