package coordination

import (
	"context"
	"encoding/json"
	"strings"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
	auth "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
)

type approvalSelection struct {
	uid, digest string
	entry       site.MemberEnrollment
	observer    bool
}

func (c *Cell) selectApproval(ctx context.Context, object *unstructured.Unstructured, spec Spec, assignment site.Assignment, root, project string, observer bool) (*site.Store, error) {
	extra := assignment.Snapshot.Extra
	var owner ops.RunningHostBinding
	_, device, _ := strings.Cut(assignment.Device, "/")
	if !c.KubernetesJournal || !runningHostAssignment(assignment) || assignment.Validate() != nil || assignment.InputDigest != "sha256:"+Digest(string(assignment.Inputs)) || project == "" || object.GetNamespace() != c.Namespace || object.GetUID() == "" || json.Unmarshal([]byte(extra[custody.RunningHostBindingKey]), &owner) != nil || owner.Cell != c.Name || owner.DeviceName != device || owner.DeviceUID != extra[custody.PhysicalDeviceUIDKey] || owner.JournalUID != extra[custody.RunningHostJournalUIDKey] || owner.JournalBindingID != extra[custody.RunningHostJournalBindingKey] || owner.BMCEndpoint != assignment.Snapshot.BMCEndpoint || owner.SystemUUID != assignment.Snapshot.SystemUUID || owner.BMCPin != assignment.Snapshot.BMCPublicKeySHA256 {
		return nil, ErrNotDelivered
	}
	member := site.MemberBinding{Device: assignment.Device, UID: owner.DeviceUID, Cell: c.Name, Project: project, EnrollmentID: owner.JournalBindingID}
	entry := site.MemberEnrollment{Binding: member, JournalUID: owner.JournalUID, Target: redfish.Target{Device: member.Device, Endpoint: owner.BMCEndpoint, SystemUUID: owner.SystemUUID, SystemID: owner.SystemID}, Pin: owner.BMCPin, CredentialNamespace: owner.BMCSecret.Namespace, CredentialName: owner.BMCSecret.Name, CredentialUID: owner.BMCSecret.UID, SSH: site.SSHEnrollment{Namespace: owner.SSHSecret.Namespace, Name: owner.SSHSecret.Name, UID: owner.SSHSecret.UID, Endpoint: owner.Endpoint, HostFingerprint: owner.HostFingerprint, KeyFingerprint: owner.KeyFingerprint}}
	selected := *c
	selected.approval = &approvalSelection{uid: string(object.GetUID()), digest: Digest(spec.AssignmentJSON), entry: entry, observer: observer}
	selected.Member, selected.Enrollment, selected.MemberHandoff = &member, &entry, object.GetName()
	api := c.API.Resource(site.JournalResource).Namespace(c.Namespace)
	var store *site.Store
	var err error
	if observer {
		if c.LaunchAccount != "" {
			return nil, ErrNotDelivered
		}
		store, err = site.ObserveApprovalJournal(ctx, api, root, project, c.Name, assignment)
	} else {
		if c.LaunchAccount != ApprovalAccount(project, c.Namespace, c.Name, selected.MemberHandoff, selected.approval.uid, selected.approval.digest, extra[custody.RunningHostAuthorityUIDKey]) {
			return nil, ErrNotDelivered
		}
		check := func(ctx context.Context) error { return selected.checkApproval(ctx, false) }
		if err = check(ctx); err != nil {
			return nil, err
		}
		store, err = site.OpenApprovalJournal(ctx, api, root, project, c.Name, assignment, check)
	}
	if err != nil {
		return nil, err
	}
	*c = selected
	return store, nil
}

func (c *Cell) checkApproval(ctx context.Context, sshIntent bool) error {
	if c.approval == nil || c.approval.observer || c.LaunchAccount == "" {
		return ErrNotDelivered
	}
	object, err := c.api().Get(ctx, c.MemberHandoff, metav1.GetOptions{})
	if err != nil {
		return err
	}
	assignment, _, err := c.assignment(object)
	if err != nil || object.GetLabels()[AnsweredLabel] == "true" || c.now().Before(assignment.AdmittedAt) || !c.now().Before(assignment.Deadline) {
		return ErrNotDelivered
	}
	review := auth.SelfSubjectAccessReview{TypeMeta: metav1.TypeMeta{APIVersion: auth.SchemeGroupVersion.String(), Kind: "SelfSubjectAccessReview"}, Spec: auth.SelfSubjectAccessReviewSpec{ResourceAttributes: ApprovalReviewAttributes(c.Namespace, c.MemberHandoff, sshIntent)}}
	body, err := runtime.DefaultUnstructuredConverter.ToUnstructured(&review)
	if err != nil {
		return err
	}
	response, err := c.API.Resource(auth.SchemeGroupVersion.WithResource("selfsubjectaccessreviews")).Create(ctx, &unstructured.Unstructured{Object: body}, metav1.CreateOptions{})
	if err != nil {
		return err
	}
	var decision auth.SelfSubjectAccessReview
	if runtime.DefaultUnstructuredConverter.FromUnstructured(response.Object, &decision) != nil || !decision.Status.Allowed || decision.Status.Denied || decision.Status.EvaluationError != "" {
		return ErrNotDelivered
	}
	return ctx.Err()
}
