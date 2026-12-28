// Package registration admits inert MachineCapacity records.
//
// Every MachineCapacity write is governed, whatever its name. A capacity
// belongs to one slot, a DeviceClaim, and is named from it. It is created
// either planned, with no Device, or installed, with the Device recorded at
// the slot. A planned capacity is attached to its Device later, once, by a
// staff update that passes the same checks as an installed registration.
//
// The webhook keeps no state of its own. Every decision is made against live
// Devices, DeviceClaims and capacities in the configured provider projects,
// so the API server remains the only store. One capacity per slot is enforced
// by the API server itself: the capacity name is derived from its
// DeviceClaim, and two creates for the same slot collide on that name. A
// Device belongs to one claim and is attached only to that claim's capacity,
// so one Device backs at most one capacity by construction.
package registration

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"

	"github.com/go-logr/logr"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/capacity"
	"go.datum.net/fleet/internal/controller"
	iam "go.miloapis.com/milo/pkg/apis/iam/v1alpha1"
	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

const (
	DeviceUIDAnnotation     = capacity.RegisteredDeviceUID
	DeviceVersionAnnotation = "fleet.datumapis.com/registration-device-version"
	OperationAnnotation     = "fleet.datumapis.com/registration-operation"

	// InventoryNamespace is the only namespace registration reads and writes.
	InventoryNamespace = "default"
)

// CapacityName is the only name a registered capacity for the slot the
// DeviceClaim names may have: the claim's own name. Because the API server
// rejects a second object with the same name, concurrent registrations of one
// slot cannot both persist.
func CapacityName(deviceClaimName string) string {
	return deviceClaimName
}

type Project struct {
	Identity controller.ProjectIdentity
	Client   client.Client
}

type Handler struct {
	// Projects is the complete provider scope. Duplicate identities are
	// searched across all of it.
	Projects []string
	Resolve  func(context.Context, string) (Project, error)
	// Authorize runs a SubjectAccessReview for the caller with the given
	// attributes. It returns ErrAuthorizationUnavailable when the review
	// cannot be made, and another error when the caller is not allowed.
	Authorize func(ctx context.Context, project Project, actor authenticationv1.UserInfo, attributes authorizationv1.ResourceAttributes) error
	// Cleaning resolves a cleaning policy name to its digest. It returns
	// capacity.ErrUnresolved for a name that does not resolve. Nil reads the
	// policy in the request’s provider project and namespace.
	Cleaning capacity.CleaningResolver
	// Projectors are the usernames of the capacity projector, the only
	// identity that may write the status of registered capacity.
	Projectors []string
	// Managers are the usernames of the Fleet manager's Milo identity. With
	// the Projectors they are Fleet's own service identities: they inherit
	// the provider role, yet capacity is registered by staff, so none of them
	// creates, changes or deletes capacity.
	Managers []string

	UUIDCompleter string
	Log           logr.Logger
}

const SharedIdentity = "shares recorded hardware identity"

// PoolLabel is the label a MachineClass selects capacity by.
const PoolLabel = "fleet.datumapis.com/capacity-pool"

var systemUUIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

func eligible(device *inventory.Device) bool {
	if reference := device.Spec.ProviderHostRef; reference != nil && (strings.TrimSpace(reference.System) == "" || strings.TrimSpace(reference.Type) == "" || strings.TrimSpace(reference.ID) == "") {
		return false
	}
	serial := strings.ToLower(strings.TrimSpace(device.Spec.Identity.Serial))
	uuid := device.Spec.Identity.SystemUUID
	return inventory.CapacityBackingError(device) == nil && serial != "" && !slices.Contains([]string{"unknown", "none", "n/a", "default string", "to be filled by o.e.m."}, serial) && systemUUIDPattern.MatchString(uuid) && uuid != "00000000-0000-0000-0000-000000000000" && uuid != "ffffffff-ffff-ffff-ffff-ffffffffffff"
}

func projectName(actor authenticationv1.UserInfo) (string, error) {
	for key, expected := range map[string]string{iam.ParentKindExtraKey: "Project", iam.ParentAPIGroupExtraKey: "resourcemanager.miloapis.com"} {
		if values := actor.Extra[key]; len(values) != 1 || values[0] != expected {
			return "", errors.New("authenticated Milo project context is required")
		}
	}
	values := actor.Extra[iam.ParentNameExtraKey]
	if len(values) != 1 || values[0] == "" || actor.Username == "" {
		return "", errors.New("authenticated actor and project identity are required")
	}
	return values[0], nil
}

func (handler *Handler) Handle(ctx context.Context, request admission.Request) admission.Response {
	if request.Resource.Group != metal.GroupVersion.Group || request.Resource.Resource != "machinecapacities" {
		return admission.Denied("unsupported registration admission resource")
	}
	name, err := projectName(request.UserInfo)
	if err != nil {
		return admission.Denied(err.Error())
	}
	if !slices.Contains(handler.Projects, name) {
		return admission.Denied("project is outside the configured provider registration scope")
	}
	if request.SubResource == "" && (slices.Contains(handler.Managers, request.UserInfo.Username) || slices.Contains(handler.Projectors, request.UserInfo.Username)) {
		return admission.Denied(serviceRefused)
	}
	switch {
	case request.SubResource == "status" && request.Operation == admissionv1.Update:
		// Only the capacity projector writes the status of registered
		// capacity. The status subresource ignores metadata and spec.
		if !slices.Contains(handler.Projectors, request.UserInfo.Username) {
			return admission.Denied("only the capacity projector writes the status of registered capacity")
		}
		return admission.Allowed("the capacity projector writes derived status")
	case request.SubResource != "":
		return admission.Denied(mutationDisabled)
	case request.Operation == admissionv1.Update:
		if err := handler.evaluateUpdate(ctx, name, request); err != nil {
			return admission.Denied(err.Error())
		}
		return admission.Allowed("only fields the registration rules let change changed")
	case request.Operation == admissionv1.Delete:
		if err := handler.evaluateDelete(ctx, name, request); err != nil {
			return admission.Denied(err.Error())
		}
		return admission.Allowed("the capacity is Disabled, has no live Device of its registered incarnation and no allocation names it")
	case request.Operation != admissionv1.Create:
		return admission.Denied(mutationDisabled)
	}
	if err := handler.evaluate(ctx, name, request); err != nil {
		return admission.Denied(err.Error())
	}
	return admission.Allowed("inert inventory registration only; no availability or preparation authority")
}

const serviceRefused = "capacity is registered by staff; service identities cannot change it"

// slotNamed refuses capacity whose name is not the one derived from its
// DeviceClaim. Every create and update is held to it, so no capacity can
// occupy a slot's name space or escape the slot's rules under another name.
func slotNamed(capacity *metal.MachineCapacity) error {
	if capacity.Spec.DeviceClaimRef.Name == "" {
		return errors.New("registration requires the DeviceClaim of the slot")
	}
	if capacity.Name != CapacityName(capacity.Spec.DeviceClaimRef.Name) {
		return fmt.Errorf("capacity name must be %q, derived from its DeviceClaim, so one slot has only one capacity", CapacityName(capacity.Spec.DeviceClaimRef.Name))
	}
	return nil
}

const mutationDisabled = "registered capacity changes only its allocation policy, cleaning policy, pool label, Location, reservation, reservation release policy, HTTPS install target and adoption, and while planned its expected machine profile and delivery date; registration annotations cannot be added, changed or removed except by attaching a Device"

// ChangeReasonAnnotation carries the reason staff give for a write, in the
// same request, so the activity policies can add it to the sentence they
// record. It describes the request and grants nothing, so registered
// capacity accepts it beside any change it allows, and on its own.
const ChangeReasonAnnotation = "fleet.datumapis.com/change-reason"

// evaluateUpdate admits an update of capacity. An update that sets the
// Device of planned capacity is an attach; see evaluateAttach. Otherwise
// the update changes only the allocation policy, the cleaning policy
// reference, the pool label, the Location, the reservation, the reservation
// release policy, the HTTPS install target and the adoption, and, while the
// capacity is planned, its expected machine profile and delivery date.
// Planned capacity stays Disabled and has no HTTPS install target or
// adoption; adopted capacity follows evaluateAdoption. While the capacity is
// Enabled, the only change is to Disabled or to its reservation and its
// release policy, which change who may hold the server and nothing about
// the server. A change of the reservation, its release policy or the adoption
// also needs the reserve permission; see reservationChanged. Enabling
// requires, at the time of the update, the caller's update permission, the
// annotated Device incarnation Active, no duplicate identity in the provider
// scope, a resolving cleaning policy and a pool label.
func (handler *Handler) evaluateUpdate(ctx context.Context, name string, request admission.Request) error {
	var next, previous metal.MachineCapacity
	if err := json.Unmarshal(request.Object.Raw, &next); err != nil {
		return err
	}
	if err := json.Unmarshal(request.OldObject.Raw, &previous); err != nil {
		return err
	}
	if err := slotNamed(&previous); err != nil {
		return err
	}
	if reservationChanged(previous.Spec, next.Spec) {
		// Review before any allocation, Device or policy is read, so an
		// unauthorized caller learns nothing from the rules below.
		project, err := handler.Resolve(ctx, name)
		if err != nil || !project.Identity.Valid() || project.Identity.RouteName != name {
			return errors.New("provider project lifetime is unavailable")
		}
		if err := handler.mayReserve(ctx, project, request.UserInfo, next.Name); err != nil {
			return err
		}
	}
	switch {
	case !previous.Spec.HasDevice() && next.Spec.HasDevice():
		return handler.evaluateAttach(ctx, name, request, previous, next)
	case previous.Spec.HasDevice() && !reflect.DeepEqual(previous.Spec.DeviceRef, next.Spec.DeviceRef):
		return errors.New("deviceRef is set once; an attached Device can be neither changed nor cleared")
	case !onlyChangeableFields(previous, next):
		return errors.New(mutationDisabled)
	case !next.Spec.HasDevice():
		return handler.evaluatePlannedUpdate(ctx, name, request.UserInfo, previous, next)
	}
	if err := handler.evaluateAdoption(ctx, name, request, previous, next); err != nil {
		return err
	}
	enabled := func(capacity metal.MachineCapacity) bool { return capacity.Spec.AllocationPolicy == "Enabled" }
	unchanged := previous.Spec.AllocationPolicy == next.Spec.AllocationPolicy && reflect.DeepEqual(previous.Spec.CleaningPolicyRef, next.Spec.CleaningPolicyRef) && previous.Labels[PoolLabel] == next.Labels[PoolLabel]
	switch {
	case unchanged:
		// An identical update, such as an unchanged apply, changes nothing.
		return nil
	case next.Spec.AllocationPolicy != "Enabled" && next.Spec.AllocationPolicy != "Disabled":
		return errors.New("the allocation policy is Enabled or Disabled")
	case enabled(previous) && (enabled(next) || !reflect.DeepEqual(previous.Spec.CleaningPolicyRef, next.Spec.CleaningPolicyRef) || previous.Labels[PoolLabel] != next.Labels[PoolLabel]):
		return errors.New("enabled capacity changes only to Disabled; disable it before changing its cleaning policy or pool")
	case !enabled(next):
		return nil
	}
	project, err := handler.Resolve(ctx, name)
	if err != nil || !project.Identity.Valid() || project.Identity.RouteName != name {
		return errors.New("provider project lifetime is unavailable")
	}
	if err := handler.Authorize(ctx, project, request.UserInfo, inventoryAccess("update", metal.GroupVersion, "machinecapacities", next.Name)); err != nil {
		return err
	}
	if err := handler.Authorize(ctx, project, request.UserInfo, inventoryAccess("get", inventory.GroupVersion, "devices", next.Spec.DeviceName())); err != nil {
		return err
	}
	device := &inventory.Device{}
	if err := project.Client.Get(ctx, client.ObjectKey{Namespace: request.Namespace, Name: next.Spec.DeviceName()}, device); err != nil {
		if apierrors.IsNotFound(err) {
			return errors.New("capacity cannot leave Disabled: its Device does not exist")
		}
		return errors.New("capacity cannot leave Disabled: its Device is unavailable")
	}
	if string(device.UID) != next.Annotations[DeviceUIDAnnotation] || !device.DeletionTimestamp.IsZero() {
		return errors.New("capacity cannot leave Disabled: its Device is another incarnation than the one registered")
	}
	if device.Spec.ClaimRef.Name != next.Spec.DeviceClaimRef.Name {
		return errors.New("capacity cannot leave Disabled: its Device does not belong to the capacity's DeviceClaim")
	}
	if lifecycle := inventory.LifecycleOf(device); lifecycle != inventory.DeviceActive {
		return fmt.Errorf("capacity cannot leave Disabled: its Device is %s; only an Active Device can back available capacity", lifecycle)
	}
	if !eligible(device) {
		return errors.New("capacity cannot leave Disabled: its Device no longer records a complete, non-placeholder identity")
	}
	if next.Labels[PoolLabel] == "" {
		return errors.New("capacity cannot leave Disabled without a " + PoolLabel + " label")
	}
	resolve := handler.Cleaning
	if resolve == nil {
		resolve = capacity.Policies(project.Client, request.Namespace)
	}
	if next.Spec.CleaningPolicyRef.Name == "" {
		return errors.New("capacity cannot leave Disabled without a cleaning policy")
	}
	if _, err := resolve(ctx, next.Spec.CleaningPolicyRef.Name); errors.Is(err, capacity.ErrUnresolved) {
		return fmt.Errorf("capacity cannot leave Disabled: cleaning policy %q does not resolve", next.Spec.CleaningPolicyRef.Name)
	} else if err != nil {
		return errors.New("capacity cannot leave Disabled: the cleaning policy owner is unavailable")
	}
	return handler.duplicates(ctx, name, device)
}

// reservationChanged reports whether a write changes who a server is for: the
// consumer it is reserved for, whether ending the reservation takes the server
// back, or the adoption, which hands the server to the reserved project with
// the workload it runs. An empty release policy means Retain, so the CRD's
// default is no change from a record without one.
func reservationChanged(previous, next metal.MachineCapacitySpec) bool {
	return !reflect.DeepEqual(previous.ReservedFor, next.ReservedFor) ||
		previous.ReclaimsOnReservationRelease() != next.ReclaimsOnReservationRelease() ||
		!reflect.DeepEqual(previous.Adoption, next.Adoption)
}

// capacityReserverRole is the role that grants the reserve permission. A
// refusal names it, so a caller knows what to ask for.
const capacityReserverRole = "metal.datumapis.com-capacity-reserver"

// mayReserve checks the caller's own reserve permission on the capacity. Name
// is empty for a create, when there is no capacity to name yet. A review that
// cannot be made refuses.
func (handler *Handler) mayReserve(ctx context.Context, project Project, actor authenticationv1.UserInfo, name string) error {
	if err := handler.Authorize(ctx, project, actor, inventoryAccess("reserve", metal.GroupVersion, "machinecapacities", name)); err != nil {
		return fmt.Errorf("setting, changing or ending a reservation or an adoption needs the reserve permission, which the role %s grants: %w", capacityReserverRole, err)
	}
	return nil
}

// onlyChangeableFields reports whether an update that attaches no Device
// changes nothing but the allocation policy, the cleaning policy reference,
// the pool label, the Location, the reservation, the reservation release
// policy, the HTTPS install target and the adoption, and, while the
// capacity is planned, its expected machine profile and delivery date. The
// adoption has its own rules; see evaluateAdoption. Once a Device is attached
// the expectations are history and are frozen. The DeviceClaim, the Device,
// the reclaim policy and all other metadata, the registration annotations
// included, never change here.
func onlyChangeableFields(previous, next metal.MachineCapacity) bool {
	planned := !previous.Spec.HasDevice()
	strip := func(capacity metal.MachineCapacity) metal.MachineCapacity {
		capacity.Spec.AllocationPolicy, capacity.Spec.CleaningPolicyRef, capacity.Spec.ReservedFor, capacity.Spec.ReservationReleasePolicy = "", metal.LocalReference{}, nil, ""
		capacity.Spec.LocationRef = nil
		capacity.Spec.HTTPSInstall = nil
		capacity.Spec.Adoption = nil
		if planned {
			capacity.Spec.ExpectedMachineProfileRef, capacity.Spec.ExpectedDelivery = nil, ""
		}
		capacity = withoutVolatile(capacity)
		annotations := map[string]string{}
		for key, value := range capacity.Annotations {
			if key != ChangeReasonAnnotation {
				annotations[key] = value
			}
		}
		capacity.Annotations = annotations
		return capacity
	}
	return reflect.DeepEqual(strip(previous), strip(next))
}

// withoutVolatile clears what the API server writes and what no admission
// rule compares: status, the resource version, the generation and managed
// fields. It also clears the pool label, which the callers judge on its own.
func withoutVolatile(capacity metal.MachineCapacity) metal.MachineCapacity {
	capacity.Status = metal.MachineCapacityStatus{}
	labels := map[string]string{}
	for key, value := range capacity.Labels {
		if key != PoolLabel {
			labels[key] = value
		}
	}
	capacity.Labels = labels
	capacity.ResourceVersion, capacity.Generation, capacity.ManagedFields = "", 0, nil
	return capacity
}

// evaluatePlannedUpdate admits an update of capacity that stays planned. It
// stays Disabled, keeps an expected machine profile that names an existing
// MachineProfile, and has no HTTPS install target, which names a disk of a
// Device it does not have. A reservation is admitted as on installed
// capacity: the CRD checks the tenant kind.
func (handler *Handler) evaluatePlannedUpdate(ctx context.Context, name string, actor authenticationv1.UserInfo, previous, next metal.MachineCapacity) error {
	switch {
	case next.Spec.AllocationPolicy != "Disabled":
		return errors.New("capacity cannot leave Disabled: no Device is attached; planned capacity is never available")
	case next.Spec.HTTPSInstall != nil:
		return errors.New("planned capacity has no HTTPS install target; set it after a Device is attached")
	case next.Spec.Adoption != nil:
		return errors.New("planned capacity adopts nothing; adopt after a Device is attached")
	case next.Spec.ExpectedMachineProfileRef == nil || next.Spec.ExpectedMachineProfileRef.Name == "":
		return errors.New("planned capacity requires expectedMachineProfileRef")
	case reflect.DeepEqual(previous.Spec.ExpectedMachineProfileRef, next.Spec.ExpectedMachineProfileRef):
		return nil
	}
	project, err := handler.Resolve(ctx, name)
	if err != nil || !project.Identity.Valid() || project.Identity.RouteName != name {
		return errors.New("provider project lifetime is unavailable")
	}
	return handler.profileExists(ctx, project, actor, next.Spec.ExpectedMachineProfileRef.Name)
}

// evaluateDelete admits the delete of capacity, whatever its name, only when
// it is Disabled, it has no Device attached or its annotated Device is missing,
// another incarnation or Retired, no MachineAllocation that is not Released
// names it, and the caller may delete it and, when it is reserved or adopted,
// may reserve it. Enabling needs an Active Device of the annotated
// incarnation, so the capacity stays Disabled. An allocator that selected
// the capacity while it was Enabled re-reads it after creating its
// allocation and withdraws the allocation if the capacity is gone or
// Disabled, before it claims the Device.
func (handler *Handler) evaluateDelete(ctx context.Context, name string, request admission.Request) error {
	var registered metal.MachineCapacity
	if err := json.Unmarshal(request.OldObject.Raw, &registered); err != nil {
		return err
	}
	if registered.Spec.AllocationPolicy != "Disabled" {
		return errors.New("disable the capacity before deleting it")
	}
	project, err := handler.Resolve(ctx, name)
	if err != nil || !project.Identity.Valid() || project.Identity.RouteName != name {
		return errors.New("provider project lifetime is unavailable")
	}
	if err := handler.Authorize(ctx, project, request.UserInfo, inventoryAccess("delete", metal.GroupVersion, "machinecapacities", registered.Name)); err != nil {
		return err
	}
	// Deleting the capacity ends its reservation or adoption, and the slot can
	// then be registered again for anyone. No caller is exempt: an identity
	// that cleans up a whole project needs the permission as it needs delete.
	if registered.Spec.ReservedFor != nil || registered.Spec.Adoption != nil {
		if err := handler.mayReserve(ctx, project, request.UserInfo, registered.Name); err != nil {
			return err
		}
	}
	// Planned capacity has no Device to read.
	if registered.Spec.HasDevice() {
		if err := handler.Authorize(ctx, project, request.UserInfo, inventoryAccess("get", inventory.GroupVersion, "devices", registered.Spec.DeviceName())); err != nil {
			return err
		}
		device := &inventory.Device{}
		switch err := project.Client.Get(ctx, client.ObjectKey{Namespace: request.Namespace, Name: registered.Spec.DeviceName()}, device); {
		case apierrors.IsNotFound(err):
		case err != nil:
			return errors.New("the capacity's Device is unavailable")
		case string(device.UID) == registered.Annotations[DeviceUIDAnnotation] && inventory.LifecycleOf(device) != inventory.DeviceRetired:
			return errors.New("registered capacity is removed only after its Device is deleted or Retired")
		}
	}
	var allocations metal.MachineAllocationList
	if err := project.Client.List(ctx, &allocations, client.InNamespace(request.Namespace)); err != nil {
		return errors.New("the allocations that may name the capacity are unavailable")
	}
	for _, allocation := range allocations.Items {
		reference := allocation.Spec.MachineCapacityRef
		if reference.Name == registered.Name && (reference.Namespace == "" || reference.Namespace == registered.Namespace) && allocation.Status.Phase != metal.AllocationReleased {
			return fmt.Errorf("allocation %s still names the capacity", allocation.Name)
		}
	}
	return nil
}

// duplicates refuses a Device that shares an identity alias with any other
// Device in the provider scope, Retired ones included.
func (handler *Handler) duplicates(ctx context.Context, selectedProject string, selected *inventory.Device) error {
	selectedAliases := inventory.Aliases(selected)
	for _, name := range handler.Projects {
		project, err := handler.Resolve(ctx, name)
		if err != nil {
			return errors.New("provider identity scope is unavailable")
		}
		var devices inventory.DeviceList
		if err := project.Client.List(ctx, &devices); err != nil {
			return errors.New("provider identity inventory is unavailable")
		}
		for index := range devices.Items {
			device := &devices.Items[index]
			if name == selectedProject && device.UID == selected.UID {
				continue
			}
			if overlaps(inventory.Aliases(device), selectedAliases) {
				return fmt.Errorf("another Device (%s) "+SharedIdentity+"; resolve the duplicate before enabling", describe(name, selectedProject, device.Namespace, device.Name))
			}
		}
	}
	return nil
}

// evaluate admits the create of capacity for a slot. Both kinds share one
// shape: the derived name in the default namespace, Disabled, Retain, an
// unconfigured cleaning policy, no status, owners or finalizers, and a client
// operation ID. Installed capacity names its Device and pins the Device's UID
// and resourceVersion; planned capacity names no Device, pins none, and names
// an existing MachineProfile it is expected to satisfy.
func (handler *Handler) evaluate(ctx context.Context, name string, request admission.Request) error {
	if request.Namespace != InventoryNamespace {
		return errors.New("registration requires the default inventory namespace")
	}
	var capacity metal.MachineCapacity
	if err := json.Unmarshal(request.Object.Raw, &capacity); err != nil {
		return err
	}
	if capacity.Name == "" || capacity.Name != request.Name || capacity.Namespace != InventoryNamespace || capacity.GenerateName != "" || !capacity.DeletionTimestamp.IsZero() {
		return errors.New("an explicit capacity name in the default namespace is required")
	}
	if err := slotNamed(&capacity); err != nil {
		return err
	}
	if capacity.Spec.Adoption != nil {
		return errors.New("an adoption is set by an update of registered capacity, once its cleaning policy and reservation are set")
	}
	if capacity.Spec.AllocationPolicy != "Disabled" || capacity.Spec.ReclaimPolicy != "Retain" || capacity.Spec.CleaningPolicyRef.Name != "" || !reflect.DeepEqual(capacity.Status, metal.MachineCapacityStatus{}) || len(capacity.OwnerReferences) != 0 || len(capacity.Finalizers) != 0 {
		return errors.New("only Disabled/Retain registration with an explicitly unconfigured cleaning policy and no status or ownership is supported")
	}
	annotations := capacity.Annotations
	if capacity.Spec.HasDevice() {
		if len(annotations) != 3 || annotations[DeviceUIDAnnotation] == "" || annotations[DeviceVersionAnnotation] == "" || annotations[OperationAnnotation] == "" {
			return errors.New("exact Device UID/resourceVersion and a client operation ID are required")
		}
	} else if len(annotations) != 1 || annotations[OperationAnnotation] == "" {
		// The Device pins name an incarnation; planned capacity has none to pin.
		return errors.New("planned capacity carries only a client operation ID; it pins no Device")
	}
	if len(annotations[OperationAnnotation]) > 128 {
		return errors.New("registration operation is too long")
	}
	if !capacity.Spec.HasDevice() {
		switch {
		case capacity.Spec.ExpectedMachineProfileRef == nil || capacity.Spec.ExpectedMachineProfileRef.Name == "":
			return errors.New("planned capacity requires expectedMachineProfileRef")
		case capacity.Spec.HTTPSInstall != nil:
			return errors.New("planned capacity has no HTTPS install target; set it after a Device is attached")
		}
	}
	project, err := handler.Resolve(ctx, name)
	if err != nil {
		return errors.New("provider project lifetime is unavailable")
	}
	if !project.Identity.Valid() || project.Identity.RouteName != name {
		return errors.New("provider project lifetime is unavailable")
	}
	// Authorize before reading the Device so an unauthorized caller cannot
	// learn whether it exists.
	if err := handler.Authorize(ctx, project, request.UserInfo, inventoryAccess("create", metal.GroupVersion, "machinecapacities", "")); err != nil {
		return err
	}
	if reservationChanged(metal.MachineCapacitySpec{}, capacity.Spec) {
		if err := handler.mayReserve(ctx, project, request.UserInfo, ""); err != nil {
			return err
		}
	}
	if !capacity.Spec.HasDevice() {
		if _, err := handler.claim(ctx, project, request.UserInfo, capacity.Spec.DeviceClaimRef.Name); err != nil {
			return err
		}
		return handler.profileExists(ctx, project, request.UserInfo, capacity.Spec.ExpectedMachineProfileRef.Name)
	}
	device, err := handler.registeredDevice(ctx, project, request.UserInfo, &capacity)
	if err != nil {
		return err
	}
	return handler.scan(ctx, name, device)
}

// registeredDevice reads and checks the Device the capacity names, as an
// installed registration and an attach both require: the caller may read it,
// it is the incarnation and version the annotations pin, it belongs to the
// capacity's DeviceClaim, and it is Active with complete, non-placeholder
// identity.
func (handler *Handler) registeredDevice(ctx context.Context, project Project, actor authenticationv1.UserInfo, capacity *metal.MachineCapacity) (*inventory.Device, error) {
	if err := handler.Authorize(ctx, project, actor, inventoryAccess("get", inventory.GroupVersion, "devices", capacity.Spec.DeviceName())); err != nil {
		return nil, err
	}
	device := &inventory.Device{}
	if err := project.Client.Get(ctx, client.ObjectKey{Namespace: InventoryNamespace, Name: capacity.Spec.DeviceName()}, device); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, errors.New("selected Device does not exist in the provider project")
		}
		return nil, errors.New("selected Device is unavailable")
	}
	if device.UID != types.UID(capacity.Annotations[DeviceUIDAnnotation]) || device.ResourceVersion != capacity.Annotations[DeviceVersionAnnotation] || !device.DeletionTimestamp.IsZero() {
		return nil, errors.New("selected Device incarnation or version changed; do not silently refresh the selection")
	}
	if device.Spec.ClaimRef.Name != capacity.Spec.DeviceClaimRef.Name {
		return nil, errors.New("selected Device does not belong to the capacity's DeviceClaim; a Device is attached only to the capacity of its own slot")
	}
	if lifecycle := inventory.LifecycleOf(device); lifecycle != inventory.DeviceActive {
		return nil, fmt.Errorf("selected Device is %s; only an Active Device can be registered as capacity", lifecycle)
	}
	if !eligible(device) {
		return nil, errors.New("registration requires non-placeholder serial, canonical system UUID, and complete provider aliases; incomplete identity is ambiguous")
	}
	return device, nil
}

// claim reads the DeviceClaim of a slot after checking that the caller may.
// A claim that is missing, unreadable or being deleted refuses the write.
func (handler *Handler) claim(ctx context.Context, project Project, actor authenticationv1.UserInfo, name string) (*inventory.DeviceClaim, error) {
	if err := handler.Authorize(ctx, project, actor, inventoryAccess("get", inventory.GroupVersion, "deviceclaims", name)); err != nil {
		return nil, err
	}
	claim := &inventory.DeviceClaim{}
	if err := project.Client.Get(ctx, client.ObjectKey{Namespace: InventoryNamespace, Name: name}, claim); err != nil {
		if apierrors.IsNotFound(err) {
			return nil, fmt.Errorf("DeviceClaim %s does not exist in the provider project", name)
		}
		return nil, errors.New("the capacity's DeviceClaim is unavailable")
	}
	if !claim.DeletionTimestamp.IsZero() {
		return nil, fmt.Errorf("DeviceClaim %s is being deleted", name)
	}
	return claim, nil
}

// profileExists checks that the caller may read the named MachineProfile and
// that it exists. MachineProfile is cluster-scoped in the project.
func (handler *Handler) profileExists(ctx context.Context, project Project, actor authenticationv1.UserInfo, name string) error {
	attributes := authorizationv1.ResourceAttributes{Verb: "get", Group: metal.GroupVersion.Group, Version: metal.GroupVersion.Version, Resource: "machineprofiles", Name: name}
	if err := handler.Authorize(ctx, project, actor, attributes); err != nil {
		return err
	}
	if err := project.Client.Get(ctx, client.ObjectKey{Name: name}, &metal.MachineProfile{}); err != nil {
		if apierrors.IsNotFound(err) {
			return fmt.Errorf("expected MachineProfile %s does not exist", name)
		}
		return errors.New("the expected MachineProfile is unavailable")
	}
	return nil
}

// evaluateAttach admits the one update that sets the Device of planned
// capacity. It changes nothing else: the Device reference is set and the
// Device's UID and resourceVersion are pinned in the registration
// annotations, as an installed registration pins them; every other field,
// the reservation, pool label and Location included, is unchanged. It runs
// the checks of an installed registration and also requires that the Device
// names the DeviceType the DeviceClaim expects and is the only identified,
// non-Retired Device recorded at the claim. Two attaches of one capacity
// race on its resourceVersion, so only one persists.
func (handler *Handler) evaluateAttach(ctx context.Context, name string, request admission.Request, previous, next metal.MachineCapacity) error {
	if request.Namespace != InventoryNamespace {
		return errors.New("registration requires the default inventory namespace")
	}
	if previous.Annotations[DeviceUIDAnnotation] != "" || previous.Annotations[DeviceVersionAnnotation] != "" {
		return errors.New("planned capacity already pins a Device; it cannot be attached")
	}
	if next.Annotations[DeviceUIDAnnotation] == "" || next.Annotations[DeviceVersionAnnotation] == "" {
		return errors.New("attaching a Device requires its exact UID and resourceVersion")
	}
	want := *previous.DeepCopyObject().(*metal.MachineCapacity)
	want.Spec.DeviceRef = next.Spec.DeviceRef
	want.Annotations = map[string]string{DeviceUIDAnnotation: next.Annotations[DeviceUIDAnnotation], DeviceVersionAnnotation: next.Annotations[DeviceVersionAnnotation]}
	for key, value := range previous.Annotations {
		want.Annotations[key] = value
	}
	if !reflect.DeepEqual(withoutVolatile(want), withoutVolatile(next)) || previous.Labels[PoolLabel] != next.Labels[PoolLabel] {
		return errors.New("attaching a Device sets only the Device reference and its UID and resourceVersion; change nothing else in the same write")
	}
	project, err := handler.Resolve(ctx, name)
	if err != nil || !project.Identity.Valid() || project.Identity.RouteName != name {
		return errors.New("provider project lifetime is unavailable")
	}
	if err := handler.Authorize(ctx, project, request.UserInfo, inventoryAccess("update", metal.GroupVersion, "machinecapacities", next.Name)); err != nil {
		return err
	}
	device, err := handler.registeredDevice(ctx, project, request.UserInfo, &next)
	if err != nil {
		return err
	}
	claim, err := handler.claim(ctx, project, request.UserInfo, next.Spec.DeviceClaimRef.Name)
	if err != nil {
		return err
	}
	if !capacity.MatchesClaim(claim, device) {
		return fmt.Errorf("selected Device is not the hardware model its DeviceClaim expects: %s; correct the claim to accept a substitute", capacity.ModelMismatch(claim, device))
	}
	if err := onlyCandidate(ctx, project, claim, device); err != nil {
		return err
	}
	return handler.scan(ctx, name, device)
}

// onlyCandidate refuses an attach unless the selected Device is the only
// candidate at the claim, as the capacity projector counts candidates for
// the Delivered condition: identified, not Retired and not being deleted.
// Any other candidate makes the slot ambiguous until a person resolves it.
// Like scan, it reads with the service's credentials.
func onlyCandidate(ctx context.Context, project Project, claim *inventory.DeviceClaim, selected *inventory.Device) error {
	var devices inventory.DeviceList
	if err := project.Client.List(ctx, &devices, client.InNamespace(InventoryNamespace)); err != nil {
		return errors.New("the Devices recorded at the DeviceClaim are unavailable")
	}
	for _, device := range capacity.SlotCandidates(claim.Name, devices.Items) {
		if device.UID != selected.UID {
			return fmt.Errorf("another identified Device (%s) is recorded at DeviceClaim %s; resolve the slot before attaching", device.Name, claim.Name)
		}
	}
	return nil
}

// scan compares the selected Device with every live Device and capacity in the
// provider scope. It is a point-in-time read: see the stage-1 contract for the
// race with a concurrently created duplicate Device. Planned capacity is
// skipped; capacity that names a Device that is missing or unidentified still
// refuses, because non-conflict cannot be established.
func (handler *Handler) scan(ctx context.Context, selectedProject string, selected *inventory.Device) error {
	selectedAliases := inventory.Aliases(selected)
	for _, name := range handler.Projects {
		project, err := handler.Resolve(ctx, name)
		if err != nil {
			return errors.New("provider identity scope is unavailable")
		}
		var devices inventory.DeviceList
		var capacities metal.MachineCapacityList
		if err := project.Client.List(ctx, &devices); err != nil {
			return errors.New("provider identity inventory is unavailable")
		}
		if err := project.Client.List(ctx, &capacities); err != nil {
			return errors.New("provider capacity inventory is unavailable")
		}
		for index := range devices.Items {
			device := &devices.Items[index]
			if name == selectedProject && device.UID == selected.UID {
				continue
			}
			if overlaps(inventory.Aliases(device), selectedAliases) {
				return fmt.Errorf("another Device (%s) shares recorded hardware identity; resolve the duplicate before registration", describe(name, selectedProject, device.Namespace, device.Name))
			}
		}
		for _, capacity := range capacities.Items {
			if name == selectedProject && capacity.Namespace == selected.Namespace && (capacity.Spec.DeviceName() == selected.Name || capacity.Annotations[DeviceUIDAnnotation] == string(selected.UID)) {
				return fmt.Errorf("Device already backs capacity %s; one Device can back only one capacity", capacity.Name)
			}
			if !capacity.Spec.HasDevice() {
				// Planned capacity names no Device, so it has no identity to
				// conflict with. It is expected, not an inconsistency.
				continue
			}
			var matched *inventory.Device
			for index := range devices.Items {
				device := &devices.Items[index]
				if device.Name == capacity.Spec.DeviceName() && device.Namespace == capacity.Namespace {
					matched = device
					break
				}
			}
			if matched == nil || inventory.CapacityBackingError(matched) != nil {
				return fmt.Errorf("capacity %s has unresolved physical identity; registration cannot establish non-conflict", describe(name, selectedProject, capacity.Namespace, capacity.Name))
			}
			if overlaps(inventory.Aliases(matched), selectedAliases) {
				return fmt.Errorf("capacity %s is backed by a Device sharing recorded hardware identity", describe(name, selectedProject, capacity.Namespace, capacity.Name))
			}
		}
	}
	return nil
}

// describe names a conflicting record for the caller. Records in other
// provider projects are not named, because the caller may not be able to read
// them.
func describe(project, selectedProject, namespace, name string) string {
	if project != selectedProject {
		return "in another provider project"
	}
	return namespace + "/" + name
}

func overlaps(left, right []string) bool {
	for _, first := range left {
		if slices.Contains(right, first) {
			return true
		}
	}
	return false
}
