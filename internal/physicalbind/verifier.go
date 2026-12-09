package physicalbind

import (
	"context"
	"errors"
	"fmt"

	"go.datum.net/fleet/internal/allocation"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	providerapi "go.datum.net/fleet/internal/api/provider/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	capacityregistration "go.datum.net/fleet/internal/capacity"
	"go.datum.net/fleet/internal/controller"
	"go.datum.net/fleet/internal/manager"
	"go.datum.net/fleet/internal/milo"
	"go.datum.net/fleet/internal/offering"
	"go.datum.net/fleet/internal/registration"
	"go.datum.net/fleet/internal/staging"
	"go.datum.net/fleet/internal/tenancy"
	authentication "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type ObjectPin struct {
	client.ObjectKey
	UID             types.UID
	ResourceVersion string
}

func (pin ObjectPin) read(ctx context.Context, api client.Reader, target client.Object) error {
	if pin.Name == "" || pin.UID == "" || pin.ResourceVersion == "" {
		return errors.New("incomplete binding object identity")
	}
	if err := api.Get(ctx, pin.ObjectKey, target); err != nil {
		return err
	}
	if client.ObjectKeyFromObject(target) != pin.ObjectKey || target.GetUID() != pin.UID || target.GetResourceVersion() != pin.ResourceVersion || target.GetDeletionTimestamp() != nil {
		return fmt.Errorf("binding input %T %s changed or is deleting", target, pin.ObjectKey)
	}
	return nil
}

// Inputs must come from protected provider-side retention, never
// from a Machine annotation or a fresh lookup by name during recovery.
type Inputs struct {
	Consumer, Provider                                                 controller.ProjectIdentity
	Machine, Class, Profile, Offering, SourceProfile, Capacity, Device ObjectPin
	EntitlementUID, ClaimUID                                           types.UID
	Custody                                                            ObjectPin
	CustodyFence                                                       int64
}

type Verifier struct {
	Provider        controller.ProjectIdentity
	DeviceNamespace string
	Resolve         func(context.Context, string) (registration.Project, error)
}

func (verifier Verifier) project(ctx context.Context, want controller.ProjectIdentity) (registration.Project, error) {
	if !want.Valid() || verifier.Resolve == nil {
		return registration.Project{}, errors.New("missing project identity or resolver")
	}
	project, err := verifier.Resolve(ctx, want.RouteName)
	if err != nil {
		return registration.Project{}, err
	}
	if project.Identity != want || project.Client == nil {
		return registration.Project{}, errors.New("binding project lifetime changed")
	}
	return project, nil
}

// Check re-evaluates an exact candidate; success is not a commit or a
// transferable admission decision. The caller supplies a fresh authenticated
// identity, not groups reconstructed from spec.creator.
func (verifier Verifier) Check(ctx context.Context, pin Inputs, actor authentication.UserInfo) error {
	if verifier.Provider != pin.Provider || verifier.DeviceNamespace == "" || pin.Capacity.Namespace != verifier.DeviceNamespace || pin.Device.Namespace != verifier.DeviceNamespace || pin.Provider.AuthorityID != pin.Consumer.AuthorityID || pin.Provider.UID == pin.Consumer.UID || pin.Provider.RouteName == pin.Consumer.RouteName {
		return errors.New("binding outside configured project or inventory scope")
	}
	consumer, err := verifier.project(ctx, pin.Consumer)
	if err != nil {
		return err
	}
	provider, err := verifier.project(ctx, pin.Provider)
	if err != nil {
		return err
	}
	var machine metal.Machine
	if err := pin.Machine.read(ctx, consumer.Client, &machine); err != nil {
		return err
	}
	if err := registration.ReviewMachineBind(ctx, consumer, actor, &machine, pin.EntitlementUID); err != nil {
		return err
	}
	var class metal.MachineClass
	var local, source metal.MachineProfile
	var offered providerapi.MachineOffering
	var capacity metal.MachineCapacity
	var device inventory.Device
	var custody ops.DeviceCustody
	if pin.Class.Name != machine.Spec.MachineClassRef.Name || pin.Profile.Name != machine.Spec.MachineProfileRef.Name || pin.Class.Namespace != "" || pin.Profile.Namespace != "" || pin.Offering.Namespace != "" || pin.SourceProfile.Namespace != "" {
		return errors.New("binding catalog refs do not match the Machine")
	}
	for _, item := range []struct {
		pin    ObjectPin
		reader client.Reader
		target client.Object
	}{{pin.Class, consumer.Client, &class}, {pin.Profile, consumer.Client, &local}, {pin.Offering, provider.Client, &offered}, {pin.SourceProfile, provider.Client, &source}, {pin.Capacity, provider.Client, &capacity}, {pin.Device, provider.Client, &device}} {
		if err := item.pin.read(ctx, item.reader, item.target); err != nil {
			return err
		}
	}
	if pin.Custody.ObjectKey != pin.Device.ObjectKey || pin.CustodyFence < 0 {
		return errors.New("custody target must match the selected Device")
	}
	if err := pin.Custody.read(ctx, provider.Client, &custody); err != nil {
		return err
	}
	if custody.Spec.DeviceRef.Name != device.Name || custody.Spec.Fence != pin.CustodyFence || !allocation.Free(&custody, &device) {
		return errors.New("selected custody is not free at the retained fence")
	}
	if !staging.CurrentPublishedPair(pin.Provider, &class, &offered, &local, &source) {
		return errors.New("physical catalog source or supported pair changed")
	}
	if registered, ok := capacity.Annotations[capacityregistration.RegisteredDeviceUID]; ok && registered != string(device.UID) {
		return errors.New("capacity was registered for a different Device UID")
	}
	if !physicalReservation(&offered, &capacity, &machine, device.Name, pin.Consumer) {
		return errors.New("candidate no longer matches the physical reservation")
	}
	identity := allocation.MachineOf(manager.ProjectConsumer(pin.Consumer, consumer.Client), &machine)
	quota := milo.PinnedQuota{Machine: identity, ClaimUID: pin.ClaimUID, Quota: milo.Quota{Consumers: tenancy.ResolverFunc(func(ctx context.Context, ref metal.TypedReference) (tenancy.Consumer, error) {
		if ref != identity.Consumer {
			return tenancy.Consumer{}, errors.New("unexpected quota consumer")
		}
		current, err := verifier.project(ctx, pin.Consumer)
		if err != nil {
			return tenancy.Consumer{}, err
		}
		return manager.ProjectConsumer(current.Identity, current.Client), nil
	})}}
	if _, err := quota.Acquire(ctx, identity); err != nil {
		return err
	}
	if _, err := verifier.project(ctx, pin.Provider); err != nil {
		return err
	}
	_, err = verifier.project(ctx, pin.Consumer)
	return err
}

func physicalReservation(offered *providerapi.MachineOffering, capacity *metal.MachineCapacity, machine *metal.Machine, device string, project controller.ProjectIdentity) bool {
	pool := offered.Spec.Capacity.MachineCapacities
	selector, err := metav1.LabelSelectorAsSelector(&pool.Selector)
	return err == nil && project.Valid() && capacity.Spec.PhysicalBindProjectUID == string(project.UID) && offered.Spec.Capacity.ReservedOnly && pool.Namespace == capacity.Namespace && selector.Matches(labels.Set(capacity.Labels)) && offering.ReservedProject(capacity) == project.RouteName && capacity.Spec.AllocationPolicy == "Enabled" && capacity.Spec.LocationRef != nil && *capacity.Spec.LocationRef == machine.Spec.LocationRef && capacity.Spec.DeviceRef.Name == device
}
