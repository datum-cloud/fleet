package assetnote

import (
	"context"
	"encoding/json"
	"reflect"
	"testing"

	iam "go.miloapis.com/milo/pkg/apis/iam/v1alpha1"
	"gomodules.xyz/jsonpatch/v2"
	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

const provider = "provider-example"

func caller(name, uid, project string) authenticationv1.UserInfo {
	return authenticationv1.UserInfo{Username: name, UID: uid, Extra: map[string]authenticationv1.ExtraValue{
		iam.ParentKindExtraKey: {"Project"}, iam.ParentAPIGroupExtraKey: {"resourcemanager.miloapis.com"}, iam.ParentNameExtraKey: {project},
	}}
}

func note(author *ops.Creator, text string) []byte {
	spec := map[string]any{
		"targetRef": map[string]any{"apiGroup": "fleet.datumapis.com", "kind": "Device", "name": "server-example-001", "uid": "00000000-0000-4000-8000-000000000001"},
		"type":      "Note", "text": text,
	}
	if author != nil {
		value := map[string]any{"username": author.Username}
		if author.UID != "" {
			value["uid"] = author.UID
		}
		spec["author"] = value
	}
	raw, _ := json.Marshal(map[string]any{"apiVersion": "fleet.datumapis.com/v1alpha1", "kind": "AssetNote", "metadata": map[string]any{"name": "note-1", "namespace": "default"}, "spec": spec})
	return raw
}

func request(operation admissionv1.Operation, actor authenticationv1.UserInfo, object, old []byte) admission.Request {
	return admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{
		Operation: operation, UserInfo: actor,
		Resource: metav1.GroupVersionResource{Group: "fleet.datumapis.com", Version: "v1alpha1", Resource: "assetnotes"},
		Object:   runtime.RawExtension{Raw: object}, OldObject: runtime.RawExtension{Raw: old},
	}}
}

// TestMutatorForcesTheAuthor writes the caller over whatever the client sent.
func TestMutatorForcesTheAuthor(t *testing.T) {
	mutator := Mutator{Projects: []string{provider}}
	staff := caller("staff@example.com", "staff-uid", provider)
	for name, sent := range map[string]*ops.Creator{"none": nil, "someone else": {Username: "other@example.com", UID: "other-uid"}, "the caller": {Username: "staff@example.com", UID: "staff-uid"}} {
		t.Run(name, func(t *testing.T) {
			response := mutator.Handle(context.Background(), request(admissionv1.Create, staff, note(sent, "Swapped disk 2"), nil))
			if !response.Allowed || len(response.Patches) != 1 {
				t.Fatalf("response = %+v", response)
			}
			want := jsonpatch.NewOperation("add", "/spec/author", map[string]any{"username": "staff@example.com", "uid": "staff-uid"})
			if sent != nil {
				want.Operation = "replace"
			}
			got, _ := json.Marshal(response.Patches[0])
			expected, _ := json.Marshal(want)
			if string(got) != string(expected) {
				t.Fatalf("patch = %s, want %s", got, expected)
			}
		})
	}
	// A credential without a UID, such as a client certificate, is recorded
	// without one.
	response := mutator.Handle(context.Background(), request(admissionv1.Create, caller("bm-tool", "", provider), note(&ops.Creator{Username: "x", UID: "y"}, "Wiped"), nil))
	got, _ := json.Marshal(response.Patches)
	if !response.Allowed || string(got) != `[{"op":"replace","path":"/spec/author","value":{"username":"bm-tool"}}]` {
		t.Fatalf("no-UID caller: %+v %s", response, got)
	}
}

func TestMutatorRefuses(t *testing.T) {
	mutator := Mutator{Projects: []string{provider}}
	staff := caller("staff@example.com", "staff-uid", provider)
	other := request(admissionv1.Create, staff, note(nil, "x"), nil)
	other.Resource.Resource = "devicewipes"
	status := request(admissionv1.Create, staff, note(nil, "x"), nil)
	status.SubResource = "status"
	noProject := staff
	noProject.Extra = nil
	for name, req := range map[string]admission.Request{
		"an update":                  request(admissionv1.Update, staff, note(nil, "x"), note(nil, "x")),
		"another resource":           other,
		"a subresource":              status,
		"a caller without a project": request(admissionv1.Create, noProject, note(nil, "x"), nil),
		"a consumer project":         request(admissionv1.Create, caller("customer@example.com", "c", "consumer-example"), note(nil, "x"), nil),
		"a caller without a name":    request(admissionv1.Create, caller("", "u", provider), note(nil, "x"), nil),
		"a body without a spec":      request(admissionv1.Create, staff, []byte(`{"metadata":{}}`), nil),
	} {
		if response := mutator.Handle(context.Background(), req); response.Allowed {
			t.Errorf("%s allowed", name)
		}
	}
}

func TestValidatorKeepsTheAuthorAndTheSpec(t *testing.T) {
	validator := Validator{Projects: []string{provider}}
	staff := caller("staff@example.com", "staff-uid", provider)
	self := &ops.Creator{Username: "staff@example.com", UID: "staff-uid"}
	labelled := func(raw []byte) []byte {
		var object map[string]any
		_ = json.Unmarshal(raw, &object)
		object["metadata"].(map[string]any)["labels"] = map[string]any{"team": "dfw3"}
		out, _ := json.Marshal(object)
		return out
	}
	cases := map[string]struct {
		request admission.Request
		allowed bool
	}{
		"create by the author":           {request(admissionv1.Create, staff, note(self, "Swapped disk 2"), nil), true},
		"create without an author":       {request(admissionv1.Create, staff, note(nil, "Swapped disk 2"), nil), false},
		"create in someone else's name":  {request(admissionv1.Create, staff, note(&ops.Creator{Username: "other@example.com", UID: "other-uid"}, "x"), nil), false},
		"create with another UID":        {request(admissionv1.Create, staff, note(&ops.Creator{Username: "staff@example.com", UID: "forged"}, "x"), nil), false},
		"create outside the provider":    {request(admissionv1.Create, caller("staff@example.com", "staff-uid", "consumer-example"), note(self, "x"), nil), false},
		"create of a malformed author":   {request(admissionv1.Create, staff, []byte(`{"spec":{"author":"staff@example.com"}}`), nil), false},
		"update of metadata only":        {request(admissionv1.Update, staff, labelled(note(self, "x")), note(self, "x")), true},
		"update of the text":             {request(admissionv1.Update, staff, note(self, "edited"), note(self, "x")), false},
		"update of the author":           {request(admissionv1.Update, staff, note(&ops.Creator{Username: "other@example.com"}, "x"), note(self, "x")), false},
		"update removing the author":     {request(admissionv1.Update, staff, note(nil, "x"), note(self, "x")), false},
		"delete":                         {request(admissionv1.Delete, staff, nil, note(self, "x")), true},
		"delete of an undecodable note":  {request(admissionv1.Delete, staff, nil, []byte(`{}`)), true},
		"update with an undecodable old": {request(admissionv1.Update, staff, note(self, "x"), []byte(`{}`)), false},
	}
	for name, c := range cases {
		if response := validator.Handle(context.Background(), c.request); response.Allowed != c.allowed {
			t.Errorf("%s: allowed = %v, want %v (%s)", name, response.Allowed, c.allowed, response.Result.Message)
		}
	}
}

// TestDeleteNamesTheRecord: a delete's answer names only the note, so the
// validating webhook records the note's record in the delete's audit event.
func TestDeleteNamesTheRecord(t *testing.T) {
	validator := Validator{Projects: []string{provider}}
	admin := caller("admin@example.com", "admin-uid", provider)
	response := validator.Handle(context.Background(), request(admissionv1.Delete, admin, nil, note(&ops.Creator{Username: "staff@example.com"}, "x")))
	want := map[string]string{"note-type": "Note", "target-api-group": "fleet.datumapis.com", "target-kind": "Device", "target-name": "server-example-001", "target-uid": "00000000-0000-4000-8000-000000000001"}
	if !response.Allowed || !reflect.DeepEqual(response.AuditAnnotations, want) {
		t.Fatalf("response = %+v", response)
	}
	// A delete is never refused, even for a note the webhook cannot read.
	response = validator.Handle(context.Background(), request(admissionv1.Delete, admin, nil, []byte(`not json`)))
	if !response.Allowed || response.AuditAnnotations != nil {
		t.Fatalf("undecodable note: %+v", response)
	}
}
