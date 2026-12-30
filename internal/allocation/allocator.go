// Package allocation allocates a Device to a Machine, installs it, and
// releases it, on Device custody. Every mode uses it: synthetic staging, the
// standalone smoke test and the multi-plane acceptance.
//
// An allocation is a MachineAllocation in the provider project, named from
// its Machine. The allocator writes in the order the custody design fixes:
// quota claim, then MachineAllocation, then custody. The conditional custody
// update decides which Machine wins a Device; the capacity conditions only
// pick candidates.
package allocation

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	providerv1 "go.datum.net/fleet/internal/api/provider/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/bootaddress"
	"go.datum.net/fleet/internal/capacity"
	"go.datum.net/fleet/internal/catalog"
	"go.datum.net/fleet/internal/cleaning"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/sealed"
	"go.datum.net/fleet/internal/sshkeys"
	"go.datum.net/fleet/internal/tenancy"
)

var (
	// ErrInsufficientCapacity means no eligible Device could be claimed.
	ErrInsufficientCapacity = errors.New("no eligible capacity is free")
	// ErrConflict means the allocation name belongs to another Machine.
	ErrConflict = errors.New("the allocation belongs to another Machine")
	// ErrReleased means the Machine's allocation is releasing or released.
	ErrReleased = errors.New("the allocation is releasing or released")
	// ErrCustodyLost means an active allocation no longer holds its Device.
	// Fleet does not repair it.
	ErrCustodyLost = errors.New("the allocation no longer holds its Device")
	// ErrPredecessor means an Installation does not follow the current one.
	ErrPredecessor = errors.New("the installation does not name the current installation as its predecessor")
	// ErrInstalling means another installation for the same allocation has
	// not ended, so no new one is created yet.
	ErrInstalling = errors.New("another installation for the allocation has not finished")
	// ErrUnsupported means a request Fleet cannot act on, such as an
	// Installation whose image or bootstrap data the caller did not resolve.
	ErrUnsupported = errors.New("unsupported request")
	// ErrNotAccepted means the Machine has no allocation to resume and the
	// request carries no accepted class, offering and profile to select a
	// Device with.
	ErrNotAccepted = errors.New("allocation: a new allocation needs an accepted class, offering and profile")
	// ErrNoReleaseWipe means the server's release would need a wipe that a
	// site serving it does not report it runs, so the release could never
	// free it. It is not bound until the site reports that it wipes.
	ErrNoReleaseWipe = custody.ErrNoReleaseWipe
	// ErrDrivesNotErasable means a site serving the server wipes released
	// servers but would refuse this server's planned drives, so its release
	// could never free it. The error names the drive and why.
	ErrDrivesNotErasable = custody.ErrDrivesNotErasable
	// ErrCleaningUncovered means the capacity names no CleaningPolicy, or
	// one that does not exist or is not valid.
	ErrCleaningUncovered = capacity.ErrUnresolved
	// ErrBootClaimsFull means the allocation's boot claim record is full:
	// no new boot claim is made until earlier ones are verified released.
	ErrBootClaimsFull = errors.New("the allocation's boot claims are not yet verified released, so no new boot claim is made")
	// ErrAllocationOnly means the allocation is allocation-only: it pins no
	// boot or install inputs, so nothing installs on it, powers it, attaches
	// its interfaces or wipes it.
	ErrAllocationOnly = fmt.Errorf("%w: the allocation is allocation-only", ErrUnsupported)
	// ErrEffectsUnproven means an allocation-only allocation cannot show
	// that nothing ran on its server: an operation was admitted under it,
	// or it records boot, cleaning or network state. It pins no boot
	// interface, so no wipe can clean it; the server stays held.
	ErrEffectsUnproven = errors.New("an operation was admitted for the allocation-only allocation, and nothing can clean its server")
)

// MaxBootClaims is how many boot claims an allocation's status records at
// once. It matches the CRD's limit on status.bootClaims.
const MaxBootClaims = 64

// Machine names one Machine incarnation in one consumer incarnation.
type Machine struct {
	// Consumer is the consumer's typed reference, as recorded in the
	// allocation's consumerRef.
	Consumer fleetv1.TypedReference
	// ConsumerUID is the consumer's incarnation. It goes into the
	// allocation's name and labels, never its spec.
	ConsumerUID types.UID
	Namespace   string
	Name        string
	UID         types.UID
}

// MachineOf is a resolved consumer's Machine.
func MachineOf(consumer tenancy.Consumer, machine *fleetv1.Machine) Machine {
	return Machine{Consumer: consumer.Ref, ConsumerUID: consumer.UID, Namespace: machine.Namespace, Name: machine.Name, UID: machine.UID}
}

func (m Machine) Valid() bool {
	return tenancy.Supported(m.Consumer) == nil && m.ConsumerUID != "" && m.Namespace != "" && m.Name != "" && m.UID != ""
}

func (m Machine) reference() fleetv1.AllocatedMachineReference {
	return fleetv1.AllocatedMachineReference{Namespace: m.Namespace, Name: m.Name}
}

// labels pin the Machine and consumer incarnations. No spec holds an object
// UID; the allocation's name hashes both, and these labels confirm them.
func (m Machine) labels() map[string]string {
	return map[string]string{fleetv1.LabelMachineUID: string(m.UID), fleetv1.LabelConsumerUID: string(m.ConsumerUID)}
}

// Name is the only name a Machine's allocation may have. It derives from the
// Machine UID within its consumer, so a retried create collides and equal
// UIDs in two consumers never share an allocation.
func Name(machine Machine) string {
	sum := sha256.Sum256([]byte(string(machine.ConsumerUID) + "/" + string(machine.UID)))
	return "alloc-" + hex.EncodeToString(sum[:])[:16]
}

// Quota reserves and releases the consumer's quota for one Machine. Both are
// idempotent and name the claim from the Machine, so a claim reserved before
// a crash, or before capacity was found, is released by the Machine alone.
type Quota interface {
	Acquire(ctx context.Context, machine Machine) (string, error)
	// Release returns nil once the Machine's claim no longer exists.
	Release(ctx context.Context, machine Machine) error
}

// Offers evaluates, from live inputs, whether a capacity may be offered and
// the hardware its latest passed commissioning inspected. The capacity
// projector implements it. The allocator never reads capacity conditions, so
// editing status cannot make a server allocatable.
type Offers interface {
	Offer(ctx context.Context, capacity *fleetv1.MachineCapacity) (bool, fleetv1.Hardware, error)
}

// Request is one Machine's allocation request, already admitted.
type Request struct {
	Machine Machine
	// Class is the consumer's MachineClass the Machine named, Offering the
	// provider MachineOffering it refers to, and Profile the provider
	// profile, or the consumer's custom profile, the Machine is accepted
	// for. All three are pinned on a new allocation. They may be nil only
	// to resume an allocation that already exists: its accepted contract
	// is retained and acquisition is not checked again.
	Class    *fleetv1.MachineClass
	Offering *providerv1.MachineOffering
	Profile  *fleetv1.MachineProfile
	// Location is the name of the Location the Machine asked for, from its
	// spec.locationRef. A new allocation selects only capacity whose
	// spec.locationRef names it. Resuming an allocation ignores it: a held
	// server stays with its Machine when its capacity's Location changes.
	Location  string
	Authority fleetv1.AllocationAuthority
	// MachineGeneration, RestartRequest and PowerState are the Machine's
	// generation, spec.restartRequest and spec.powerState as the caller read
	// them. A new allocation records them, so the restart and power requests
	// the Machine already carried when it was bound cause nothing on an
	// adopted server. Adopted capacity binds only a request that names the
	// generation.
	MachineGeneration int64
	RestartRequest    string
	PowerState        string
	// Installations are the names of the Installations that name the Machine,
	// read from the consumer project past any cache just before the bind
	// (see ListInstallations). A new adopted allocation records them, and
	// installs none of them. Adopted capacity binds only a request that
	// carries them; nil is not an empty list. One created after this read is
	// covered by RecordInstallationsAfterBind.
	Installations *[]string
}

func (r Request) accepted() bool {
	return r.Class != nil && r.Offering != nil && r.Profile != nil
}

// Allocator allocates, installs and releases on custody.
type Allocator struct {
	// Provider is the Metal provider's client to the provider project. It
	// must read through to the API server. It creates MachineAllocations
	// and DeviceInstallations.
	Provider        client.Client
	ProviderCreator ops.Creator
	// Releaser is the release controller's client. It creates DeviceWipes.
	Releaser       client.Client
	ReleaseCreator ops.Creator
	Custody        *custody.Coordinator
	// Namespace is the Devices' namespace. Capacities and allocations live
	// in it too.
	Namespace string
	Quota     Quota
	// CleaningGrace is how long release waits for a drive it cannot clean
	// before it holds the server for staff. Nil means DefaultCleaningGrace.
	CleaningGrace *time.Duration
	// Now is the clock; nil means time.Now.
	Now func() time.Time
	// Capacity decides which capacity may be offered.
	Capacity Offers
	// BootInterface and TargetDisks are pinned on each allocation.
	BootInterface string
	TargetDisks   []string
	PhysicalHTTPS bool
	// UnverifiedHandoff binds a physical server that nobody has held yet
	// without a verified wipe: only a release makes one, so a new server
	// can show none. The allocation then records no clean handoff, and the
	// coordinator admits its installations only under the same setting. A
	// server with an earlier holder needs the wipe whatever this says.
	UnverifiedHandoff bool
	// AllocationOnly names the Devices this allocator binds without boot
	// or install inputs. Their allocations pin neither, so no installation
	// or wipe is created for them, and their release wipes nothing. Such a
	// Device is offered only to the consumer its capacity is reserved for.
	// Nil means none.
	AllocationOnly func(device string) bool
	// BootAddresses attaches each installation's and wipe's boot NIC and
	// claims its provisioning address when the site's DHCP is synchronized.
	// IPAM's bootaddress.Claimer is the default source. Each requester uses
	// it with its own client. Nil means the site's DHCP is configured
	// independently of Fleet. New claims go through it; claims an operation
	// already holds are released through the source of their claim kind, so
	// after a switch to another source IPAM's claims are still released by
	// IPAM's verified release.
	BootAddresses bootaddress.Source
	// PreviousBootAddresses are sources the requesters used before
	// BootAddresses. Their claims are still released, listed and checked
	// through them, by claim kind, until no operation names their kind.
	// IPAM's claimer always takes part as the default.
	PreviousBootAddresses []bootaddress.Source
	// Network attaches Machine interfaces through the network owner. Nil
	// refuses every Machine that requests interfaces.
	Network Networks
	// Sites reads the boot delivery methods each serving site's enrollment
	// declares, the same declaration the coordinator admits against. Each
	// installation records the method selected from it.
	Sites custody.Sites
	// Machines reads a Machine live from its consumer's API. A recovery of
	// a server whose custody was lost asks it whether the release was
	// asked for. Nil reads nothing, so such a recovery is accepted only for
	// a project that departed or a reservation that was reclaimed.
	Machines MachineReleases
}

// MachineReleases reports, from a live read of the consumer's API, whether
// the Machine asks for its release: it is being deleted, or its name holds
// no object or one of another UID. An error means the read could not tell.
type MachineReleases func(ctx context.Context, machine Machine) (bool, error)

// ErrNoReportAddress means the site has no address source that claims a
// Machine's address without a boot attachment, so a virtual media install
// could not record the address its report must come from.
var ErrNoReportAddress = errors.New("allocation: virtual media needs an address source that claims the Machine's address")

// ErrNoDeliveryMethod means the site offers no delivery method the server
// is qualified for, so nothing can install it.
var ErrNoDeliveryMethod = errors.New("allocation: the site offers no delivery method the server is qualified for")

// ErrNoWipeMethod means the site offers no network boot, the only method a
// wipe uses, so a release cannot wipe the server there.
var ErrNoWipeMethod = errors.New("allocation: the site offers no network boot, the only method a wipe uses")

// ErrDeliveryUnknown means a serving site has not reported a current
// delivery declaration, so no method is selected yet.
var ErrDeliveryUnknown = errors.New("allocation: a serving site has not reported its delivery methods")

// ErrSiteUnreachable means a serving site could not be asked for its delivery
// declaration. It wraps the cause, which can name the site's address.
var ErrSiteUnreachable = errors.New("allocation: a serving site could not be reached")

// selectDelivery reads the Device and selects the method an installation
// records. It returns the Device it read. It succeeds only once every serving
// site has reported.
func (a *Allocator) selectDelivery(ctx context.Context, allocation *fleetv1.MachineAllocation) (ops.DeliveryInput, *inventory.Device, error) {
	key := client.ObjectKey{Namespace: a.Namespace, Name: allocation.Spec.DeviceRef.Name}
	device := &inventory.Device{}
	if err := a.Provider.Get(ctx, key, device); err != nil {
		return ops.DeliveryInput{}, nil, err
	}
	offered, known, err := custody.Offered(ctx, a.Sites, device)
	if err != nil {
		return ops.DeliveryInput{}, nil, fmt.Errorf("%w: %w", ErrSiteUnreachable, err)
	}
	if !known {
		return ops.DeliveryInput{}, nil, ErrDeliveryUnknown
	}
	input, ok := custody.SelectMethod(offered, custody.QualifiedMethods(device))
	if !ok {
		return ops.DeliveryInput{}, nil, ErrNoDeliveryMethod
	}
	return input, device, nil
}

// ReasonSSHLoginUnavailable is why an installation with SSH keys is refused
// where nobody has tested SSH from the internet: its owner might never reach
// the server.
const ReasonSSHLoginUnavailable = "SSHLoginUnavailable"

// The customer reads both messages as they are.
const (
	sshKeysNotCarried   = "Fleet can't put SSH keys on servers at this location yet. Nothing was installed."
	sshLoginUnavailable = "SSH login isn't available at this location yet. Nothing was installed."
)

// checkSSHLogin refuses SSH keys unless every site serving the Device reports
// that it carries them to the installed OS and that SSH from the internet was
// tested. A site that cannot be asked decides nothing. Call it after
// selectDelivery, which waits for a site that has not reported yet, so a
// missing report is not taken for a no.
func (a *Allocator) checkSSHLogin(ctx context.Context, device *inventory.Device) error {
	carried, err := custody.PublicUserDataCarried(ctx, a.Sites, device)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSiteUnreachable, err)
	}
	if !carried {
		return &catalog.Refusal{Reason: custody.ReasonBootstrapUnsupported, Message: sshKeysNotCarried}
	}
	tested, err := custody.InternetSSHTested(ctx, a.Sites, device)
	if err != nil {
		return fmt.Errorf("%w: %w", ErrSiteUnreachable, err)
	}
	if !tested {
		return &catalog.Refusal{Reason: ReasonSSHLoginUnavailable, Message: sshLoginUnavailable}
	}
	return nil
}

// InternetSSHTested reports whether every site serving the allocation's server
// says that SSH from the internet was tested, and whether each has reported. A
// server whose Device is gone is served by none, which is a no.
func (a *Allocator) InternetSSHTested(ctx context.Context, allocation *fleetv1.MachineAllocation) (tested, known bool, err error) {
	device := &inventory.Device{}
	if err := a.Provider.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: allocation.Spec.DeviceRef.Name}, device); apierrors.IsNotFound(err) {
		return false, true, nil
	} else if err != nil {
		return false, false, err
	}
	if _, known, err = custody.Offered(ctx, a.Sites, device); err != nil || !known {
		return false, false, err
	}
	tested, err = custody.InternetSSHTested(ctx, a.Sites, device)
	return tested, err == nil, err
}

// Get returns the Machine's allocation, or nil.
func (a *Allocator) Get(ctx context.Context, machine Machine) (*fleetv1.MachineAllocation, error) {
	allocation := &fleetv1.MachineAllocation{}
	if err := a.Provider.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: Name(machine)}, allocation); apierrors.IsNotFound(err) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	// A same-name Machine or consumer never inherits the allocation.
	if allocation.Spec.ConsumerRef != machine.Consumer || allocation.Spec.MachineRef != machine.reference() || allocation.Labels[fleetv1.LabelMachineUID] != string(machine.UID) || allocation.Labels[fleetv1.LabelConsumerUID] != string(machine.ConsumerUID) {
		return nil, ErrConflict
	}
	return allocation, nil
}

// Allocate gives the Machine one Device and returns its active allocation.
// A retry after a lost response finds the same allocation by name and never
// claims a second Device.
func (a *Allocator) Allocate(ctx context.Context, request Request) (*fleetv1.MachineAllocation, error) {
	if err := tenancy.Supported(request.Machine.Consumer); err != nil {
		return nil, err
	}
	if !request.Machine.Valid() {
		return nil, errors.New("allocation: an exact Machine is required")
	}
	// No spec holds an object UID: the allocation's name and labels carry
	// the incarnations, so the authority names its decision by name.
	for _, uid := range []types.UID{request.Machine.UID, request.Machine.ConsumerUID} {
		if strings.Contains(request.Authority.Principal, string(uid)) || strings.Contains(request.Authority.Decision, string(uid)) {
			return nil, fmt.Errorf("%w: the allocation authority records an object UID", ErrUnsupported)
		}
	}
	if request.Offering != nil && request.Offering.Spec.Capacity.MachineCapacities.Namespace != a.Namespace {
		return nil, errors.New("allocation: the offering selects capacity outside the Device namespace")
	}
	if !request.accepted() {
		// Resuming needs an allocation to resume; nothing, not even quota,
		// is reserved without an accepted contract.
		if existing, err := a.Get(ctx, request.Machine); err != nil {
			return nil, err
		} else if existing == nil {
			return nil, ErrNotAccepted
		}
	}
	var claim string
	if a.Quota != nil {
		var err error
		if claim, err = a.Quota.Acquire(ctx, request.Machine); err != nil {
			return nil, fmt.Errorf("reserve quota: %w", err)
		}
	}
	tried := map[string]bool{}
	var uncovered error
	for {
		allocation, err := a.Get(ctx, request.Machine)
		if err != nil {
			return nil, err
		}
		if allocation != nil {
			done, err := a.claim(ctx, allocation)
			if err != nil || done {
				return allocation, err
			}
			tried[allocation.Spec.MachineCapacityRef.Name] = true
			continue
		}
		// Selecting a Device is a new acquisition: it needs the contract
		// admission accepted.
		if !request.accepted() {
			return nil, ErrNotAccepted
		}
		// A reserved-only Machine binds its project's adopted capacity
		// first, skipping the offer; nothing else ever binds it.
		candidate, device, hardware, adoptionSkipped, err := a.adoptedCandidate(ctx, request, tried)
		if err != nil {
			return nil, err
		}
		if candidate == nil && len(AdoptionWaits(adoptionSkipped)) > 0 {
			// The project's adopted server is only temporarily blocked.
			// The Machine waits for it rather than binding another
			// reserved server in its place.
			return nil, fmt.Errorf("%w; skipped: %w", ErrInsufficientCapacity, errors.Join(uncovered, adoptionSkipped))
		}
		if candidate == nil {
			candidate, device, hardware, err = a.candidate(ctx, request, tried)
			if skipped := errors.Join(uncovered, adoptionSkipped); errors.Is(err, ErrInsufficientCapacity) && skipped != nil {
				return nil, fmt.Errorf("%w; skipped: %w", err, skipped)
			}
			if err != nil {
				return nil, err
			}
		}
		tried[candidate.Name] = true
		allocation, err = a.newAllocation(ctx, request, candidate, device, hardware, claim)
		if errors.Is(err, ErrCleaningUncovered) || errors.Is(err, ErrPhysicalInputs) || errors.Is(err, ErrAdoptionBlocked) {
			// Capacity without a usable cleaning policy is not eligible.
			// Nothing was claimed; try the next candidate, and report why
			// if none is left.
			uncovered = err
			continue
		}
		if err != nil {
			return nil, err
		}
		if err := a.Provider.Create(ctx, allocation); err != nil && !apierrors.IsAlreadyExists(err) {
			return nil, err
		}
	}
}

// claim claims custody for an existing allocation. It returns true when the
// allocation holds its Device. An allocation that never held it is deleted
// when another holder took the Device, so the caller selects again.
//
// A claim that returns an error may still have been stored, with only its
// answer lost. It is undone at once if the allocation is over, because a retry
// finds the Device already held and cannot tell that nothing ran.
func (a *Allocator) claim(ctx context.Context, allocation *fleetv1.MachineAllocation) (bool, error) {
	switch allocation.Status.Phase {
	case fleetv1.AllocationReleasing, fleetv1.AllocationReleased:
		return false, ErrReleased
	}
	// The capacity may have been disabled or removed, or its Device
	// recreated, after it was selected. An allocation that has not claimed
	// its Device yet is withdrawn then, so removing Disabled capacity never
	// races an allocation onto it and a recreated Device inherits nothing.
	if allocation.Status.Phase != fleetv1.AllocationActive {
		usable, err := a.capacityUsable(ctx, allocation)
		if err != nil && !errors.Is(err, errStorageUnread) {
			return false, err
		}
		if !usable && !a.holds(ctx, allocation) {
			if err != nil {
				return false, err
			}
			return false, a.withdraw(ctx, allocation)
		}
	}
	uid := types.UID(allocation.Labels[fleetv1.LabelDeviceUID])
	claimed := false
	took := func() { claimed = true }
	var err error
	// An adopted server is claimed with no clean handoff: its disks hold
	// its own consumer's workload, not another tenant's.
	if allocation.Spec.HTTPSInstall != nil && !allocation.Spec.Adopted() {
		proof := allocation.Spec.CleanHandoff
		switch {
		case proof != nil:
			err = a.Custody.ClaimAfterWipe(ctx, allocation.Spec.DeviceRef.Name, uid, allocation.Name, proof.Wipe, proof.Fence, took)
		case a.UnverifiedHandoff:
			err = a.Custody.ClaimNeverHeld(ctx, allocation.Spec.DeviceRef.Name, uid, allocation.Name, took)
		default:
			return false, ErrPhysicalInputs
		}
	} else if allocation.Spec.Adopted() {
		err = a.Custody.ClaimAdopted(ctx, allocation.Spec.DeviceRef.Name, uid, allocation.Name, took)
	} else {
		err = a.Custody.Claim(ctx, allocation.Spec.DeviceRef.Name, uid, allocation.Name, took)
	}
	switch {
	case err == nil:
		err := a.activate(ctx, allocation, claimed)
		return err == nil, err
	case !errors.Is(err, custody.ErrUnavailable):
		if claimed {
			err = errors.Join(err, a.Custody.Unclaim(ctx, allocation.Spec.DeviceRef.Name, allocation.Name))
		}
		return false, err
	case allocation.Status.Phase == fleetv1.AllocationActive:
		return false, ErrCustodyLost
	}
	log.FromContext(ctx).Info("custody refused the claim", "allocation", allocation.Name, "device", allocation.Spec.DeviceRef.Name, "error", err.Error())
	// No effect ran under this allocation: it never held the Device.
	return false, a.withdraw(ctx, allocation)
}

// activate makes an allocation that custody now names Active. The claim rests
// on the allocation as it was read, and another manager, or a reclaim, may
// have released it since. So the allocation is read again after the claim: a
// claim made for an allocation that is already Released or deleted is undone,
// because nothing else would free the server. One that is still Releasing is
// left to its release, which looks at custody again when it ends. The name of
// a deleted allocation can be in use again for another Device, and that
// allocation is not the one claimed for. In use again for the same Device, it
// takes the claim over first, so an undo that is still running leaves the
// Device to it.
//
// The quota of a Released allocation is returned here, because this pass may
// have reserved it again after the release returned it. The quota of a deleted
// allocation stays: a withdrawn allocation is deleted too, while its Machine is
// live. ReleaseMachine returns it once the Machine is not.
//
// claimed is set when this pass took the Device, and unset when the allocation
// already held it. Unclaim decides from custody alone whether the undo is safe,
// so a pass that only found the claim undoes it too.
func (a *Allocator) activate(ctx context.Context, allocation *fleetv1.MachineAllocation, claimed bool) error {
	if !claimed && allocation.Status.Phase == fleetv1.AllocationActive {
		return nil
	}
	var err error
	for range maxActivations {
		current := &fleetv1.MachineAllocation{}
		err = a.Provider.Get(ctx, client.ObjectKeyFromObject(allocation), current)
		if client.IgnoreNotFound(err) != nil {
			return err
		}
		released := current.Status.Phase == fleetv1.AllocationReleased
		if err != nil || released || current.Spec.DeviceRef.Name != allocation.Spec.DeviceRef.Name {
			if err := a.Custody.Unclaim(ctx, allocation.Spec.DeviceRef.Name, allocation.Name); err != nil {
				return err
			}
			if released {
				if err := a.releaseQuota(ctx, allocation, Owner(allocation)); err != nil {
					return err
				}
			}
			return ErrReleased
		}
		if current.Status.Phase == fleetv1.AllocationReleasing {
			return ErrReleased
		}
		if current.Status.Phase != fleetv1.AllocationActive && (!claimed || current.UID != allocation.UID) {
			if err := a.Custody.TakeOver(ctx, current.Spec.DeviceRef.Name, current.Name, current.UID); err != nil {
				return err
			}
		}
		if err = a.setPhase(ctx, current, fleetv1.AllocationActive); err == nil {
			*allocation = *current
			return nil
		} else if !apierrors.IsConflict(err) && !apierrors.IsNotFound(err) {
			return err
		}
	}
	return err
}

// maxActivations bounds how often activate reads an allocation that keeps
// changing. The caller retries after that.
const maxActivations = 5

var errStorageUnread = errors.New("waiting for discovery to read the server's storage")

// withdraw deletes an allocation that never held its Device.
func (a *Allocator) withdraw(ctx context.Context, allocation *fleetv1.MachineAllocation) error {
	uid, version := allocation.UID, allocation.ResourceVersion
	if err := a.Provider.Delete(ctx, allocation, client.Preconditions{UID: &uid, ResourceVersion: &version}); err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
		return err
	}
	return nil
}

// capacityUsable reports whether the allocation's capacity still exists,
// enabled, not deleting and not reserved for another consumer, and its
// Device is still the incarnation the allocation and the capacity's
// registration name. A Device that records a running external workload is
// usable only by an allocation that adopts it; the claim checks that again.
// An allocation-only or reserved-only allocation also needs the capacity
// still reserved for its consumer, so a reservation cleared or moved before
// the claim withdraws it.
func (a *Allocator) capacityUsable(ctx context.Context, allocation *fleetv1.MachineAllocation) (bool, error) {
	reference := allocation.Spec.MachineCapacityRef
	machine := &fleetv1.MachineCapacity{}
	if err := a.Provider.Get(ctx, client.ObjectKey{Namespace: reference.Namespace, Name: reference.Name}, machine); apierrors.IsNotFound(err) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	if !machine.Spec.HasDevice() || machine.Spec.DeviceName() != allocation.Spec.DeviceRef.Name || !machine.DeletionTimestamp.IsZero() {
		return false, nil
	}
	// An adopted allocation needs the capacity to adopt exactly what it
	// pinned. Any other allocation needs Enabled capacity that adopts
	// nobody: adopted capacity is never offered.
	if allocation.Spec.Adopted() {
		if !adoptionUsable(machine, allocation) {
			return false, nil
		}
	} else if machine.Spec.AllocationPolicy != "Enabled" || machine.Spec.Adoption != nil || !reservedFor(machine, allocation.Spec.ConsumerRef, allocation.Spec.AllocationOnly || allocation.Spec.ReservedOnly) {
		return false, nil
	}
	device := &inventory.Device{}
	if err := a.Provider.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: allocation.Spec.DeviceRef.Name}, device); apierrors.IsNotFound(err) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	if !allocation.Spec.Adopted() && inventory.RunsExternalWorkload(device) {
		return false, nil
	}
	if allocation.Spec.HTTPSInstall != nil {
		target := machine.Spec.HTTPSInstall
		if target == nil || target.BootInterface != allocation.Spec.BootInterface || !slices.Equal(allocation.Spec.TargetDisks, []string{httpsboot.TargetDisk(target.TargetDiskSerial)}) || machine.Spec.CleaningPolicyRef.Name != allocation.Spec.CleaningPolicy.Name || machine.Spec.DeviceName() != device.Name {
			return false, nil
		}
		if read := cleaning.StorageUnread(device); read != nil {
			return false, fmt.Errorf("%w: %s", errStorageUnread, read.Message)
		}
		drives, err := cleaning.Manifest(allocation.Spec.CleaningPolicy.Spec, cleaning.StorageOf(device))
		if err != nil || !slices.Equal(drives, allocation.Spec.Drives) {
			return false, nil
		}
		pin, err := pinPhysicalTarget(target, device, drives)
		if err != nil || *pin != *allocation.Spec.HTTPSInstall {
			return false, nil
		}
	}
	return string(device.UID) == allocation.Labels[fleetv1.LabelDeviceUID] && registeredFor(machine, device), nil
}

// registeredFor reports whether registered capacity was created for this
// Device incarnation.
func registeredFor(machine *fleetv1.MachineCapacity, device *inventory.Device) bool {
	return capacity.RegisteredFor(machine, device)
}

// reservedFor reports whether the capacity's reservation lets the consumer
// take it. Unreserved capacity is shared, and reserved capacity goes only to
// the consumer it names. With dedicated, the capacity must be reserved for
// the consumer: an allocation-only server, and capacity taken through a
// reserved-only offering, is never shared.
func reservedFor(machine *fleetv1.MachineCapacity, consumer fleetv1.TypedReference, dedicated bool) bool {
	if reserved := machine.Spec.ReservedFor; reserved != nil {
		return *reserved == consumer
	}
	return !dedicated
}

func (a *Allocator) allocationOnly(capacity *fleetv1.MachineCapacity) bool {
	return (a.PhysicalHTTPS && capacity.Spec.HTTPSInstall == nil) || (a.AllocationOnly != nil && capacity.Spec.HasDevice() && a.AllocationOnly(capacity.Spec.DeviceName()))
}

// holds reports whether custody already names the allocation, as after a
// claim whose phase write was lost.
func (a *Allocator) holds(ctx context.Context, allocation *fleetv1.MachineAllocation) bool {
	state := &ops.DeviceCustody{}
	if err := a.Provider.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: allocation.Spec.DeviceRef.Name}, state); err != nil {
		return false
	}
	holder := state.Spec.Holder
	return holder.AllocationRef != nil && holder.AllocationRef.Name == allocation.Name
}

// candidate returns the first capacity in the Machine's Location that the
// projection offers for the profile and whose Device custody looks free,
// with the hardware its commissioning inspected. Capacity that names no
// Location is never offered. Capacity reserved for the Machine's consumer
// comes first, then shared capacity, each by name; capacity reserved for
// another consumer is never offered, and a reserved-only offering offers
// only capacity reserved for the Machine's consumer. Custody decides; this
// only skips Devices that are visibly taken. The cheap per-capacity reads, the Device's identity and its
// custody, come before the evaluation, which lists the provider project. A
// capacity whose reads or evaluation fail is skipped; the error is returned
// only when no capacity is offered.
func (a *Allocator) candidate(ctx context.Context, request Request, tried map[string]bool) (*fleetv1.MachineCapacity, *inventory.Device, fleetv1.Hardware, error) {
	selector, err := metav1.LabelSelectorAsSelector(&request.Offering.Spec.Capacity.MachineCapacities.Selector)
	if err != nil {
		return nil, nil, fleetv1.Hardware{}, fmt.Errorf("invalid MachineOffering selector: %w", err)
	}
	reservedOnly := request.Offering.Spec.Capacity.ReservedOnly
	var capacities fleetv1.MachineCapacityList
	if err := a.Provider.List(ctx, &capacities, client.InNamespace(a.Namespace), client.MatchingLabelsSelector{Selector: selector}); err != nil {
		return nil, nil, fleetv1.Hardware{}, err
	}
	sort.Slice(capacities.Items, func(i, j int) bool {
		left, right := capacities.Items[i], capacities.Items[j]
		if (left.Spec.ReservedFor != nil) != (right.Spec.ReservedFor != nil) {
			return left.Spec.ReservedFor != nil
		}
		return left.Name < right.Name
	})
	if a.Capacity == nil {
		return nil, nil, fleetv1.Hardware{}, errors.New("allocation: no capacity evaluator")
	}
	// One pass reads each list the evaluation needs once, when the
	// evaluator supports it, instead of once per capacity.
	offer := a.Capacity.Offer
	if passes, ok := a.Capacity.(interface {
		Pass() func(context.Context, *fleetv1.MachineCapacity) (bool, fleetv1.Hardware, error)
	}); ok {
		offer = passes.Pass()
	}
	var failed error
	var uncovered, unwiped error
	for index := range capacities.Items {
		capacity := &capacities.Items[index]
		// Planned capacity, with no Device attached, is never a candidate, and
		// neither is capacity that predates the slot model.
		// Adopted capacity binds only a reserved-only Machine of its
		// project, never through the search.
		if tried[capacity.Name] || !capacity.Spec.HasSlot() || !capacity.Spec.HasDevice() || capacity.Spec.AllocationPolicy != "Enabled" || capacity.Spec.Adoption != nil || !capacity.DeletionTimestamp.IsZero() || !selector.Matches(labels.Set(capacity.Labels)) {
			continue
		}
		if !inLocation(capacity, request.Location) {
			continue
		}
		if !reservedFor(capacity, request.Machine.Consumer, reservedOnly || a.allocationOnly(capacity)) {
			continue
		}
		device := &inventory.Device{}
		if err := a.Provider.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: capacity.Spec.DeviceName()}, device); apierrors.IsNotFound(err) {
			continue
		} else if err != nil {
			failed = errors.Join(failed, fmt.Errorf("capacity %s: %w", capacity.Name, err))
			continue
		}
		// A server without a hardware ID never backs capacity, whatever the
		// evaluation would say.
		if inventory.CapacityBackingError(device) != nil {
			continue
		}
		// The Device may have been recreated since the projection read it.
		if !registeredFor(capacity, device) {
			continue
		}
		state := &ops.DeviceCustody{}
		if err := a.Provider.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: device.Name}, state); apierrors.IsNotFound(err) {
			continue
		} else if err != nil {
			failed = errors.Join(failed, fmt.Errorf("capacity %s: %w", capacity.Name, err))
			continue
		}
		if !Free(state, device) {
			continue
		}
		// Custody with no holder does not show the server is free while an
		// allocation that held it has not been Released: its disks are
		// not wiped.
		if occupant, err := custody.Occupant(ctx, a.Provider, device); err != nil {
			failed = errors.Join(failed, fmt.Errorf("capacity %s: %w", capacity.Name, err))
			continue
		} else if occupant != "" {
			continue
		}
		offered, hardware, err := offer(ctx, capacity)
		if errors.Is(err, ErrCleaningUncovered) {
			uncovered = fmt.Errorf("capacity %s: %w", capacity.Name, err)
			continue
		}
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("capacity %s: %w", capacity.Name, err))
			continue
		}
		if !offered || !matches(request.Profile.Spec, hardware) {
			continue
		}
		// Every release but an allocation-only one wipes the server, so a
		// matching server its site cannot wipe, or whose drives it would
		// refuse, is skipped, and said so.
		if !a.allocationOnly(capacity) {
			switch err := a.releaseErasable(ctx, capacity, device); {
			case errors.Is(err, ErrNoReleaseWipe), errors.Is(err, ErrDrivesNotErasable):
				unwiped = fmt.Errorf("capacity %s: %w", capacity.Name, err)
				continue
			case errors.Is(err, ErrCleaningUncovered):
				uncovered = err
				continue
			case err != nil:
				failed = errors.Join(failed, fmt.Errorf("capacity %s: %w", capacity.Name, err))
				continue
			}
		}
		return capacity, device, hardware, nil
	}
	if failed != nil {
		return nil, nil, fleetv1.Hardware{}, failed
	}
	if skipped := errors.Join(uncovered, unwiped); skipped != nil {
		return nil, nil, fleetv1.Hardware{}, fmt.Errorf("%w; skipped: %w", ErrInsufficientCapacity, skipped)
	}
	return nil, nil, fleetv1.Hardware{}, ErrInsufficientCapacity
}

// releaseErasable reports nil when every site serving the Device would erase
// the drives its release would plan were it bound now, by the same check the
// site's wipe makes. It wraps ErrNoReleaseWipe for a site that erases
// nothing, ErrDrivesNotErasable for drives a site would refuse, and
// ErrCleaningUncovered for a server the policy does not cover. Any other
// error means a site or the policy could not be read.
func (a *Allocator) releaseErasable(ctx context.Context, capacity *fleetv1.MachineCapacity, device *inventory.Device) error {
	capabilities, err := custody.ReleaseWipeCapabilities(ctx, a.Sites, device)
	if err != nil || len(capabilities) == 0 {
		return err
	}
	policy, err := a.pinCleaning(ctx, capacity)
	if err != nil {
		return err
	}
	drives, err := cleaning.BindPlan(policy.Spec, cleaning.StorageOf(device))
	if err != nil {
		return fmt.Errorf("%w: capacity %s: %v", ErrCleaningUncovered, capacity.Name, err)
	}
	return custody.ErasableBy(capabilities, drives)
}

// pinErasable reports nil when every site serving the Device would erase the
// drives a wipe planned from the pin covers now. A staff recovery and a free
// server's wipe request ask it before they are accepted. Its errors are
// releaseErasable's, except that a site that has not reported yet is not
// ErrNoReleaseWipe: ErrNoReleaseWipe and ErrDrivesNotErasable are final, and
// any other means that the site or the drives could not be read. A plan that
// covers no drive, or a drive no wipe can clean, is left to the caller's next
// step, which says so.
func (a *Allocator) pinErasable(ctx context.Context, device *inventory.Device, pin ops.RecoveryPin) error {
	drives, err := cleaning.Plan(pin.CleaningPolicy.Spec, pin.Drives, cleaning.StorageOf(device), nil)
	if err != nil || len(drives) == 0 {
		return err
	}
	// Before the first pass that reads its placement, no site serves the
	// Device. That is not a site that wipes nothing.
	if placed, ok := a.Sites.(custody.PlacedSites); ok && placed.Unplaced(device) {
		return errors.New("no site serves the Device yet: its placement is missing or could not be read")
	}
	capabilities, err := custody.ReleaseWipeCapabilities(ctx, a.Sites, device)
	if errors.Is(err, custody.ErrReleaseWipeNotReported) {
		return errors.New("the site serving the Device has not reported what its release wipe erases yet")
	}
	if err != nil || !cleaning.Cleanable(drives) {
		return err
	}
	return custody.ErasableBy(capabilities, drives)
}

// inLocation reports whether the capacity names the Location. Capacity that
// names none is in no Location, and an empty name matches nothing.
func inLocation(capacity *fleetv1.MachineCapacity, location string) bool {
	return location != "" && capacity.Spec.LocationRef != nil && capacity.Spec.LocationRef.Name == location
}

// Free reports whether custody shows the Device free: for this Device
// incarnation, holder None and no active operation.
func Free(state *ops.DeviceCustody, device *inventory.Device) bool {
	spec := state.Spec
	return !custody.Ending(state) && state.Labels[ops.LabelDeviceUID] == string(device.UID) && spec.Holder.Type == ops.HolderNone &&
		spec.ActiveOperation == nil && inventory.LifecycleOf(device) == inventory.DeviceActive
}

func (a *Allocator) newAllocation(ctx context.Context, request Request, capacity *fleetv1.MachineCapacity, device *inventory.Device, hardware fleetv1.Hardware, claim string) (*fleetv1.MachineAllocation, error) {
	policy, err := a.pinCleaning(ctx, capacity)
	if err != nil {
		return nil, err
	}
	// An allocation-only allocation pins no boot or install inputs and no
	// drive manifest: Fleet never installs on or wipes its server, so it
	// accounts for none of its drives.
	bootInterface, targetDisks := a.BootInterface, slices.Clone(a.TargetDisks)
	drives := []ops.ManifestDrive{}
	// An adopted allocation is never allocation-only: it pins the cleaning
	// policy, the drive manifest and a boot interface, so its release
	// always wipes. It pins an install target only from the HTTPS install
	// target staff declared for the server, never from the allocator's
	// global target disks, which name disks of servers Fleet provisioned.
	// It pins no clean handoff.
	var adoption *fleetv1.MachineAdoption
	if capacity.Spec.Adoption != nil {
		pinned := *capacity.Spec.Adoption
		adoption = &pinned
	}
	allocationOnly := adoption == nil && a.allocationOnly(capacity)
	var physical *ops.HTTPSInstallInput
	var handoff *fleetv1.CleanHandoff
	switch {
	case adoption != nil:
		drives, err = cleaning.Manifest(policy.Spec, cleaning.StorageOf(device))
		if err != nil {
			return nil, fmt.Errorf("%w: capacity %s: %v", ErrCleaningUncovered, capacity.Name, err)
		}
		if len(drives) == 0 {
			return nil, fmt.Errorf("%w: capacity %s: discovery reports no drive to wipe at release", ErrCleaningUncovered, capacity.Name)
		}
		if bootInterface, err = a.adoptedBoot(capacity); err != nil {
			return nil, err
		}
		targetDisks = nil
	case allocationOnly:
		bootInterface, targetDisks = "", nil
	default:
		// The manifest pins every drive the server has now. A server with a
		// drive the policy cannot clean, or storage discovery has not
		// reported, is not covered.
		drives, err = cleaning.Manifest(policy.Spec, cleaning.StorageOf(device))
		if err != nil {
			return nil, fmt.Errorf("%w: capacity %s: %v", ErrCleaningUncovered, capacity.Name, err)
		}
	}
	switch {
	case allocationOnly:
	case a.PhysicalHTTPS:
		physical, err = pinPhysicalTarget(capacity.Spec.HTTPSInstall, device, drives)
		if err != nil {
			return nil, fmt.Errorf("%w: capacity %s: %v", ErrPhysicalInputs, capacity.Name, err)
		}
		bootInterface = capacity.Spec.HTTPSInstall.BootInterface
		// A clean handoff proves a server was wiped of the last tenant's
		// data. An adopted server holds its own consumer's workload, and
		// wiping it would destroy that workload.
		if adoption == nil {
			handoff, err = a.cleanHandoff(ctx, device, policy, drives)
			if errors.Is(err, ErrPhysicalInputs) && a.UnverifiedHandoff {
				err = a.neverHeld(ctx, device, err)
			}
			if err != nil {
				return nil, err
			}
		}
		targetDisks = []string{httpsboot.TargetDisk(capacity.Spec.HTTPSInstall.TargetDiskSerial)}
	default:
		for _, disk := range targetDisks {
			if !slices.ContainsFunc(drives, func(d ops.ManifestDrive) bool { return d.Name == disk }) {
				return nil, fmt.Errorf("%w: capacity %s has no drive %s to install on", ErrCleaningUncovered, capacity.Name, disk)
			}
		}
	}
	classDigest, err := custody.SpecDigest(request.Class.Spec)
	if err != nil {
		return nil, err
	}
	offeringDigest, err := custody.SpecDigest(request.Offering.Spec)
	if err != nil {
		return nil, err
	}
	profileDigest, err := custody.SpecDigest(request.Profile.Spec)
	if err != nil {
		return nil, err
	}
	labels := request.Machine.labels()
	labels[fleetv1.LabelDeviceUID] = string(device.UID)
	// Only an adopted server may already run what the Machine's powerState
	// would change.
	initialPower := ""
	if adoption != nil {
		initialPower = request.PowerState
	}
	allocation := &fleetv1.MachineAllocation{
		ObjectMeta: metav1.ObjectMeta{Name: Name(request.Machine), Namespace: a.Namespace, Labels: labels},
		Spec: fleetv1.MachineAllocationSpec{
			ConsumerRef:        request.Machine.Consumer,
			MachineRef:         request.Machine.reference(),
			MachineCapacityRef: fleetv1.NamespacedReference{Namespace: capacity.Namespace, Name: capacity.Name},
			DeviceRef:          fleetv1.AllocatedDeviceReference{Name: device.Name},
			Accepted: fleetv1.AcceptedContract{
				MachineClassRef:    fleetv1.ContentReference{Name: request.Class.Name, Generation: request.Class.Generation, Digest: classDigest},
				MachineOfferingRef: fleetv1.ContentReference{Name: request.Offering.Name, Generation: request.Offering.Generation, Digest: offeringDigest},
				MachineProfileRef:  fleetv1.ContentReference{Name: request.Profile.Name, Generation: request.Profile.Generation, Digest: profileDigest},
				CPU:                request.Profile.Spec.CPU,
				Memory:             request.Profile.Spec.Memory,
				Access:             request.Offering.Spec.Access,
			},
			Hardware:       hardware,
			HTTPSInstall:   physical,
			CleanHandoff:   handoff,
			Authority:      request.Authority,
			CleaningPolicy: policy,
			Drives:         drives,
			BootInterface:  bootInterface,
			TargetDisks:    targetDisks,
			AllocationOnly: allocationOnly,
			Adoption:       adoption,
			// What the Machine asked for when it was bound: an adopted
			// server serves only what it asks for afterwards.
			MachineGeneration:     request.MachineGeneration,
			InitialRestartRequest: request.RestartRequest,
			InitialPowerState:     initialPower,
			// Recorded so that the claim checks the reservation again from
			// the allocation alone, whatever the offering says by then.
			ReservedOnly: request.Offering.Spec.Capacity.ReservedOnly,
		},
	}
	if adoption != nil {
		allocation.Spec.InstallationsAtBind = request.Installations
	}
	if claim != "" {
		allocation.Spec.QuotaClaimRef = &fleetv1.LocalReference{Name: claim}
	}
	return allocation, nil
}

// setPhase writes the allocation's phase with the resourceVersion read.
func (a *Allocator) setPhase(ctx context.Context, allocation *fleetv1.MachineAllocation, phase string) error {
	if allocation.Status.Phase == phase {
		return nil
	}
	allocation.Status.Phase = phase
	return a.Provider.Status().Update(ctx, allocation)
}

// Installation is one Installation an allocation's Machine requested.
type Installation struct {
	// Bootstrap is the bootstrap data the caller read, under the
	// Installation creator's authority, from its bootstrap Secret. It is
	// set exactly when the Installation names one.
	Bootstrap    *sealed.Payload
	Installation *fleetv1.Installation
	// Consumer reads the consumer project past any cache. An adopted
	// allocation that has not recorded the Installations seen after its bind
	// lists them through it. Without it such an allocation installs nothing.
	Consumer client.Reader
	// Current is the Machine's current installation, or empty.
	Current string
	// History is the allocation's other installations, as History returned
	// them. Nil makes Install read them.
	History *History
	// Image is the provider image the catalog resolved for the
	// Installation. Install checks it against the allocation's hardware
	// and retains its digest on the operation.
	Image catalog.Image
}

// Install creates the DeviceInstallation for an Installation. It is
// create-only: a retry finds the same operation by name. Everything that can
// refuse the Installation's SSH keys is checked before it claims an address or
// creates anything. An operation that exists is returned whatever the sites
// report now.
func (a *Allocator) Install(ctx context.Context, allocation *fleetv1.MachineAllocation, request Installation) (*ops.DeviceInstallation, error) {
	installation := request.Installation
	if allocation.Spec.AllocationOnly {
		return nil, ErrAllocationOnly
	}
	if allocation.Spec.Adopted() && len(allocation.Spec.TargetDisks) == 0 {
		return nil, ErrAdoptedNoTarget
	}
	if allocation.Status.Phase != fleetv1.AllocationActive {
		return nil, ErrReleased
	}
	if allocation.Spec.Adopted() {
		if err := a.checkCreatedAfterBind(ctx, allocation, request); err != nil {
			return nil, err
		}
	}
	if installation.Spec.NamesBootstrapSecret() != (request.Bootstrap != nil) {
		return nil, fmt.Errorf("%w: the bootstrap data is not read", ErrUnsupported)
	}
	predecessor := installation.Spec.ExpectedPredecessor
	overWorkload := predecessor.Type == fleetv1.PredecessorExistingWorkload
	if (request.Current == "" && predecessor.Type != "None" && !overWorkload) || (request.Current != "" && (predecessor.Type != "Installation" || predecessor.Name != request.Current)) {
		return nil, ErrPredecessor
	}
	userData, err := sshkeys.ForInstallation(&installation.Spec)
	if err != nil {
		return nil, &catalog.Refusal{Reason: sshkeys.ReasonInvalid, Message: err.Error()}
	}
	image := request.Image
	if image.Name == "" || image.Definition.Digest == "" {
		return nil, fmt.Errorf("%w: %w: the image is not resolved", ErrUnsupported, ErrImageUnusable)
	}
	hardware := allocation.Spec.Hardware
	if allocation.Spec.HTTPSInstall != nil && hardware.Firmware == nil {
		// Commissioning may not report a firmware mode. An HTTPS install
		// boots only over UEFI HTTP, and succeeds only when the installed
		// OS's first boot reports UEFI.
		hardware.Firmware = &fleetv1.HardwareFirmware{BootMode: fleetv1.FirmwareUEFI}
	}
	if err := catalog.Compatible(image.Definition, hardware, installation.Spec.NamesBootstrapSecret()); err != nil {
		return nil, err
	}
	if userData != "" {
		if err := catalog.TakesSSHKeys(image.Definition); err != nil {
			return nil, err
		}
	}
	name := custody.InstallationName(allocation.Name, string(installation.UID))
	labels := operationLabels(allocation)
	labels[ops.LabelInstallationUID] = string(installation.UID)
	operation := &ops.DeviceInstallation{
		ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: a.Namespace, Labels: labels},
		Spec: ops.DeviceInstallationSpec{
			OperationEnvelope: a.envelope(allocation, a.ProviderCreator),
			Image:             ops.ImageInput{Name: image.Name, Digest: image.Definition.Digest, FirmwareModes: slices.Clone(image.Definition.FirmwareModes)},
			Hostname:          machineHostname(allocation.Spec.MachineRef.Name),
			BootInterface:     allocation.Spec.BootInterface,
			TargetDisks:       slices.Clone(allocation.Spec.TargetDisks),
		},
	}
	if err := physicalImage(allocation.Spec, request, &operation.Spec); err != nil {
		return nil, err
	}
	if userData != "" {
		// Custody admits public user-data only on an HTTPS installation.
		if operation.Spec.HTTPSInstall == nil {
			return nil, &catalog.Refusal{Reason: custody.ReasonBootstrapUnsupported, Message: sshKeysNotCarried}
		}
		operation.Spec.PublicUserData = userData
	}
	// An existing installation keeps the delivery and boot address it was
	// created with; the address may already be released.
	existing := &ops.DeviceInstallation{}
	err = a.Provider.Get(ctx, client.ObjectKeyFromObject(operation), existing)
	if err == nil {
		operation.Spec.BootNetwork = existing.Spec.BootNetwork
		operation.Spec.Delivery = existing.Spec.Delivery
		// One created before installations recorded a hostname has none.
		if existing.Spec.Hostname == "" {
			operation.Spec.Hostname = ""
		}
		return sameInstallation(operation, request.Bootstrap != nil, existing)
	} else if !apierrors.IsNotFound(err) {
		return nil, err
	}
	history := request.History
	if history == nil {
		if history, err = a.History(ctx, allocation, name); err != nil {
			return nil, err
		}
	}
	if history.Unended != nil {
		return nil, fmt.Errorf("%w: %s", ErrInstalling, history.Unended.Name)
	}
	// Current is what the caller read on the Machine, which can be behind
	// what the server runs. An installation made before its Installation's
	// name was recorded is not compared here.
	if history.Current != nil {
		if recorded := history.Current.Annotations[ops.AnnotationInstallationName]; overWorkload || recorded != "" && recorded != request.Current {
			return nil, ErrPredecessor
		}
	}
	// This refusal is final and says that nothing was installed, so it comes
	// after the lookup of an operation that exists.
	if history.Workload && predecessor.Type == "None" {
		return nil, ErrWorkloadNotAcknowledged
	}
	operation.Annotations = map[string]string{ops.AnnotationInstallationName: installation.Name, ops.AnnotationPredecessor: custody.PredecessorOf(history.Last)}
	if userData != "" {
		operation.Annotations[ops.AnnotationLoginUser] = image.Definition.LoginUser
	}
	if image.Definition.DisplayName != "" {
		operation.Annotations[ops.AnnotationImageDisplayName] = image.Definition.DisplayName
	}
	if image.Definition.BuildDate != "" {
		operation.Annotations[ops.AnnotationImageBuildDate] = image.Definition.BuildDate
	}
	delivery, device, err := a.selectDelivery(ctx, allocation)
	if err != nil {
		return nil, err
	}
	if allocation.Spec.HTTPSInstall != nil && (delivery.Method != ops.DeliveryNetworkBoot || a.installClaims() != nil) {
		return nil, fmt.Errorf("%w: physical HTTPS requires independent network boot", ErrPhysicalInputs)
	}
	if userData != "" {
		if err := a.checkSSHLogin(ctx, device); err != nil {
			return nil, err
		}
	}
	// Network boot needs a provisioning address. Virtual media needs the
	// Machine's address instead, which its installed OS reports from; it
	// is claimed, recorded and released the same way, with no boot
	// attachment.
	switch delivery.Method {
	case ops.DeliveryNetworkBoot:
		if operation.Spec.BootNetwork, err = a.bootNetwork(ctx, a.installClaims(), allocation, "DeviceInstallation", operation.Name); err != nil {
			return nil, err
		}
	case ops.DeliveryVirtualMedia:
		source := a.installClaims()
		if _, attaching := source.(attaches); source == nil || attaching {
			return nil, ErrNoReportAddress
		}
		if delivery.ReportAddress, err = a.bootNetwork(ctx, source, allocation, "DeviceInstallation", operation.Name); err != nil {
			return nil, err
		}
	}
	operation.Spec.Delivery = delivery
	if request.Bootstrap != nil {
		// The payload is written before the operation that names it. A
		// payload left by a crash is named by no operation, and the
		// coordinator's sweep deletes it.
		payload, err := sealed.Seal(*request.Bootstrap, name, allocation.Name, a.Namespace)
		if err != nil {
			return nil, err
		}
		if err := a.Provider.Create(ctx, payload); err != nil {
			return nil, err
		}
		operation.Spec.Bootstrap = &ops.SealedInput{Ref: payload.Name, Digest: payload.Spec.Digest}
	}
	if err := a.Provider.Create(ctx, operation); apierrors.IsAlreadyExists(err) {
		// A concurrent admission won. Its payload is the admitted one, and
		// the sweep deletes this one.
		if err := a.Provider.Get(ctx, client.ObjectKeyFromObject(operation), existing); err != nil {
			return nil, err
		}
		return sameInstallation(operation, request.Bootstrap != nil, existing)
	} else if err != nil {
		return nil, err
	}
	return operation, nil
}

// History is what an allocation's installations did to its server.
type History struct {
	// Current is the installation the server runs, or nil.
	Current *ops.DeviceInstallation
	// Last is the last that ended and may have changed the server, or nil.
	// It is Current unless a later one failed.
	Last *ops.DeviceInstallation
	// Unended is one that has not ended, or nil.
	Unended *ops.DeviceInstallation
	// Workload: the allocation adopted the server with a workload Fleet did
	// not install, and no installation has succeeded on it since. One that
	// failed can have left some of the workload.
	Workload bool
}

// History reads the allocation's installations. It leaves out the one named
// except, which a concurrent request for the same Installation may have
// created since the caller looked it up. A list cannot keep two callers from
// both creating an installation; custody admission, which checks the
// predecessor each records, decides between them.
func (a *Allocator) History(ctx context.Context, allocation *fleetv1.MachineAllocation, except string) (*History, error) {
	var list ops.DeviceInstallationList
	if err := a.Provider.List(ctx, &list, client.InNamespace(a.Namespace), client.MatchingLabels(operationLabels(allocation))); err != nil {
		return nil, err
	}
	list.Items = slices.DeleteFunc(list.Items, func(operation ops.DeviceInstallation) bool { return operation.Name == except })
	history := &History{Current: custody.CurrentInstallation(list.Items, allocation.Name), Last: custody.LastRun(list.Items, allocation.Name)}
	history.Workload = allocation.Spec.Adopted() && history.Current == nil
	for index := range list.Items {
		operation := &list.Items[index]
		if reference := operation.Spec.Authority.AllocationRef; reference != nil && reference.Name == allocation.Name && !operation.Status.Phase.Ended() {
			history.Unended = operation
		}
	}
	return history, nil
}

// SkewMargin is how far apart the API server's clock and the coordinator's
// may be.
func (a *Allocator) SkewMargin() time.Duration {
	if a.Custody == nil {
		return custody.DefaultSkewMargin
	}
	return a.Custody.SkewMargin()
}

// machineHostname is the hostname a Machine's installations record: its
// name, or none when the installer could not write that name as a hostname.
func machineHostname(machine string) string {
	if !httpsboot.ValidHostname(machine) {
		return ""
	}
	return machine
}

// sameInstallation returns an existing installation only if it is the one
// this request would create: the same spec and the same incarnation labels,
// so one for another Device or Installation incarnation is a conflict. Each
// seal has a fresh salt, so of the sealed reference only its presence is
// compared.
func sameInstallation(want *ops.DeviceInstallation, bootstrap bool, existing *ops.DeviceInstallation) (*ops.DeviceInstallation, error) {
	if (existing.Spec.Bootstrap != nil) != bootstrap {
		return nil, fmt.Errorf("%w: %s exists with other bootstrap data", ErrConflict, want.Name)
	}
	mine, theirs := *want, *existing
	mine.Spec.Bootstrap, theirs.Spec.Bootstrap = nil, nil
	wantDigest, err := specDigest(&mine)
	if err != nil {
		return nil, err
	}
	gotDigest, err := specDigest(&theirs)
	if err != nil {
		return nil, err
	}
	if wantDigest != gotDigest {
		return nil, fmt.Errorf("%w: %s exists with other inputs", ErrConflict, want.Name)
	}
	for key, value := range want.Labels {
		if existing.Labels[key] != value {
			return nil, fmt.Errorf("%w: %s exists for another %s", ErrConflict, want.Name, key)
		}
	}
	return existing, nil
}

// installClaims and wipeClaims are each requester's boot address source,
// with the requester's own client. They are nil when the site's DHCP is not
// synchronized.
func (a *Allocator) installClaims() bootaddress.Source {
	return a.claims(a.Provider, "DeviceInstallation")
}

func (a *Allocator) wipeClaims() bootaddress.Source {
	return a.claims(a.Releaser, "DeviceWipe")
}

func (a *Allocator) claims(api client.Client, kind string) bootaddress.Source {
	if a.BootAddresses == nil {
		return nil
	}
	return a.BootAddresses.Requester(api, a.Namespace, kind)
}

// knownSource is one source a requester's claims may belong to. Implicit is
// IPAM's default claimer when no one configured it: a provider API without
// IPAM's kinds has no IPAM claims for it to release.
type knownSource struct {
	source   bootaddress.Source
	implicit bool
}

// releaseSources returns, by claim kind, every source whose claims a
// requester may still hold: the configured source, the previous ones, and
// IPAM's claimer, which is the default and so holds the claims made before a
// switch. Each is the requester's own. It is empty when the site's DHCP is
// not synchronized.
func (a *Allocator) releaseSources(api client.Client, kind string) []knownSource {
	if a.BootAddresses == nil {
		return nil
	}
	byKind := map[schema.GroupKind]knownSource{bootaddress.GVK.GroupKind(): {bootaddress.Claimer{}, true}}
	for _, previous := range a.PreviousBootAddresses {
		byKind[previous.ClaimKind()] = knownSource{previous, false}
	}
	byKind[a.BootAddresses.ClaimKind()] = knownSource{a.BootAddresses, false}
	kinds := make([]schema.GroupKind, 0, len(byKind))
	for claimKind := range byKind {
		kinds = append(kinds, claimKind)
	}
	sort.Slice(kinds, func(i, j int) bool { return kinds[i].String() < kinds[j].String() })
	sources := make([]knownSource, 0, len(kinds))
	for _, claimKind := range kinds {
		known := byKind[claimKind]
		sources = append(sources, knownSource{known.source.Requester(api, a.Namespace, kind), known.implicit})
	}
	return sources
}

// absentAPI reports whether an error means the API does not serve the kind.
// A failed or partial discovery is not absence: it may hide a real claim.
func absentAPI(err error) bool {
	return apiMeta.IsNoMatchError(err)
}

// claimRecord is where a requester records the boot claims it makes for its
// operations, so each release is verified from the record even after the claim
// and the operation are gone: an allocation's status, or, for a recovery's
// wipes, the recovery's.
type claimRecord interface {
	// owner is the allocation the claims are labelled with.
	owner() string
	// device is the Device the operations run on.
	device() string
	records() []fleetv1.BootClaimRecord
	// save stores records on the object as last read, and keeps the stored
	// object.
	save(ctx context.Context, records []fleetv1.BootClaimRecord) error
	// reread reads the stored object again.
	reread(ctx context.Context) error
	// owns reports whether the operation is the requester's own, so that only
	// its own claims are released through this record.
	owns(kind, operation string) bool
}

// allocationRecord records boot claims in the allocation's status, with the
// Metal provider's client.
type allocationRecord struct {
	a          *Allocator
	allocation *fleetv1.MachineAllocation
}

func (r allocationRecord) owner() string                      { return r.allocation.Name }
func (r allocationRecord) device() string                     { return r.allocation.Spec.DeviceRef.Name }
func (r allocationRecord) records() []fleetv1.BootClaimRecord { return r.allocation.Status.BootClaims }
func (r allocationRecord) owns(string, string) bool           { return true }

func (r allocationRecord) save(ctx context.Context, records []fleetv1.BootClaimRecord) error {
	r.allocation.Status.BootClaims = records
	return r.a.Provider.Status().Update(ctx, r.allocation)
}

func (r allocationRecord) reread(ctx context.Context) error {
	stored := &fleetv1.MachineAllocation{}
	if err := r.a.Provider.Get(ctx, client.ObjectKeyFromObject(r.allocation), stored); err != nil {
		return err
	}
	*r.allocation = *stored.DeepCopyObject().(*fleetv1.MachineAllocation)
	return nil
}

// recordBootClaim records, in the allocation's status, the boot claim the
// requester is about to make for an operation.
func (a *Allocator) recordBootClaim(ctx context.Context, allocation *fleetv1.MachineAllocation, source bootaddress.Source, kind, operation string) error {
	return a.recordClaim(ctx, allocationRecord{a, allocation}, source, kind, operation)
}

// recordClaim records the boot claim the requester is about to make for an
// operation, so its release is verified from the record even after the claim
// and the operation are gone. Only a source whose address can outlive its
// claim needs the record; IPAM's claims are verified from the claims that
// remain, as before.
func (a *Allocator) recordClaim(ctx context.Context, record claimRecord, source bootaddress.Source, kind, operation string) error {
	if _, ok := source.(bootaddress.Lingering); !ok {
		return nil
	}
	claimKind := source.ClaimKind()
	entry := fleetv1.BootClaimRecord{OperationKind: kind, Operation: operation,
		Claim: fleetv1.TypedReference{APIGroup: claimKind.Group, Kind: claimKind.Kind, Name: bootaddress.ClaimName(operation)}}
	records := record.records()
	if slices.Contains(records, entry) {
		return nil
	}
	// A full record fails closed: no entry is ever dropped or overwritten
	// before its release is verified.
	if len(records) >= MaxBootClaims {
		return fmt.Errorf("%w: %d recorded", ErrBootClaimsFull, len(records))
	}
	return record.save(ctx, append(slices.Clone(records), entry))
}

// recordedBootClaims returns the operations of one kind whose recorded boot
// claim is of the claim kind.
func recordedBootClaims(records []fleetv1.BootClaimRecord, kind string, claimKind schema.GroupKind) []string {
	var operations []string
	for _, record := range records {
		if record.OperationKind == kind && (schema.GroupKind{Group: record.Claim.APIGroup, Kind: record.Claim.Kind}) == claimKind {
			operations = append(operations, record.Operation)
		}
	}
	return operations
}

// bootNetwork records the operation's boot claim in the allocation's status,
// attaches the operation's boot NIC, then claims its boot address, before
// the operation exists. No address is claimed until the boot NIC is on the
// boot network. It returns nil when the site's DHCP is not synchronized.
func (a *Allocator) bootNetwork(ctx context.Context, source bootaddress.Source, allocation *fleetv1.MachineAllocation, kind, operation string) (*ops.BootNetworkInput, error) {
	return a.claimBootNetwork(ctx, source, allocationRecord{a, allocation}, allocation, kind, operation)
}

// claimBootNetwork is bootNetwork with the record the claim is kept in. view
// is the allocation the operation's authority names, as the boot NIC's
// source reads it: its name, Device, boot interface and Device incarnation.
func (a *Allocator) claimBootNetwork(ctx context.Context, source bootaddress.Source, record claimRecord, view *fleetv1.MachineAllocation, kind, operation string) (*ops.BootNetworkInput, error) {
	if source == nil {
		return nil, nil
	}
	if _, moves := source.(attaches); moves {
		if err := a.mayAttach(ctx, view, kind, operation); err != nil {
			return nil, err
		}
	}
	if err := a.recordClaim(ctx, record, source, kind, operation); err != nil {
		return nil, err
	}
	if err := source.Attach(ctx, view, operation); err != nil {
		return nil, err
	}
	// A release pass may have found no claim and cleared the record while
	// the claim was being made, so the record is written again from the
	// stored object before any address is handed out.
	if _, ok := source.(bootaddress.Lingering); ok {
		if err := record.reread(ctx); err != nil {
			return nil, err
		}
		if err := a.recordClaim(ctx, record, source, kind, operation); err != nil {
			return nil, err
		}
	}
	return source.Claim(ctx, view.Name, operation)
}

// ErrBootNICBusy means custody does not yet let this operation move the
// Device's boot NIC: another holder has the Device, or another operation is
// running on it. The requester tries again later.
var ErrBootNICBusy = errors.New("allocation: the boot NIC waits until custody can admit this operation")

// mayAttach lets a source that moves the boot NIC move it only for an
// operation custody can admit next: while custody holds the Device for this
// allocation and runs no other operation. Otherwise the port could leave
// the customer's networks, or join the boot network, while another
// operation or holder owns the server.
func (a *Allocator) mayAttach(ctx context.Context, allocation *fleetv1.MachineAllocation, kind, operation string) error {
	state := &ops.DeviceCustody{}
	if err := a.Provider.Get(ctx, client.ObjectKey{Namespace: a.Namespace, Name: allocation.Spec.DeviceRef.Name}, state); err != nil {
		return err
	}
	holder := state.Spec.Holder
	if holder.AllocationRef == nil || holder.AllocationRef.Name != allocation.Name || state.Labels[ops.LabelDeviceUID] != allocation.Labels[fleetv1.LabelDeviceUID] {
		return fmt.Errorf("%w: custody does not hold the Device for allocation %s", ErrBootNICBusy, allocation.Name)
	}
	if active := state.Spec.ActiveOperation; active != nil && (active.Kind != kind || active.Name != operation) {
		return fmt.Errorf("%w: %s %s is running", ErrBootNICBusy, active.Kind, active.Name)
	}
	return nil
}

func (a *Allocator) envelope(allocation *fleetv1.MachineAllocation, creator ops.Creator) ops.OperationEnvelope {
	return ops.OperationEnvelope{
		Creator:   creator,
		DeviceRef: ops.DeviceReference{Name: allocation.Spec.DeviceRef.Name},
		Authority: ops.Authority{AllocationRef: &ops.LocalReference{Name: allocation.Name}},
	}
}

// operationLabels carries the allocation's Device incarnation onto an
// operation, where admission compares it with the Device.
func operationLabels(allocation *fleetv1.MachineAllocation) map[string]string {
	return map[string]string{ops.LabelDeviceUID: allocation.Labels[fleetv1.LabelDeviceUID]}
}

// createOnce creates an operation, or reads the existing one and requires it
// to carry the same spec and the same incarnation labels, so an operation for
// a same-name Device or Installation is never taken for this one.
func (a *Allocator) createOnce(ctx context.Context, api client.Client, operation ops.Operation, existing ops.Operation) error {
	if err := api.Create(ctx, operation); err == nil || !apierrors.IsAlreadyExists(err) {
		return err
	}
	if err := api.Get(ctx, client.ObjectKeyFromObject(operation), existing); err != nil {
		return err
	}
	return matchExisting(operation, existing)
}

// matchExisting accepts an existing operation only when it has the same spec
// and was made for the same incarnations, then copies it into operation.
func matchExisting(operation ops.Operation, existing ops.Operation) error {
	want, err := specDigest(operation)
	if err != nil {
		return err
	}
	got, err := specDigest(existing)
	if err != nil {
		return err
	}
	if want != got {
		return fmt.Errorf("%w: %s exists with other inputs", ErrConflict, operation.GetName())
	}
	for key, value := range operation.GetLabels() {
		if existing.GetLabels()[key] != value {
			return fmt.Errorf("%w: %s exists for another %s", ErrConflict, operation.GetName(), key)
		}
	}
	data, err := json.Marshal(existing)
	if err != nil {
		return err
	}
	return json.Unmarshal(data, operation)
}

func specDigest(operation ops.Operation) (string, error) {
	var object struct {
		Spec json.RawMessage `json:"spec"`
	}
	data, err := json.Marshal(operation)
	if err != nil {
		return "", err
	}
	if err := json.Unmarshal(data, &object); err != nil {
		return "", err
	}
	sum := sha256.Sum256(object.Spec)
	return hex.EncodeToString(sum[:]), nil
}

// pinCleaning copies the capacity's CleaningPolicy for the allocation to
// keep. A policy that is missing or invalid refuses the allocation.
func (a *Allocator) pinCleaning(ctx context.Context, capacity *fleetv1.MachineCapacity) (ops.PinnedCleaningPolicy, error) {
	name := capacity.Spec.CleaningPolicyRef.Name
	if name == "" {
		return ops.PinnedCleaningPolicy{}, fmt.Errorf("%w: capacity %s names no cleaning policy", ErrCleaningUncovered, capacity.Name)
	}
	policy := &ops.CleaningPolicy{}
	if err := a.Provider.Get(ctx, client.ObjectKey{Namespace: capacity.Namespace, Name: name}, policy); err != nil {
		if apierrors.IsNotFound(err) {
			return ops.PinnedCleaningPolicy{}, fmt.Errorf("%w: cleaning policy %s does not exist", ErrCleaningUncovered, name)
		}
		return ops.PinnedCleaningPolicy{}, err
	}
	if err := cleaning.Validate(policy.Spec); err != nil {
		return ops.PinnedCleaningPolicy{}, fmt.Errorf("%w: cleaning policy %s: %v", ErrCleaningUncovered, name, err)
	}
	digest, err := cleaning.Digest(policy.Spec)
	if err != nil {
		return ops.PinnedCleaningPolicy{}, err
	}
	return ops.PinnedCleaningPolicy{CleaningPolicyReference: ops.CleaningPolicyReference{Name: policy.Name, Generation: policy.Generation, Digest: digest}, Spec: policy.Spec}, nil
}

// ResolvedImage is the image an Installation reports for its operation: the
// name and digest the operation installs, and the label and build date
// recorded on it when it was created. An operation created before Fleet
// recorded them, or for an image without them, reports neither. A value the
// Installation's schema would refuse is left out, so it cannot block every
// later status write.
func ResolvedImage(operation *ops.DeviceInstallation) *fleetv1.ResolvedImage {
	resolved := &fleetv1.ResolvedImage{Name: operation.Spec.Image.Name, Digest: operation.Spec.Image.Digest}
	if name := operation.Annotations[ops.AnnotationImageDisplayName]; catalog.ValidDisplayName(name) {
		resolved.DisplayName = name
	}
	if date := operation.Annotations[ops.AnnotationImageBuildDate]; catalog.ValidBuildDate(date) {
		resolved.BuildDate = date
	}
	return resolved
}
