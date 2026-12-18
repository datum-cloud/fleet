// Package assetnote records who wrote an AssetNote.
//
// Milo's root API server calls both webhooks, because Milo does not evaluate
// admission policies stored in a project. The request's UserInfo is the
// original caller, as Milo's routing establishes it, with the project in its
// extras. The mutating webhook writes that caller into spec.author on create,
// replacing any author the client sent. The validating webhook, which runs
// after every mutating webhook, refuses a create whose author is not the
// caller and any change to a note's spec. The same handler, behind a
// separate fail-open delete webhook, admits every delete and records the
// deleted note's record in the delete's audit event so the deletion's
// activity names it. A reader can therefore trust
// spec.author: only these webhooks could have set it. Neither webhook reads
// anything, keeps state or holds credentials.
//
// The CRD also keeps the spec immutable. The validating webhook repeats that
// rule so the author stays fixed should the CRD rule ever be lost.
package assetnote

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"slices"

	iam "go.miloapis.com/milo/pkg/apis/iam/v1alpha1"
	"gomodules.xyz/jsonpatch/v2"
	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

const (
	// MutatePath and ValidatePath are where the handlers are served.
	MutatePath   = "/mutate-asset-note-author"
	ValidatePath = "/validate-asset-note-author"
	// Resource is the plural the webhooks govern.
	Resource = "assetnotes"
)

// Mutator sets spec.author to the caller on create.
type Mutator struct {
	// Projects is the provider scope. Notes exist only there.
	Projects []string
}

// Validator admits creates whose author is the caller and updates that
// leave the spec unchanged.
type Validator struct {
	// Projects is the provider scope. Notes exist only there.
	Projects []string
}

// author returns the author for an authenticated caller in one of the
// provider projects. Milo sets the parent extras when it routes a request
// through a project control plane, and overwrites any the client supplied.
// A caller without a UID is recorded without one.
func author(projects []string, actor authenticationv1.UserInfo) (ops.Creator, error) {
	for key, expected := range map[string]string{iam.ParentKindExtraKey: "Project", iam.ParentAPIGroupExtraKey: "resourcemanager.miloapis.com"} {
		if values := actor.Extra[key]; len(values) != 1 || values[0] != expected {
			return ops.Creator{}, errors.New("an authenticated Milo project context is required")
		}
	}
	names := actor.Extra[iam.ParentNameExtraKey]
	if len(names) != 1 || names[0] == "" || actor.Username == "" {
		return ops.Creator{}, errors.New("an authenticated caller and project are required")
	}
	if !slices.Contains(projects, names[0]) {
		return ops.Creator{}, errors.New("asset notes exist only in the provider projects")
	}
	return ops.Creator{Username: actor.Username, UID: actor.UID}, nil
}

func supported(request admission.Request) bool {
	return request.Resource.Group == ops.GroupVersion.Group && request.Resource.Version == ops.GroupVersion.Version &&
		request.Resource.Resource == Resource && request.SubResource == ""
}

// decode reads the object with exact, case-sensitive keys, as the API
// server does. encoding/json into a struct would match keys without regard
// to case and let a later duplicate win.
func decode(raw []byte) (map[string]any, error) {
	var object map[string]any
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	if err := decoder.Decode(&object); err != nil {
		return nil, err
	}
	spec, ok := object["spec"].(map[string]any)
	if !ok {
		return nil, errors.New("spec is not an object")
	}
	return spec, nil
}

// authorOf returns spec.author, or nil when it is absent.
func authorOf(spec map[string]any) (*ops.Creator, error) {
	value, ok := spec["author"]
	if !ok {
		return nil, nil
	}
	fields, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("spec.author is not an object")
	}
	username, _ := fields["username"].(string)
	uid, _ := fields["uid"].(string)
	return &ops.Creator{Username: username, UID: uid}, nil
}

func (m Mutator) Handle(_ context.Context, request admission.Request) admission.Response {
	if !supported(request) || request.Operation != admissionv1.Create {
		return admission.Denied("unsupported asset note admission request")
	}
	caller, err := author(m.Projects, request.UserInfo)
	if err != nil {
		return admission.Denied(err.Error())
	}
	spec, err := decode(request.Object.Raw)
	if err != nil {
		return admission.Denied("the note could not be decoded")
	}
	// Patch only the author, so nothing else in the request is re-encoded.
	// A caller without a UID gets an author without one.
	value := map[string]any{"username": caller.Username}
	if caller.UID != "" {
		value["uid"] = caller.UID
	}
	operation := "add"
	if _, ok := spec["author"]; ok {
		operation = "replace"
	}
	return admission.Patched("the author is the caller", jsonpatch.NewOperation(operation, "/spec/author", value))
}

func (v Validator) Handle(_ context.Context, request admission.Request) admission.Response {
	if !supported(request) {
		return admission.Denied("unsupported asset note admission request")
	}
	switch request.Operation {
	case admissionv1.Create:
		expected, err := author(v.Projects, request.UserInfo)
		if err != nil {
			return admission.Denied(err.Error())
		}
		spec, err := decode(request.Object.Raw)
		if err != nil {
			return admission.Denied("the note could not be decoded")
		}
		got, err := authorOf(spec)
		if err != nil || got == nil || *got != expected {
			return admission.Denied("spec.author must be the authenticated caller's username, and UID when it has one")
		}
		return admission.Allowed("the author is the caller")
	case admissionv1.Update:
		spec, err := decode(request.Object.Raw)
		if err != nil {
			return admission.Denied("the note could not be decoded")
		}
		previous, err := decode(request.OldObject.Raw)
		if err != nil {
			return admission.Denied("the note could not be decoded")
		}
		if !reflect.DeepEqual(spec, previous) {
			return admission.Denied("a note's spec is immutable after create; write a new note instead")
		}
		return admission.Allowed("the spec is unchanged")
	case admissionv1.Delete:
		// A delete is never refused here; IAM decides who may delete. The
		// API server answers a custom resource's delete with a Status that
		// names only the note, so the webhook records the note's record in
		// the delete's audit event, where the note ActivityPolicy reads it.
		response := admission.Allowed("a note admin may delete a note")
		if spec, err := decode(request.OldObject.Raw); err == nil {
			response.AuditAnnotations = DeleteAnnotations(spec)
		}
		return response
	}
	return admission.Denied("unsupported asset note admission request")
}

// DeleteAnnotations are the audit annotations the delete webhook adds to
// a note's delete: the note's type and the record it was about. The API
// server prefixes each key with the webhook's name, as in
// deletes.assetnotes.fleet.datumapis.com/target-uid. A value the note lacks is
// left out.
func DeleteAnnotations(spec map[string]any) map[string]string {
	out := map[string]string{}
	if value, ok := spec["type"].(string); ok && value != "" {
		out["note-type"] = value
	}
	target, _ := spec["targetRef"].(map[string]any)
	for key, field := range map[string]string{"target-api-group": "apiGroup", "target-kind": "kind", "target-name": "name", "target-uid": "uid"} {
		if value, ok := target[field].(string); ok && value != "" {
			out[key] = value
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}
