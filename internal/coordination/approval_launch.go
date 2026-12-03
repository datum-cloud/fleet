package coordination

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/delivery"
	"go.datum.net/fleet/internal/site"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	kubeclient "sigs.k8s.io/controller-runtime/pkg/client"
)

func (c *Cell) approvalLaunch(ctx context.Context, project, name string) (launch MemberLaunch, assignment site.Assignment, binding ops.RunningHostBinding, err error) {
	provider := c.ApprovalProviders[project]
	if provider == nil {
		return launch, assignment, binding, ErrNotDelivered
	}
	object, err := c.api().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		return
	}
	assignment, spec, err := c.assignment(object)
	if err != nil {
		return
	}
	extra := assignment.Snapshot.Extra
	if assignment.Validate() != nil || !runningHostAssignment(assignment) || extra[custody.RunningHostAuthorityUIDKey] == "" || extra[custody.RunningHostCellKey] != c.Name || object.GetUID() == "" || object.GetNamespace() != c.Namespace || object.GetLabels()[AnsweredLabel] == "true" || c.now().Before(assignment.AdmittedAt) || !c.now().Before(assignment.Deadline) || assignment.InputDigest != "sha256:"+Digest(string(assignment.Inputs)) {
		err = fmt.Errorf("invalid or expired approval handoff: %w", ErrNotDelivered)
		return
	}
	var status CellStatus
	if _, err = decode(object, &status); err != nil {
		return
	}
	if observation := status.Observation; observation != nil && (observation.Result != nil || observation.Fence.Seen > assignment.Fence) {
		err = fmt.Errorf("answered approval handoff: %w", ErrNotDelivered)
		return
	}
	namespace, device, _ := strings.Cut(assignment.Device, "/")
	key := kubeclient.ObjectKey{Namespace: namespace, Name: device}
	var state ops.DeviceCustody
	var operation ops.DeviceCommissioning
	if err = provider.Get(ctx, key, &state); err != nil {
		return
	}
	if err = provider.Get(ctx, kubeclient.ObjectKey{Namespace: namespace, Name: assignment.Operation.Name}, &operation); err != nil {
		return
	}
	if state.Spec.ActiveOperation == nil || state.Spec.ActiveOperation.Kind != "DeviceCommissioning" || !state.Spec.ActiveOperation.Phase.Running() || !operation.Status.Phase.Running() || operation.Spec.DeviceRef.Name != device || operation.Spec.Authority.ServiceRequest == nil || state.DeletionTimestamp != nil || operation.DeletionTimestamp != nil || state.Spec.State != ops.CustodyVerified || state.Spec.Holder.Type != ops.HolderService || state.Spec.Fence != assignment.Fence || state.UID == "" || string(state.UID) != extra[custody.PhysicalCustodyUIDKey] || operation.UID == "" || string(operation.UID) != extra[custody.PhysicalOperationUIDKey] || extra[custody.PhysicalRouteKey] == "" || extra[custody.PhysicalDeviceUIDKey] == "" || operation.Labels[ops.LabelDeviceUID] != extra[custody.PhysicalDeviceUIDKey] || state.Labels[ops.LabelDeviceUID] != extra[custody.PhysicalDeviceUIDKey] {
		err = fmt.Errorf("inactive provider custody: %w", ErrNotDelivered)
		return
	}
	retained, err := delivery.Assignment(&state, &operation)
	if err != nil {
		return
	}
	if !retained.AdmittedAt.Equal(assignment.AdmittedAt) || !retained.Deadline.Equal(assignment.Deadline) {
		err = ErrNotDelivered
		return
	}
	retained.AdmittedAt, retained.Deadline = assignment.AdmittedAt, assignment.Deadline
	want, err := retained.Digest()
	if err != nil {
		return
	}
	got, err := assignment.Digest()
	if err != nil || got != want {
		err = fmt.Errorf("provider assignment differs: %w", ErrNotDelivered)
		return
	}
	var asset inventory.Device
	if err = provider.Get(ctx, key, &asset); err != nil {
		return
	}
	if string(asset.UID) != extra[custody.PhysicalDeviceUIDKey] || json.Unmarshal([]byte(extra[custody.RunningHostBindingKey]), &binding) != nil {
		err = ErrNotDelivered
		return
	}
	err = custody.CheckRunningHostPlan(ctx, provider, &asset, c.Name, binding, operation.Spec.Plan)
	if err != nil {
		return
	}
	if c.ApprovalBMCNamespace == "" || binding.BMCSecret.Namespace != c.ApprovalBMCNamespace {
		err = ErrNotDelivered
		return
	}
	encoded, err := json.Marshal(binding)
	if err != nil || string(encoded) != extra[custody.RunningHostBindingKey] || binding.JournalUID != extra[custody.RunningHostJournalUIDKey] || binding.JournalBindingID != extra[custody.RunningHostJournalBindingKey] || binding.BMCPin != assignment.Snapshot.BMCPublicKeySHA256 || binding.BMCEndpoint != assignment.Snapshot.BMCEndpoint || binding.SystemUUID != assignment.Snapshot.SystemUUID {
		err = ErrNotDelivered
		return
	}
	member := site.MemberBinding{Project: project, Cell: c.Name, Device: assignment.Device, UID: binding.DeviceUID, EnrollmentID: binding.JournalBindingID}
	if err = c.checkCellOwner(ctx, project, assignment.Device, extra[custody.RunningHostAuthorityUIDKey], binding); err != nil {
		return
	}
	owner, readErr := c.credentialAuthority(ctx, "single-host-v1")
	if readErr != nil {
		err = readErr
		return
	}
	if _, cutover := owner["cutoverDecision"]; cutover || extra[custody.CutoverSuccessorKey] != "" {
		line, ok := custody.SuccessorFrom(extra, assignment.Fence, assignment.InputDigest)
		if !ok || !line.Settled(&state) {
			err = ErrNotDelivered
			return
		}
		observation, checkErr := c.pinnedObservation(ctx, FencePins{MemberBinding: member, AuthorityUID: line.AuthorityUID, JournalUID: line.JournalUID})
		if checkErr != nil || observation.RunningHost == nil || observation.RunningHost.Successor == nil || *observation.RunningHost.Successor != line {
			err = ErrNotDelivered
			return
		}
	}
	if err = site.CheckApprovalLaunchJournal(ctx, c.API.Resource(site.JournalResource).Namespace(c.Namespace), member, binding.JournalUID, assignment); err != nil {
		return
	}
	launch = MemberLaunch{Handoff: name, UID: string(object.GetUID()), Assignment: Digest(spec.AssignmentJSON), Enrollment: binding.JournalBindingID, Deadline: assignment.Deadline}
	launch.Account = ApprovalAccount(project, c.Namespace, c.Name, name, launch.UID, launch.Assignment, extra[custody.RunningHostAuthorityUIDKey])
	return
}

func ApprovalAccount(project, namespace, cell, handoff, uid, assignmentDigest, approvalUID string) string {
	parts, _ := json.Marshal([]string{"fleet-approval-launch-v1", project, namespace, cell, handoff, uid, assignmentDigest, approvalUID})
	sum := Digest(string(parts))
	return handoff + "." + sum[:32] + "." + sum[32:]
}
