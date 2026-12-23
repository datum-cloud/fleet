package registration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/go-logr/logr"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/capacity"
	"go.datum.net/fleet/internal/custody"
	admissionv1 "k8s.io/api/admission/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// CommissioningPlanPath serves the DeviceCommissioningPlan guard.
const CommissioningPlanPath = "/validate-commissioning-plan"

// guardCommissioningPlan refuses a DeviceCommissioningPlan create or delete
// that would take a qualified server off sale. A create goes ahead when
// ops.AnnotationTakesOffSale names every such server; a delete has no
// override, since a replacement plan can be created first. Updates are not
// routed here: the spec is immutable and nothing else selects a plan. State
// that cannot be read refuses, whatever the annotation says.
func (handler *Handler) guardCommissioningPlan(ctx context.Context, request admission.Request) admission.Response {
	if request.Resource.Group != ops.GroupVersion.Group || request.Resource.Resource != "devicecommissioningplans" || request.SubResource != "" || (request.Operation != admissionv1.Create && request.Operation != admissionv1.Delete) {
		return admission.Denied("the commissioning plan guard admits only DeviceCommissioningPlan creates and deletes")
	}
	name, err := projectName(request.UserInfo)
	if err != nil {
		return admission.Denied(err.Error())
	}
	if !slices.Contains(handler.Projects, name) {
		return admission.Denied("project is outside the configured provider registration scope")
	}
	project, err := handler.Resolve(ctx, name)
	if err != nil || !project.Identity.Valid() || project.Identity.RouteName != name {
		return admission.Denied("provider project lifetime is unavailable")
	}
	if request.Operation == admissionv1.Delete {
		return guardPlanDeletion(ctx, project, request)
	}
	var plan ops.DeviceCommissioningPlan
	if err := json.Unmarshal(request.Object.Raw, &plan); err != nil {
		return admission.Denied("the DeviceCommissioningPlan could not be decoded")
	}
	// A plan without these is never current. The API server sets both before
	// admission; the placeholders keep the guard from depending on it.
	if plan.UID == "" {
		plan.UID = "unassigned"
	}
	if plan.Generation < 1 {
		plan.Generation = 1
	}
	affected, err := capacity.Disqualifies(ctx, project.Client, request.Namespace, func(plans []ops.DeviceCommissioningPlan) []ops.DeviceCommissioningPlan {
		if slices.ContainsFunc(plans, func(stored ops.DeviceCommissioningPlan) bool { return stored.Name == plan.Name }) {
			// The API server answers AlreadyExists, which callers rely on.
			return plans
		}
		return append(plans, plan)
	})
	if err != nil {
		return planUnchecked(ctx, err)
	}
	var devices, ambiguous []string
	for _, device := range affected {
		devices = append(devices, device.Device)
		if device.Reason == custody.ReasonPlanAmbiguous {
			ambiguous = append(ambiguous, device.Device)
		}
	}
	accepted := strings.Split(plan.Annotations[ops.AnnotationTakesOffSale], ",")
	for index := range accepted {
		accepted[index] = strings.TrimSpace(accepted[index])
	}
	if !slices.ContainsFunc(devices, func(device string) bool { return !slices.Contains(accepted, device) }) {
		return admission.Allowed("the plan takes no server off sale that it does not name")
	}
	names := strings.Join(devices, ",")
	message := fmt.Sprintf("the plan would take %s off sale until each is qualified again; to go ahead, set the annotation %s: %q on the plan (commissioning-request burnin-plan --take-off-sale %s)", strings.Join(devices, ", "), ops.AnnotationTakesOffSale, names, names)
	if len(ambiguous) > 0 {
		message += fmt.Sprintf("; it would also leave more than one plan applying to %s, so none could be qualified: list the plans it replaces in spec.supersedes (--supersedes)", strings.Join(ambiguous, ", "))
	}
	return admission.Denied(message)
}

func guardPlanDeletion(ctx context.Context, project Project, request admission.Request) admission.Response {
	// The API server sends no name for each plan of a collection delete.
	name := request.Name
	if name == "" {
		var plan ops.DeviceCommissioningPlan
		if err := json.Unmarshal(request.OldObject.Raw, &plan); err != nil || plan.Name == "" {
			return admission.Denied("the deleted DeviceCommissioningPlan could not be decoded")
		}
		name = plan.Name
	}
	if ending, err := namespaceEnding(ctx, project, request.Namespace); err != nil {
		return planUnreadable(ctx, "get", "namespaces", err)
	} else if ending {
		return admission.Allowed("the DeviceCommissioningPlan's namespace is being deleted")
	}
	var replaces []string
	affected, err := capacity.Disqualifies(ctx, project.Client, request.Namespace, func(plans []ops.DeviceCommissioningPlan) []ops.DeviceCommissioningPlan {
		replaces = supersession(plans, name)
		return slices.DeleteFunc(plans, func(stored ops.DeviceCommissioningPlan) bool { return stored.Name == name })
	})
	if err != nil {
		return planUnchecked(ctx, err)
	}
	if len(affected) == 0 {
		return admission.Allowed("no server's qualification rests on the plan")
	}
	var devices []string
	revives := false
	for _, device := range affected {
		devices = append(devices, device.Device)
		revives = revives || device.Reason == custody.ReasonPlanAmbiguous
	}
	if revives {
		// Its replacement would not supersede the plan the server passed
		// under, so replacing it is the wrong advice here.
		return admission.Denied(fmt.Sprintf("deleting plan %s would take %s off sale until each is qualified again, because a plan it supersedes would apply again beside a newer one; first delete the plans in its spec.supersedes, then delete this one", name, strings.Join(devices, ", ")))
	}
	return admission.Denied(fmt.Sprintf("deleting plan %s would take %s off sale until each is qualified again; first create a plan that replaces it, with %s in spec.supersedes and the annotation %s: %q, then delete this one", name, strings.Join(devices, ", "), strings.Join(replaces, ", "), ops.AnnotationTakesOffSale, strings.Join(devices, ",")))
}

// supersession is the named plan and every stored plan it supersedes,
// directly or through another. A replacement that left one out would share
// its servers with that plan once the named one is deleted.
func supersession(plans []ops.DeviceCommissioningPlan, name string) []string {
	names := []string{name}
	for next := 0; next < len(names); next++ {
		for _, plan := range plans {
			if plan.Name != names[next] {
				continue
			}
			for _, older := range plan.Spec.Supersedes {
				if !slices.Contains(names, older) && slices.ContainsFunc(plans, func(stored ops.DeviceCommissioningPlan) bool { return stored.Name == older }) {
					names = append(names, older)
				}
			}
		}
	}
	return names
}

// planUnchecked refuses a write whose effect could not be worked out.
func planUnchecked(ctx context.Context, err error) admission.Response {
	resource := "the stored plans and servers"
	if unread := (*capacity.UnreadableError)(nil); errors.As(err, &unread) {
		resource = unread.Resource.String()
	}
	return planUnreadable(ctx, "list", resource, err)
}

// planUnreadable says what could not be read. The cause is only logged.
func planUnreadable(ctx context.Context, verb, resource string, err error) admission.Response {
	message := fmt.Sprintf("whether the write takes a server off sale could not be checked, because %s could not be read; try again", resource)
	if apierrors.IsForbidden(err) {
		message = fmt.Sprintf("whether the write takes a server off sale could not be checked: Fleet's admission service lacks %s permission on %s in this project; an administrator must grant it", verb, resource)
	}
	logr.FromContextOrDiscard(ctx).Error(err, message, "verb", verb, "resource", resource)
	return admission.Denied(message)
}
