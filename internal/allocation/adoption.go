package allocation

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sort"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/capacity"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/tenancy"
)

var (
	// ErrAdoptionBlocked means adopted capacity cannot bind the Machine
	// now. The search skips it and says why.
	ErrAdoptionBlocked = errors.New("allocation: adopted capacity cannot be bound now")
	// ErrAdopted means the allocation adopted a server whose network
	// Fleet does not attach. An external tool manages the customer switch
	// ports of adopted servers, and an attachment would make Fleet a second
	// writer of them. Fleet attaches once that tool hands the ports over.
	// See AttachesAdopted.
	ErrAdopted = fmt.Errorf("%w: Fleet does not attach the network of an adopted server", ErrUnsupported)
	// ErrAdoptedNoTarget means staff declared no install target for an
	// adopted server. A reinstall on it writes only to a disk staff declared
	// for that server and checked against discovery, and never to the
	// disks the allocator names for servers Fleet provisioned.
	ErrAdoptedNoTarget = fmt.Errorf("%w: no install target is declared for this adopted server; staff must declare its HTTPS install target disk before it can be reinstalled", ErrUnsupported)
	// ErrWorkloadNotAcknowledged means an Installation on an adopted server
	// that no installation has succeeded on does not say that it may erase
	// the workload the server ran.
	ErrWorkloadNotAcknowledged = errors.New("allocation: the Installation does not say that it may erase the server's workload")
	// ErrCreatedBeforeAdoption means an Installation was asked for before
	// the Machine's server was bound, or Fleet cannot tell it was not. The
	// customer did not know which server the Machine would hold, and it runs
	// a workload, so Fleet installs only an Installation created after the
	// bind. It is terminal for that Installation.
	ErrCreatedBeforeAdoption = errors.New("allocation: the Installation was created before the Machine's server was bound")
)

// AttachesAdopted reports whether Fleet attaches the interfaces of an
// adopted server. It is the one switch for that refusal: lifting it needs
// the network owner of the adopted servers' switch ports to hand them to
// Fleet first.
const AttachesAdopted = false

var (
	// errAdoptedGeneration means the caller did not say which Machine
	// generation it read, so the allocation could not record the point the
	// bind was made at.
	errAdoptedGeneration = errors.New("allocation: binding adopted capacity needs the Machine generation the caller read")
	// errAdoptedInstallations means the caller did not read the Machine's
	// Installations, so the allocation could not record which ones were asked
	// for before the bind.
	errAdoptedInstallations = errors.New("allocation: binding adopted capacity needs the Installations the caller read for the Machine")
)

// adoptionBlock is why adopted capacity cannot bind the Machine now. It is
// transient when the cause clears without staff acting. A customer reads a
// transient reason, so what names another allocation is the detail.
type adoptionBlock struct {
	capacity, reason, detail string
	transient                bool
}

func (b *adoptionBlock) Error() string {
	message := fmt.Sprintf("%s: capacity %s: %s", ErrAdoptionBlocked, b.capacity, b.reason)
	if b.detail != "" {
		message += " (" + b.detail + ")"
	}
	return message
}

func (b *adoptionBlock) Is(target error) bool { return target == ErrAdoptionBlocked }

// AdoptionWaits returns the reasons, without the names of capacity or other
// allocations, that adopted capacity is only temporarily unable to bind, from
// an error of Allocate.
func AdoptionWaits(err error) []string {
	var reasons []string
	var walk func(error)
	walk = func(err error) {
		switch wrapped := err.(type) {
		case nil:
		case *adoptionBlock:
			if wrapped.transient {
				reasons = append(reasons, wrapped.reason)
			}
		case interface{ Unwrap() []error }:
			for _, inner := range wrapped.Unwrap() {
				walk(inner)
			}
		case interface{ Unwrap() error }:
			walk(wrapped.Unwrap())
		}
	}
	walk(err)
	return reasons
}

// adoptedCandidate returns the first adopted capacity, by name, that a
// reserved-only Machine may bind: in its offering's pool and Location and
// reserved for its consumer. Only a reserved-only Machine of that consumer
// ever binds adopted capacity. Adopted capacity that cannot bind now is
// skipped, and skipped says why.
func (a *Allocator) adoptedCandidate(ctx context.Context, request Request, tried map[string]bool) (*fleetv1.MachineCapacity, *inventory.Device, fleetv1.Hardware, error, error) {
	none := fleetv1.Hardware{}
	if !request.Offering.Spec.Capacity.ReservedOnly {
		return nil, nil, none, nil, nil
	}
	selector, err := metav1.LabelSelectorAsSelector(&request.Offering.Spec.Capacity.MachineCapacities.Selector)
	if err != nil {
		return nil, nil, none, nil, fmt.Errorf("invalid MachineOffering selector: %w", err)
	}
	var capacities fleetv1.MachineCapacityList
	if err := a.Provider.List(ctx, &capacities, client.InNamespace(a.Namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return nil, nil, none, nil, err
	}
	sort.Slice(capacities.Items, func(i, j int) bool { return capacities.Items[i].Name < capacities.Items[j].Name })
	var skipped error
	for index := range capacities.Items {
		machine := &capacities.Items[index]
		if tried[machine.Name] || machine.Spec.Adoption == nil || !reservedFor(machine, request.Machine.Consumer, true) || !inLocation(machine, request.Location) || !selector.Matches(labels.Set(machine.Labels)) {
			continue
		}
		if request.MachineGeneration < 1 {
			return nil, nil, none, nil, errAdoptedGeneration
		}
		if request.Installations == nil {
			return nil, nil, none, nil, errAdoptedInstallations
		}
		device, hardware, err := a.adoptable(ctx, request, machine)
		if errors.Is(err, ErrAdoptionBlocked) {
			skipped = errors.Join(skipped, err)
			continue
		}
		if err != nil {
			return nil, nil, none, nil, err
		}
		return machine, device, hardware, skipped, nil
	}
	return nil, nil, none, skipped, nil
}

// adoptable checks that adopted capacity may bind the Machine now and
// returns its Device and the hardware staff declared. It skips what
// adoption exists to skip, the offer and with it commissioning, Enabled and
// Available, and keeps every check on the server's identity and custody
// that a normal candidate passes: a live slot with an Active, identified
// Device of the registered incarnation, custody free, no allocation still
// naming the Device, no duplicate identity, and the declared hardware
// matching the profile. A Device whose adoption was released before is
// never adopted again: it rejoins the pool only through commissioning.
func (a *Allocator) adoptable(ctx context.Context, request Request, machine *fleetv1.MachineCapacity) (*inventory.Device, fleetv1.Hardware, error) {
	blocked := func(format string, args ...any) error {
		return &adoptionBlock{capacity: machine.Name, reason: fmt.Sprintf(format, args...)}
	}
	// A wait ends without staff acting: the Device is delivered, becomes
	// Active, or its custody frees.
	waiting := func(format string, args ...any) error {
		return &adoptionBlock{capacity: machine.Name, reason: fmt.Sprintf(format, args...), transient: true}
	}
	none := fleetv1.Hardware{}
	switch {
	case !machine.Spec.HasSlot() || !machine.Spec.HasDevice():
		return nil, none, waiting("no Device is attached")
	case !machine.DeletionTimestamp.IsZero():
		return nil, none, blocked("it is being deleted")
	case !reservedFor(machine, request.Machine.Consumer, true):
		return nil, none, blocked("it is not reserved for the Machine's consumer")
	case machine.Spec.AllocationPolicy != "Disabled":
		return nil, none, blocked("adopted capacity must be Disabled")
	case machine.Spec.ReclaimsOnReservationRelease():
		return nil, none, blocked("adopted capacity keeps the Retain reservation release policy")
	case !inLocation(machine, request.Location):
		return nil, none, blocked("it is not in the Machine's Location")
	}
	selector, err := metav1.LabelSelectorAsSelector(&request.Offering.Spec.Capacity.MachineCapacities.Selector)
	if err != nil {
		return nil, none, fmt.Errorf("invalid MachineOffering selector: %w", err)
	}
	if !selector.Matches(labels.Set(machine.Labels)) {
		return nil, none, blocked("it is outside the Machine's offering")
	}
	device := &inventory.Device{}
	if err := a.Provider.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: machine.Spec.DeviceName()}, device); apierrors.IsNotFound(err) {
		return nil, none, waiting("its Device does not exist")
	} else if err != nil {
		return nil, none, err
	}
	switch {
	case inventory.CapacityBackingError(device) != nil:
		return nil, none, waiting("its Device has no hardware ID")
	case !registeredFor(machine, device):
		return nil, none, waiting("its Device is another incarnation than the one registered")
	case inventory.LifecycleOf(device) != inventory.DeviceActive || !device.DeletionTimestamp.IsZero():
		return nil, none, waiting("its Device is not Active")
	}
	state := &ops.DeviceCustody{}
	if err := a.Provider.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: device.Name}, state); apierrors.IsNotFound(err) {
		return nil, none, waiting("its Device has no custody yet")
	} else if err != nil {
		return nil, none, err
	}
	if !Free(state, device) {
		return nil, none, waiting("custody is not free")
	}
	if occupant, err := custody.Occupant(ctx, a.Provider, device); err != nil {
		return nil, none, err
	} else if occupant != "" {
		return nil, none, &adoptionBlock{capacity: machine.Name, reason: "its last use has not been closed yet", detail: "allocation " + occupant + " still names its Device", transient: true}
	}
	// An adopted server's release always wipes it. Staff end this by
	// turning release wipes on at the site, or by changing what it erases or
	// the server's drives, yet it is a wait the customer reads, as the bind
	// refusal must say why.
	var refused *custody.NotErasable
	switch err := a.releaseErasable(ctx, machine, device); {
	case errors.Is(err, ErrNoReleaseWipe):
		return nil, none, waiting("its site cannot yet wipe a server when it is released")
	case errors.As(err, &refused):
		return nil, none, waiting("its site cannot yet erase its drives when it is released: %s", refused.Why)
	case err != nil && !errors.Is(err, ErrCleaningUncovered):
		return nil, none, err
	}
	if earlier, err := a.adoptedBefore(ctx, device, Name(request.Machine)); err != nil {
		return nil, none, err
	} else if earlier != "" {
		return nil, none, blocked("allocation %s adopted this Device before; it rejoins only through commissioning", earlier)
	}
	if duplicate, err := capacity.Duplicate(ctx, a.Provider, device); err != nil {
		return nil, none, err
	} else if duplicate {
		return nil, none, blocked("another Device shares an identity alias")
	}
	hardware := machine.Spec.Adoption.Hardware
	if !matches(request.Profile.Spec, hardware) {
		return nil, none, blocked("the declared hardware does not match the Machine's profile")
	}
	return device, hardware, nil
}

// adoptedBefore returns another allocation, in any phase, that adopted this
// Device incarnation, or "".
func (a *Allocator) adoptedBefore(ctx context.Context, device *inventory.Device, except string) (string, error) {
	var allocations fleetv1.MachineAllocationList
	if err := a.Provider.List(ctx, &allocations, client.InNamespace(a.Namespace)); err != nil {
		return "", err
	}
	for _, allocation := range allocations.Items {
		if allocation.Name != except && allocation.Spec.Adopted() && allocation.Spec.DeviceRef.Name == device.Name && allocation.Labels[fleetv1.LabelDeviceUID] == string(device.UID) {
			return allocation.Name, nil
		}
	}
	return "", nil
}

// adoptionUsable reports whether an adopted allocation that does not hold
// its Device yet may still claim it: the capacity still adopts exactly the
// pinned Machine and hardware for the allocation's consumer, stays Disabled
// and names the same Device.
func adoptionUsable(machine *fleetv1.MachineCapacity, allocation *fleetv1.MachineAllocation) bool {
	return machine.Spec.Adoption != nil && reflect.DeepEqual(*machine.Spec.Adoption, *allocation.Spec.Adoption) &&
		machine.Spec.AllocationPolicy == "Disabled" && !machine.Spec.ReclaimsOnReservationRelease() &&
		reservedFor(machine, allocation.Spec.ConsumerRef, true) && tenancy.Supported(allocation.Spec.ConsumerRef) == nil
}

// adoptedBoot is the boot interface an adopted allocation's release wipes
// through, and its consumer's installations boot from. A server Fleet
// cannot wipe is not adopted: its release could never free it.
func (a *Allocator) adoptedBoot(machine *fleetv1.MachineCapacity) (string, error) {
	switch {
	case a.PhysicalHTTPS && machine.Spec.HTTPSInstall == nil:
		return "", fmt.Errorf("%w: capacity %s names no boot interface (spec.httpsInstall) for its release wipe", ErrAdoptionBlocked, machine.Name)
	case a.PhysicalHTTPS:
		return machine.Spec.HTTPSInstall.BootInterface, nil
	case a.AllocationOnly != nil && a.AllocationOnly(machine.Spec.DeviceName()):
		return "", fmt.Errorf("%w: capacity %s: this site has no boot inputs for its Device, so its release could not wipe it", ErrAdoptionBlocked, machine.Name)
	case a.BootInterface == "":
		return "", fmt.Errorf("%w: capacity %s: no boot interface is configured for its release wipe", ErrAdoptionBlocked, machine.Name)
	}
	return a.BootInterface, nil
}
