package creatorwebhook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"testing"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

const secretName = "edge-worker-cloud-init"

// review is one call the fake reviewer received.
type review struct {
	project    string
	actor      authenticationv1.UserInfo
	attributes authorizationv1.ResourceAttributes
}

// fakeReviewer answers a review the way an authorizer would for the grants
// it holds, and records every call.
type fakeReviewer struct {
	decide func(authenticationv1.UserInfo, authorizationv1.ResourceAttributes) (bool, error)
	calls  []review
}

func (f *fakeReviewer) Review(_ context.Context, project string, actor authenticationv1.UserInfo, attributes authorizationv1.ResourceAttributes) (bool, error) {
	f.calls = append(f.calls, review{project: project, actor: actor, attributes: attributes})
	return f.decide(actor, attributes)
}

// grants models an RBAC-like authorizer: a subject reads every Secret in a
// namespace, or only the Secrets it is granted by name. A review with no name
// asks about every Secret, so a grant by name never satisfies it.
type grants struct {
	namespaceWide map[string]bool
	byName        map[string][]string
}

func (g grants) decide(actor authenticationv1.UserInfo, attributes authorizationv1.ResourceAttributes) (bool, error) {
	if attributes.Verb != "get" || attributes.Group != "" || attributes.Resource != "secrets" || attributes.Namespace != "default" {
		return false, nil
	}
	for _, subject := range append([]string{"user:" + actor.Username}, prefixed(actor.Groups)...) {
		if g.namespaceWide[subject] {
			return true, nil
		}
		if attributes.Name != "" && slices.Contains(g.byName[subject], attributes.Name) {
			return true, nil
		}
	}
	return false, nil
}

func prefixed(groups []string) []string {
	out := make([]string, 0, len(groups))
	for _, group := range groups {
		out = append(out, "group:"+group)
	}
	return out
}

func installation(t *testing.T, creator ops.Creator, ref *ops.BootstrapSecretReference) runtime.RawExtension {
	t.Helper()
	data, err := json.Marshal(ops.DeviceInstallation{Spec: ops.DeviceInstallationSpec{OperationEnvelope: ops.OperationEnvelope{Creator: creator}, BootstrapSecretRef: ref}})
	if err != nil {
		t.Fatal(err)
	}
	return runtime.RawExtension{Raw: data}
}

func installationRequest(operation admissionv1.Operation, user authenticationv1.UserInfo, newObject, oldObject runtime.RawExtension) admission.Request {
	return admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Operation: operation, UserInfo: user, Object: newObject, OldObject: oldObject, Namespace: "default",
		Resource: metav1.GroupVersionResource{Group: ops.GroupVersion.Group, Version: "v1alpha1", Resource: "deviceinstallations"},
	}}
}

func deniedMessage(namespace string) string {
	return fmt.Sprintf("the creator needs get on every Secret in namespace %q to name one on an installation; a grant on one Secret is not enough; ask for Secret read across the project", namespace)
}

func uncheckedMessage(namespace string) string {
	return fmt.Sprintf("the creator's permission to read Secrets in namespace %q could not be checked; try again", namespace)
}

// TestBootstrapSecretNeedsProjectWideSecretRead: a create that names a
// bootstrap Secret is allowed only for a caller the API server says may get
// every Secret in the namespace. The review carries the caller's whole
// identity and no resource name.
func TestBootstrapSecretNeedsProjectWideSecretRead(t *testing.T) {
	ref := &ops.BootstrapSecretReference{Name: secretName}
	authority := grants{
		namespaceWide: map[string]bool{"user:reader": true, "group:fleet-install-operators": true},
		byName:        map[string][]string{"user:single": {secretName}},
	}
	member := caller("member", "provider-example")
	member.Groups = []string{"system:authenticated", "fleet-install-operators"}
	cases := map[string]struct {
		actor   authenticationv1.UserInfo
		allowed bool
		message string
	}{
		"a project-wide Secret reader":        {caller("reader", "provider-example"), true, ""},
		"a reader of that one Secret only":    {caller("single", "provider-example"), false, deniedMessage("default")},
		"a caller with no Secret read":        {caller("nobody", "provider-example"), false, deniedMessage("default")},
		"a reader only through a group":       {member, true, ""},
		"a caller outside the reader's group": {caller("fleet-install-operators", "provider-example"), false, deniedMessage("default")},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			reviewer := &fakeReviewer{decide: authority.decide}
			handler := &Handler{Projects: []string{"provider-example"}, Resources: resources, Reviewer: reviewer}
			self := ops.Creator{Username: test.actor.Username, UID: test.actor.UID}
			response := handler.Handle(context.Background(), installationRequest(admissionv1.Create, test.actor, installation(t, self, ref), runtime.RawExtension{}))
			if response.Allowed != test.allowed {
				t.Fatalf("allowed = %v (%v)", response.Allowed, response.Result)
			}
			if !test.allowed && (response.Result.Message != test.message || response.Result.Code != http.StatusForbidden) {
				t.Fatalf("result = %d %q, want 403 %q", response.Result.Code, response.Result.Message, test.message)
			}
			if len(reviewer.calls) != 1 {
				t.Fatalf("%d reviews, want 1", len(reviewer.calls))
			}
			call := reviewer.calls[0]
			want := authorizationv1.ResourceAttributes{Verb: "get", Version: "v1", Resource: "secrets", Namespace: "default"}
			if call.project != "provider-example" || call.attributes != want {
				t.Fatalf("review = %+v", call)
			}
			if !reflect.DeepEqual(call.actor, test.actor) {
				t.Fatalf("reviewed %+v, want the caller's whole identity %+v", call.actor, test.actor)
			}
		})
	}
}

// TestBootstrapSecretReviewFailsClosed: a review that cannot be made, or a
// handler with no reviewer, refuses the create.
func TestBootstrapSecretReviewFailsClosed(t *testing.T) {
	staff := caller("staff-example", "provider-example")
	self := ops.Creator{Username: "staff-example", UID: "staff-example-uid"}
	create := installationRequest(admissionv1.Create, staff, installation(t, self, &ops.BootstrapSecretReference{Name: secretName}), runtime.RawExtension{})
	failing := &fakeReviewer{decide: func(authenticationv1.UserInfo, authorizationv1.ResourceAttributes) (bool, error) {
		return true, errors.New("connection refused")
	}}
	for name, handler := range map[string]*Handler{
		"a review that errors": {Projects: []string{"provider-example"}, Resources: resources, Reviewer: failing},
		"no reviewer":          {Projects: []string{"provider-example"}, Resources: resources},
	} {
		t.Run(name, func(t *testing.T) {
			response := handler.Handle(context.Background(), create)
			if response.Allowed || response.Result.Code != http.StatusForbidden || response.Result.Message != uncheckedMessage("default") {
				t.Fatalf("result = %v %d %q", response.Allowed, response.Result.Code, response.Result.Message)
			}
		})
	}
	t.Run("a request with no namespace", func(t *testing.T) {
		reviewer := &fakeReviewer{decide: grants{namespaceWide: map[string]bool{"user:staff-example": true}}.decide}
		handler := &Handler{Projects: []string{"provider-example"}, Resources: resources, Reviewer: reviewer}
		clusterWide := create
		clusterWide.Namespace = ""
		if response := handler.Handle(context.Background(), clusterWide); response.Allowed || len(reviewer.calls) != 0 {
			t.Fatalf("allowed = %v after %d reviews", response.Allowed, len(reviewer.calls))
		}
	})
}

// TestNoBootstrapSecretNoReview: a create that names no Secret is decided on
// its creator alone, as before, and a create whose creator is not the caller
// is refused before any review.
func TestNoBootstrapSecretNoReview(t *testing.T) {
	tripwire := &fakeReviewer{decide: func(authenticationv1.UserInfo, authorizationv1.ResourceAttributes) (bool, error) {
		t.Error("a review was made")
		return false, errors.New("unexpected")
	}}
	handler := &Handler{Projects: []string{"provider-example"}, Resources: resources, Reviewer: tripwire}
	staff := caller("staff-example", "provider-example")
	self := ops.Creator{Username: "staff-example", UID: "staff-example-uid"}
	if response := handler.Handle(context.Background(), installationRequest(admissionv1.Create, staff, installation(t, self, nil), runtime.RawExtension{})); !response.Allowed {
		t.Fatalf("a create without a Secret was refused: %v", response.Result)
	}
	forged := installation(t, ops.Creator{Username: "other", UID: "other-uid"}, &ops.BootstrapSecretReference{Name: secretName})
	if response := handler.Handle(context.Background(), installationRequest(admissionv1.Create, staff, forged, runtime.RawExtension{})); response.Allowed {
		t.Fatal("a forged creator was allowed")
	}
	if len(tripwire.calls) != 0 {
		t.Fatalf("%d reviews", len(tripwire.calls))
	}
}

// TestBootstrapSecretRefIsReadExactly: the key is matched exactly, as the
// API server matches it, and any value there, null included, is reviewed.
func TestBootstrapSecretRefIsReadExactly(t *testing.T) {
	staff := caller("staff-example", "provider-example")
	creator := `"creator":{"username":"staff-example","uid":"staff-example-uid"}`
	for name, test := range map[string]struct {
		spec     string
		reviewed bool
	}{
		"a name":           {`{` + creator + `,"bootstrapSecretRef":{"name":"` + secretName + `"}}`, true},
		"a name and a pin": {`{` + creator + `,"bootstrapSecretRef":{"name":"` + secretName + `","digest":"sha256:` + fmt.Sprintf("%064x", 1) + `"}}`, true},
		"null":             {`{` + creator + `,"bootstrapSecretRef":null}`, true},
		"an empty object":  {`{` + creator + `,"bootstrapSecretRef":{}}`, true},
		"another case":     {`{` + creator + `,"BootstrapSecretRef":{"name":"` + secretName + `"}}`, false},
		"absent":           {`{` + creator + `}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			reviewer := &fakeReviewer{decide: grants{}.decide}
			handler := &Handler{Projects: []string{"provider-example"}, Resources: resources, Reviewer: reviewer}
			raw := runtime.RawExtension{Raw: []byte(`{"spec":` + test.spec + `}`)}
			response := handler.Handle(context.Background(), installationRequest(admissionv1.Create, staff, raw, runtime.RawExtension{}))
			if reviewed := len(reviewer.calls) == 1; reviewed != test.reviewed || response.Allowed == test.reviewed {
				t.Fatalf("reviewed = %v, allowed = %v", reviewed, response.Allowed)
			}
		})
	}
}

// TestBootstrapSecretRefCannotChange: the CRD keeps the spec immutable; the
// webhook also refuses an update that adds, changes or drops the reference,
// so the create's review always covers it.
func TestBootstrapSecretRefCannotChange(t *testing.T) {
	handler := &Handler{Projects: []string{"provider-example"}, Resources: resources}
	coordinator := caller("coordinator", "provider-example")
	self := ops.Creator{Username: "staff-example", UID: "staff-example-uid"}
	named := &ops.BootstrapSecretReference{Name: secretName}
	for name, test := range map[string]struct {
		before, after *ops.BootstrapSecretReference
		allowed       bool
	}{
		"unchanged":  {named, named, true},
		"never set":  {nil, nil, true},
		"added":      {nil, named, false},
		"renamed":    {named, &ops.BootstrapSecretReference{Name: "another"}, false},
		"pinned":     {named, &ops.BootstrapSecretReference{Name: secretName, Digest: "sha256:" + fmt.Sprintf("%064x", 1)}, false},
		"dropped":    {named, nil, false},
		"same value": {&ops.BootstrapSecretReference{Name: secretName}, &ops.BootstrapSecretReference{Name: secretName}, true},
	} {
		t.Run(name, func(t *testing.T) {
			response := handler.Handle(context.Background(), installationRequest(admissionv1.Update, coordinator, installation(t, self, test.after), installation(t, self, test.before)))
			if response.Allowed != test.allowed {
				t.Fatalf("allowed = %v (%v)", response.Allowed, response.Result)
			}
		})
	}
}
