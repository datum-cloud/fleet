package registration

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"slices"
	"time"

	"go.datum.net/fleet/internal/allocation"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/controller"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/milo"
	"go.datum.net/fleet/internal/sshkeys"
	services "go.miloapis.com/service-catalog/api/v1alpha1"
	admissionv1 "k8s.io/api/admission/v1"
	authorization "k8s.io/api/authorization/v1"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/apimachinery/pkg/util/json"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

const customerPreflightPath = "/validate-customer-preflight"

func (handler *Handler) customerPreflight(ctx context.Context, request admission.Request) admission.Response {
	return handler.reviewCustomer(ctx, request, nil)
}

type MachineCreateDecision struct {
	Consumer                               controller.ProjectIdentity
	Namespace, Name                        string
	MachineUID, RequestUID, EntitlementUID types.UID
	Creator                                metal.MachineCreator
	SpecDigest                             string
	CreatedAt                              time.Time
}

func MachineSpecDigest(spec metal.MachineSpec) (string, error) {
	encoded, err := json.Marshal(spec)
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(encoded)
	return hex.EncodeToString(sum[:]), nil
}

func (handler *Handler) ReviewMachineCreate(ctx context.Context, request admission.Request) (MachineCreateDecision, error) {
	var machine metal.Machine
	if request.Resource.Resource != "machines" || request.UID == "" || request.DryRun != nil && *request.DryRun || json.Unmarshal(request.Object.Raw, &machine) != nil || machine.Name == "" || machine.Name != request.Name || machine.UID == "" || machine.CreationTimestamp.IsZero() || machine.DeletionTimestamp != nil || !slices.Contains(machine.Finalizers, allocation.MachineFinalizer) || machine.Spec.Creator == nil || *machine.Spec.Creator != (metal.MachineCreator{Username: request.UserInfo.Username, UID: request.UserInfo.UID}) || request.UserInfo.Username == "" {
		return MachineCreateDecision{}, errors.New("authenticated, named, non-dry-run Machine CREATE with API-assigned lifetime is required")
	}
	digest, err := MachineSpecDigest(machine.Spec)
	if err != nil {
		return MachineCreateDecision{}, err
	}
	var decision MachineCreateDecision
	response := handler.reviewCustomer(ctx, request, func(project Project, entitlement types.UID) {
		decision = MachineCreateDecision{Consumer: project.Identity, Namespace: machine.Namespace, Name: machine.Name, MachineUID: machine.UID, RequestUID: request.UID, EntitlementUID: entitlement, Creator: *machine.Spec.Creator, SpecDigest: digest, CreatedAt: machine.CreationTimestamp.Time.UTC()}
	})
	if !response.Allowed {
		return MachineCreateDecision{}, errors.New(response.Result.Message)
	}
	return decision, nil
}

func (handler *Handler) reviewCustomer(ctx context.Context, request admission.Request, approved func(Project, types.UID)) admission.Response {
	name, err := projectName(request.UserInfo)
	if err != nil || request.UserInfo.UID == "" || len(handler.Projects) == 0 || slices.Contains(handler.Projects, name) {
		return admission.Denied("an authenticated consumer project and caller UID are required")
	}
	checks, err := customerChecks(request)
	if err != nil {
		return admission.Denied(err.Error())
	}
	if handler.Resolve == nil || handler.Authorize == nil {
		return admission.Denied("customer admission is unavailable")
	}
	project, err := handler.Resolve(ctx, name)
	if err != nil || !project.Identity.Valid() || project.Identity.RouteName != name || project.Client == nil {
		return admission.Denied("consumer project is unavailable")
	}
	for _, attributes := range checks {
		if err := handler.Authorize(ctx, project, request.UserInfo, attributes); err != nil {
			return admission.Denied("caller permission is denied or unavailable")
		}
	}
	var entitlement services.ServiceEntitlement
	if err := project.Client.Get(ctx, client.ObjectKey{Name: milo.EntitlementName}, &entitlement); err != nil || !activeMetalEntitlement(&entitlement) {
		return admission.Denied("a current, active and unsuspended Metal entitlement is required")
	}
	current, err := handler.Resolve(ctx, name)
	if err != nil || current.Identity != project.Identity {
		return admission.Denied("consumer project lifetime changed or is unavailable")
	}
	if approved != nil {
		approved(project, entitlement.UID)
	}
	return admission.Allowed("consumer preflight passed; no capacity or execution authority is granted")
}

func activeMetalEntitlement(entitlement *services.ServiceEntitlement) bool {
	if entitlement.UID == "" || entitlement.Name != milo.EntitlementName || entitlement.DeletionTimestamp != nil || entitlement.Spec.ServiceRef.Name != milo.EntitlementName || entitlement.Status.ServiceName != milo.ServiceName || entitlement.Status.Phase != services.EntitlementPhaseActive || entitlement.Generation < 1 || entitlement.Status.ObservedGeneration != entitlement.Generation {
		return false
	}
	ready := apiMeta.FindStatusCondition(entitlement.Status.Conditions, services.ConditionTypeReady)
	suspended := apiMeta.FindStatusCondition(entitlement.Status.Conditions, services.ConditionTypeSuspended)
	return ready != nil && ready.ObservedGeneration == entitlement.Generation && ready.Status == metav1.ConditionTrue && suspended != nil && suspended.ObservedGeneration == entitlement.Generation && suspended.Status == metav1.ConditionFalse
}

func customerChecks(request admission.Request) ([]authorization.ResourceAttributes, error) {
	invalid := errors.New("unsupported customer lifecycle request")
	if request.Operation != admissionv1.Create || request.SubResource != "" || request.Namespace == "" || request.Resource.Group != metal.GroupVersion.Group || request.Resource.Version != metal.GroupVersion.Version {
		return nil, invalid
	}
	attributes := func(verb, resource, namespace, name string) authorization.ResourceAttributes {
		return authorization.ResourceAttributes{Verb: verb, Group: metal.GroupVersion.Group, Version: metal.GroupVersion.Version, Resource: resource, Namespace: namespace, Name: name}
	}
	checks := []authorization.ResourceAttributes{attributes("create", request.Resource.Resource, request.Namespace, "")}
	switch request.Resource.Resource {
	case "machines":
		var object metal.Machine
		if json.Unmarshal(request.Object.Raw, &object) != nil || object.Namespace != request.Namespace || object.Spec.MachineClassRef.Name == "" || object.Spec.MachineProfileRef.Name == "" || len(object.Spec.NetworkInterfaces) != 0 || object.Spec.InitialInstallationRef != nil || object.Spec.PowerState != "" && object.Spec.PowerState != "Off" || object.Spec.RestartRequest != "" {
			return nil, invalid
		}
		checks = append(checks, attributes("use", "machineclasses", "", object.Spec.MachineClassRef.Name), attributes("use", "machineprofiles", "", object.Spec.MachineProfileRef.Name))
	case "installations":
		var object metal.Installation
		if json.Unmarshal(request.Object.Raw, &object) != nil || object.Namespace != request.Namespace || object.Spec.MachineRef.Name == "" || object.Spec.ImageRef.Name == "" {
			return nil, invalid
		}
		if object.Spec.BootstrapConfigRef != nil {
			return nil, errors.New(custody.CustomerBootstrapUnsupported)
		}
		if _, err := sshkeys.UserData(object.Spec.SSHAuthorizedKeys); err != nil {
			return nil, err
		}
		checks = append(checks, attributes("install", "machines", request.Namespace, object.Spec.MachineRef.Name), attributes("use", "machineimages", request.Namespace, object.Spec.ImageRef.Name))
	default:
		return nil, invalid
	}
	return checks, nil
}
