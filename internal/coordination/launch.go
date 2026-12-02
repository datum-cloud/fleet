package coordination

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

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

// AllowsCredential is a one-request grant. No reusable RBAC binding exists.
func (c *Cell) AllowsCredential(ctx context.Context, ledger, project, workerNamespace string, request auth.SubjectAccessReviewSpec) bool {
	attrs := request.ResourceAttributes
	prefix := "system:serviceaccount:" + workerNamespace + ":"
	account, ok := strings.CutPrefix(request.User, prefix)
	if !ok || workerNamespace == "" || attrs == nil || request.NonResourceAttributes != nil || attrs.Verb != "get" || attrs.Group != "" || attrs.Resource != "secrets" || attrs.Subresource != "" || attrs.Namespace == "" || attrs.Name == "" {
		return false
	}
	name, _, ok := strings.Cut(account, ".")
	if !ok || !strings.HasPrefix(name, "op-") || len(name) != 43 {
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
	launch, err := c.CurrentLaunch(ctx, ledger, project, name)
	return err == nil && launch.Account == account && launch.CredentialNamespace == attrs.Namespace && launch.CredentialName == attrs.Name && c.now().Before(launch.Deadline)
}
