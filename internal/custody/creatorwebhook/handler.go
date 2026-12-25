// Package creatorwebhook is the validating webhook that keeps a Device
// operation's spec.creator equal to the authenticated caller who created it.
//
// Milo's root API server calls it, because Milo does not evaluate admission
// policies stored in a project. The request's UserInfo is the original
// caller, as Milo's routing establishes it, with the project in its extras;
// the webhook compares spec.creator with that identity and never substitutes
// its own. It keeps no state: the API server has already authorized the
// caller to create the kind, and IAM decides which caller may create which
// kind.
//
// One create needs more than the request: an installation that names a
// bootstrap Secret. The coordinator later reads that Secret by name with its
// own identity, so the webhook asks the project's API server, through the
// Reviewer, whether the caller may get every Secret in the namespace. The
// review carries the caller's whole identity, groups included, and no
// resource name: a review by name would pass for a grant on one Secret, and
// that Secret could be deleted and another created under its name before the
// coordinator reads it. The Reviewer's credentials evaluate the review; they
// never stand in for the caller. A review that cannot be made refuses the
// create.
package creatorwebhook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	iam "go.miloapis.com/milo/pkg/apis/iam/v1alpha1"
	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// Path is where the handler is served.
const Path = "/validate-operation-creator"

// Resources are the operation plurals whose creator the webhook governs.
var Resources = []string{"deviceinstallations", "devicewipes", "devicepoweroperations", "devicecommissionings", "devicecommissioningplans", "devicecommissioningplanapprovals", "devicediskwipes", "devicebmcresets", "devicemanagementsessions", "devicereleaserecoveries", "devicewiperequests"}

// Reviewer asks a provider project's API server whether actor may do what
// attributes describe. An error means the review could not be made.
type Reviewer interface {
	Review(ctx context.Context, project string, actor authenticationv1.UserInfo, attributes authorizationv1.ResourceAttributes) (bool, error)
}

// Handler admits creates whose creator is the caller and updates that leave
// the creator unchanged. A create that names a bootstrap Secret also needs
// the caller to be able to read every Secret in its namespace.
type Handler struct {
	// Projects is the provider scope. Device operations exist only there.
	Projects []string
	// Resources are the operation plurals the handler governs.
	Resources []string
	// Reviewer checks a caller who names a bootstrap Secret. Nil refuses
	// every such create.
	Reviewer Reviewer
}

// SecretRead is the review for a create that names a bootstrap Secret: get
// on Secrets in the namespace, with no resource name, so only a caller who
// may read every Secret there passes.
func SecretRead(namespace string) authorizationv1.ResourceAttributes {
	return authorizationv1.ResourceAttributes{Verb: "get", Group: "", Version: "v1", Resource: "secrets", Namespace: namespace}
}

// creatorOf reads spec.creator with exact, case-sensitive keys, as the API
// server does. encoding/json into a struct would match keys without regard
// to case and let a later duplicate win.
func creatorOf(raw []byte) (*ops.Creator, error) {
	var object map[string]any
	if err := json.Unmarshal(raw, &object); err != nil {
		return nil, err
	}
	spec, _ := object["spec"].(map[string]any)
	value, ok := spec["creator"]
	if !ok {
		return nil, nil
	}
	fields, ok := value.(map[string]any)
	if !ok {
		return nil, errors.New("spec.creator is not an object")
	}
	username, _ := fields["username"].(string)
	uid, _ := fields["uid"].(string)
	return &ops.Creator{Username: username, UID: uid}, nil
}

// bootstrapSecretRef reads spec.bootstrapSecretRef with exact keys. Any value
// at the key, null included, counts as present, so nothing that names a
// Secret can pass unreviewed.
func bootstrapSecretRef(raw []byte) (any, bool, error) {
	var object map[string]any
	if err := json.Unmarshal(raw, &object); err != nil {
		return nil, false, err
	}
	spec, _ := object["spec"].(map[string]any)
	value, ok := spec["bootstrapSecretRef"]
	return value, ok, nil
}

// sessionResource is the one operation whose spec an update may change.
const sessionResource = "devicemanagementsessions"

// specChanged reports whether an update changes spec, compared with exact
// keys as the API server stores them.
func specChanged(next, previous []byte) (bool, error) {
	var after, before map[string]any
	if err := json.Unmarshal(next, &after); err != nil {
		return false, err
	}
	if err := json.Unmarshal(previous, &before); err != nil {
		return false, err
	}
	return !reflect.DeepEqual(after["spec"], before["spec"]), nil
}

// reviewSecretRead refuses unless the caller may get every Secret in the
// namespace.
func (h *Handler) reviewSecretRead(ctx context.Context, project, namespace string, actor authenticationv1.UserInfo) admission.Response {
	unavailable := admission.Denied(fmt.Sprintf("the creator's permission to read Secrets in namespace %q could not be checked; try again", namespace))
	if h.Reviewer == nil || namespace == "" {
		return unavailable
	}
	allowed, err := h.Reviewer.Review(ctx, project, actor, SecretRead(namespace))
	if err != nil {
		return unavailable
	}
	if !allowed {
		return admission.Denied(fmt.Sprintf("the creator needs get on every Secret in namespace %q to name one on an installation; a grant on one Secret is not enough; ask for Secret read across the project", namespace))
	}
	return admission.Allowed("the creator is the caller and may read every Secret in the namespace")
}

// project returns the caller's Milo project. Milo sets these extras when it
// routes a request through a project control plane.
func project(actor authenticationv1.UserInfo) (string, error) {
	for key, expected := range map[string]string{iam.ParentKindExtraKey: "Project", iam.ParentAPIGroupExtraKey: "resourcemanager.miloapis.com"} {
		if values := actor.Extra[key]; len(values) != 1 || values[0] != expected {
			return "", errors.New("an authenticated Milo project context is required")
		}
	}
	values := actor.Extra[iam.ParentNameExtraKey]
	if len(values) != 1 || values[0] == "" || actor.Username == "" {
		return "", errors.New("an authenticated caller and project are required")
	}
	return values[0], nil
}

func (h *Handler) Handle(ctx context.Context, request admission.Request) admission.Response {
	if request.Resource.Group != ops.GroupVersion.Group || !slices.Contains(h.Resources, request.Resource.Resource) || request.SubResource != "" {
		return admission.Denied("unsupported operation creator admission request")
	}
	name, err := project(request.UserInfo)
	if err != nil {
		return admission.Denied(err.Error())
	}
	if !slices.Contains(h.Projects, name) {
		return admission.Denied("Device operations exist only in the provider projects")
	}
	switch request.Operation {
	case admissionv1.Create:
		creator, err := creatorOf(request.Object.Raw)
		if err != nil {
			return admission.Denied("the operation could not be decoded")
		}
		// A caller without a UID must leave spec.creator.uid unset.
		if creator == nil || creator.Username != request.UserInfo.Username || creator.UID != request.UserInfo.UID {
			return admission.Denied("spec.creator must be the authenticated caller's username, and UID when it has one")
		}
		if _, named, err := bootstrapSecretRef(request.Object.Raw); err != nil {
			return admission.Denied("the operation could not be decoded")
		} else if named {
			return h.reviewSecretRead(ctx, name, request.Namespace, request.UserInfo)
		}
		return admission.Allowed("the creator is the caller")
	case admissionv1.Update:
		creator, err := creatorOf(request.Object.Raw)
		if err != nil {
			return admission.Denied("the operation could not be decoded")
		}
		previous, err := creatorOf(request.OldObject.Raw)
		if err != nil || previous == nil || creator == nil || *creator != *previous {
			return admission.Denied("spec.creator cannot change")
		}
		// The one spec change a CRD allows, a session's stop request, is the
		// creator's to make. Principals match by username. Every other
		// kind's spec is immutable, so the rule names sessions only.
		if request.Resource.Resource == sessionResource {
			if changed, err := specChanged(request.Object.Raw, request.OldObject.Raw); err != nil {
				return admission.Denied("the operation could not be decoded")
			} else if changed && request.UserInfo.Username != creator.Username {
				return admission.Denied("only the operation's creator may change its spec")
			}
		}
		// The CRD keeps the spec immutable. This keeps an update from
		// naming a Secret the create was never reviewed for, should that
		// rule ever be lost.
		next, nextNamed, err := bootstrapSecretRef(request.Object.Raw)
		if err != nil {
			return admission.Denied("the operation could not be decoded")
		}
		before, beforeNamed, err := bootstrapSecretRef(request.OldObject.Raw)
		if err != nil || nextNamed != beforeNamed || !reflect.DeepEqual(next, before) {
			return admission.Denied("spec.bootstrapSecretRef cannot change")
		}
		return admission.Allowed("the creator is unchanged")
	}
	return admission.Denied("unsupported operation creator admission request")
}
