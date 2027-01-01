// Package capacity derives MachineCapacity status from evidence: the
// Device's latest commissioning and current plan, discovery, custody, the
// cleaning policy, and duplicate identities. The Projector is the only
// writer of a capacity's Prepared, Healthy, Available and Delivered
// conditions and its hardware. The allocator calls Evaluate on live inputs
// and never reads the conditions, so editing status cannot make a server
// allocatable. Delivered is staff information derived from the slot's
// DeviceClaim and the Devices recorded at it; nothing allocates from it.
package capacity

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/cleaning"
	"go.datum.net/fleet/internal/custody"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

// capacitiesWithoutSlot counts the stored MachineCapacities that predate the
// slot model, as of the last projection pass. Fleet never sells them.
var capacitiesWithoutSlot = prometheus.NewGauge(prometheus.GaugeOpts{
	Name: "fleet_machinecapacity_without_slot",
	Help: "MachineCapacity objects that name no DeviceClaim, as of the last projection pass.",
})

func init() { metrics.Registry.MustRegister(capacitiesWithoutSlot) }

// RegisteredDeviceUID is the annotation in which registration records the
// Device incarnation a registered capacity was created for. Registration
// admission keeps it unchanged.
const RegisteredDeviceUID = "fleet.datumapis.com/registration-device-uid"

// RegisteredFor reports whether registered capacity was created for this
// Device incarnation. Capacity that registration did not create records
// none.
func RegisteredFor(capacity *metal.MachineCapacity, device *inventory.Device) bool {
	registered, ok := capacity.Annotations[RegisteredDeviceUID]
	return !ok || registered == string(device.UID)
}

// ErrUnresolved is what a CleaningResolver returns for a name that does not
// resolve. Any other error means the owner could not be reached.
var ErrUnresolved = errors.New("the cleaning policy does not resolve")

// CleaningResolver maps a cleaning policy name in the provider project to its
// current digest. The cleaning policy owner provides it.
type CleaningResolver func(ctx context.Context, name string) (string, error)

func Policies(reader client.Reader, namespace string) CleaningResolver {
	return func(ctx context.Context, name string) (string, error) {
		if name == "" {
			return "", ErrUnresolved
		}
		policy := &ops.CleaningPolicy{}
		if err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, policy); err != nil {
			if apierrors.IsNotFound(err) {
				return "", ErrUnresolved
			}
			return "", err
		}
		if err := cleaning.Validate(policy.Spec); err != nil {
			return "", fmt.Errorf("%w: %v", ErrUnresolved, err)
		}
		return cleaning.Digest(policy.Spec)
	}
}

// Unresolved is the resolver to use until the cleaning policy owner provides
// one: no name resolves, so no capacity is Available.
func Unresolved(context.Context, string) (string, error) { return "", ErrUnresolved }

// Fixed resolves exactly the given names to their digests. Test modes use it.
func Fixed(digests map[string]string) CleaningResolver {
	return func(_ context.Context, name string) (string, error) {
		if digest, ok := digests[name]; ok && name != "" {
			return digest, nil
		}
		return "", ErrUnresolved
	}
}

// Projector derives and writes capacity status.
type Projector struct {
	// slotless is the capacity without a slot that the last pass logged.
	// Only ProjectAll writes it, and one loop calls ProjectAll.
	slotless string
	// Reader reads the provider project. It must read the stored state.
	Reader client.Reader
	// Writer writes capacity status with the projector's identity. Evaluate
	// does not need it.
	Writer    client.Client
	Namespace string
	Cleaning  CleaningResolver
	// DiscoveryMaxAge bounds how old discovery may be. It defaults to the
	// coordinator's default.
	DiscoveryMaxAge time.Duration
	// PhysicalHTTPS is the allocator's setting of that name: capacity with an
	// install target is given only to customers who install on it, and a used
	// server only after a verified wipe. Set it on the projector that writes
	// status. The allocator checks the wipe itself and says why it refuses.
	PhysicalHTTPS bool
	// Sites is what the sites serving each Device report, and AllocationOnly
	// the allocator's setting of that name. Capacity whose release would wipe
	// the server is not Available while a site serving it does not report
	// that it runs release wipes. Nil Sites decides nothing.
	Sites          custody.Sites
	AllocationOnly func(device string) bool
	Now            func() time.Time
	// EarlierRuns reads the operations that may still run on a server under
	// another record of it. The coordinator provides it, because the projector's
	// own identity may not read operations. Nil withholds nothing for them, and
	// custody then still refuses the claim. A failed read leaves the capacity it
	// decides Unknown, never Available.
	EarlierRuns func(context.Context) (*custody.EarlierRuns, error)
}

func (p *Projector) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

// Evaluate derives the capacity's projection from live inputs.
func (p *Projector) Evaluate(ctx context.Context, capacity *metal.MachineCapacity) (custody.CapacityProjection, error) {
	in, err := p.inputs(ctx, capacity)
	if err != nil {
		return custody.CapacityProjection{}, err
	}
	return custody.ProjectCapacity(in), nil
}

func (p *Projector) inputs(ctx context.Context, capacity *metal.MachineCapacity) (custody.CapacityInputs, error) {
	in := custody.CapacityInputs{Generation: capacity.Generation, AllocationPolicyEnabled: capacity.Spec.AllocationPolicy == "Enabled" && capacity.DeletionTimestamp.IsZero()}
	resolve := p.Cleaning
	if resolve == nil {
		resolve = Unresolved
	}
	if _, err := resolve(ctx, capacity.Spec.CleaningPolicyRef.Name); err == nil {
		in.Cleaning = custody.CleaningResolved
	} else if errors.Is(err, ErrUnresolved) {
		in.Cleaning = custody.CleaningUnresolved
	} else {
		in.Cleaning = custody.CleaningUnknown
	}
	if !capacity.Spec.HasSlot() {
		// Capacity that predates the slot model is never supply, whatever
		// device it still names.
		in.NoDevice = true
		return in, nil
	}
	if !capacity.Spec.HasDevice() {
		// Planned capacity is not a real machine: no Device is read.
		in.NoDevice = true
		return in, nil
	}
	device := &inventory.Device{}
	if err := p.Reader.Get(ctx, client.ObjectKey{Namespace: capacity.Namespace, Name: capacity.Spec.DeviceName()}, device); apierrors.IsNotFound(err) {
		return in, nil
	} else if err != nil {
		return in, err
	}
	if !RegisteredFor(capacity, device) {
		// A Device recreated under the name inherits nothing from capacity
		// registered for the old incarnation.
		in.DeviceReplaced = true
		return in, nil
	}
	if inventory.CapacityBackingError(device) != nil {
		// A server without a hardware ID never backs capacity (#131), so
		// nothing else about it is read.
		in.DeviceUnidentified = true
		return in, nil
	}
	in.DeviceActive = inventory.LifecycleOf(device) == inventory.DeviceActive && device.DeletionTimestamp.IsZero()
	in.ExternalWorkload = inventory.RunsExternalWorkload(device)
	state := &ops.DeviceCustody{}
	if err := p.Reader.Get(ctx, client.ObjectKeyFromObject(device), state); err == nil {
		if state.Labels[ops.LabelDeviceUID] == string(device.UID) && !custody.Ending(state) {
			in.Custody = &state.Spec
		}
	} else if !apierrors.IsNotFound(err) {
		return in, err
	}
	var err error
	if err = p.qualification(ctx, device, &in); err != nil {
		return in, err
	}
	if in.Duplicate, err = Duplicate(ctx, p.Reader, device); err != nil {
		return in, err
	}
	if !in.AllocationsUnreadable {
		if in.Occupant, err = custody.Occupant(ctx, p.Reader, device); err != nil {
			return in, err
		}
	}
	if p.EarlierRuns != nil && in.Custody != nil && in.Custody.Holder.Type == ops.HolderNone && in.Custody.ActiveOperation == nil {
		runs, err := p.EarlierRuns(ctx)
		if err != nil {
			in.EarlierRunsUnknown = true
		} else if earlier := runs.For(device, p.now()); earlier != nil {
			in.EarlierRun = earlier.String()
		}
	}
	in.InstallsNeedWipe = p.PhysicalHTTPS && capacity.Spec.HTTPSInstall != nil
	// Every release but an allocation-only one wipes the server, and an
	// adopted server is never allocation-only.
	allocationOnly := (p.PhysicalHTTPS && capacity.Spec.HTTPSInstall == nil) || (p.AllocationOnly != nil && p.AllocationOnly(device.Name))
	if capacity.Spec.Adoption != nil || !allocationOnly {
		// A site that cannot be read leaves Available Unknown, never True.
		capabilities, err := custody.ReleaseWipeCapabilities(ctx, p.Sites, device)
		switch {
		case errors.Is(err, custody.ErrNoReleaseWipe):
			in.NoReleaseWipe = true
		case err != nil:
			in.ReleaseWipeUnknown = true
		case len(capabilities) > 0:
			drives, planned, err := p.bindPlan(ctx, capacity, device)
			switch {
			case err != nil:
				in.ReleaseWipeUnknown = true
			case planned:
				var refused *custody.NotErasable
				if errors.As(custody.ErasableBy(capabilities, drives), &refused) {
					in.DrivesNotErasable = refused.Why
				}
			}
		}
	}
	return in, nil
}

// qualification fills the inputs that decide Prepared and Healthy: the
// Device's identity, discovery, current plan, latest commissioning and
// adoption. It reads only lists. The commissioning plan guard calls it too.
func (p *Projector) qualification(ctx context.Context, device *inventory.Device, in *custody.CapacityInputs) error {
	in.DeviceUID = string(device.UID)
	in.DeviceSerial, in.DeviceSystemUUID = device.Spec.Identity.Serial, device.Spec.Identity.SystemUUID
	maxAge := p.DiscoveryMaxAge
	if maxAge <= 0 {
		maxAge = custody.DefaultDiscoveryMaxAge
	}
	in.Discovery.Current = custody.DiscoveryCurrent(device, p.now(), maxAge)
	if discovery := device.Status.Discovery; discovery != nil && discovery.TLS != nil {
		in.Discovery.KeyDigest = discovery.TLS.PublicKeySHA256
	}
	plan, reason, err := custody.CurrentPlan(ctx, p.Reader, device)
	if plan == nil && reason == "" && err != nil {
		return err
	}
	in.CurrentPlan = custody.CurrentPlanInput{Plan: plan, Reason: reason}
	if plan != nil {
		reference, err := custody.PlanReferenceOf(plan)
		if err != nil {
			return err
		}
		in.CurrentPlan.Reference = custody.ExecutionReference(reference, plan)
	}
	if in.Commissioning, err = latestCommissioning(ctx, p.Reader, device); err != nil {
		return err
	}
	if in.AdoptedAt, err = adoptedAt(ctx, p.Reader, device); apierrors.IsForbidden(err) {
		// Whether an allocation adopted the server is unknown, and an
		// adopted server must not re-pool on an older commissioning, so
		// no capacity is Prepared until the role grants the read. The
		// other conditions and the status still write.
		in.AdoptedAt, in.AllocationsUnreadable = nil, true
	} else if err != nil {
		return err
	}
	return nil
}

// bindPlan is the plan the server's release would hold were it bound now,
// under its capacity's cleaning policy. It reports false, with no error, when
// the policy does not resolve or does not cover the server: the allocator
// refuses those for that reason, not for what the site erases.
func (p *Projector) bindPlan(ctx context.Context, capacity *metal.MachineCapacity, device *inventory.Device) ([]ops.PlannedDrive, bool, error) {
	name := capacity.Spec.CleaningPolicyRef.Name
	if name == "" {
		return nil, false, nil
	}
	policy := &ops.CleaningPolicy{}
	if err := p.Reader.Get(ctx, client.ObjectKey{Namespace: capacity.Namespace, Name: name}, policy); apierrors.IsNotFound(err) {
		return nil, false, nil
	} else if err != nil {
		return nil, false, err
	}
	if cleaning.Validate(policy.Spec) != nil {
		return nil, false, nil
	}
	drives, err := cleaning.BindPlan(policy.Spec, cleaning.StorageOf(device))
	if err != nil {
		return nil, false, nil
	}
	return drives, true, nil
}

// adoptedAt returns when the latest allocation that adopted this Device
// incarnation was created, in any phase, or nil when none did. A released
// allocation keeps its record, so the server stays un-Prepared after its
// release until a commissioning passes. That record is the evidence: it must
// not be deleted while the server is not commissioned again.
//
// The time is the API server's clock at creation, and the commissioning's
// FinishedAt is the coordinator's clock, so the comparison assumes the two
// agree to within the one-second precision both carry. A commissioning
// cannot run while the server is adopted, since custody admits no staff
// operation then, so skew can only matter for a run that was in flight when
// the adoption began. A custody fence would order them without clocks, but
// binding takes custody without raising the fence, so there is none to compare.
func adoptedAt(ctx context.Context, reader client.Reader, device *inventory.Device) (*time.Time, error) {
	var allocations metal.MachineAllocationList
	if err := reader.List(ctx, &allocations, client.InNamespace(device.Namespace)); err != nil {
		return nil, err
	}
	var latest *time.Time
	for index := range allocations.Items {
		allocation := &allocations.Items[index]
		if !allocation.Spec.Adopted() || allocation.Spec.DeviceRef.Name != device.Name || allocation.Labels[metal.LabelDeviceUID] != string(device.UID) {
			continue
		}
		if created := allocation.CreationTimestamp.Time; latest == nil || created.After(*latest) {
			latest = &created
		}
	}
	return latest, nil
}

// latestCommissioning returns the Device's latest finished commissioning:
// a success with its evidence, or the reason an admitted one ended Failed.
func latestCommissioning(ctx context.Context, reader client.Reader, device *inventory.Device) (*custody.LatestCommissioning, error) {
	var list ops.DeviceCommissioningList
	if err := reader.List(ctx, &list, client.InNamespace(device.Namespace)); err != nil {
		return nil, err
	}
	var operations []ops.Operation
	for index := range list.Items {
		if list.Items[index].Spec.DeviceRef.Name == device.Name && list.Items[index].Labels[ops.LabelDeviceUID] == string(device.UID) {
			operations = append(operations, &list.Items[index])
		}
	}
	latest, ok := custody.LatestFinished(operations)[custody.DeviceIncarnation{Name: device.Name, UID: string(device.UID)}]
	if !ok {
		return nil, nil
	}
	status := latest.OperationStatus()
	if status.Phase == ops.PhaseFailed {
		reason := status.Reason
		if reason == "" {
			reason = string(ops.PhaseFailed)
		}
		return &custody.LatestCommissioning{DeviceUID: latest.GetLabels()[ops.LabelDeviceUID], FinishedAt: status.FinishedAt.Time, Failed: reason}, nil
	}
	if status.Evidence == nil {
		return nil, nil
	}
	var evidence ops.CommissioningEvidence
	if err := json.Unmarshal(status.Evidence.Raw, &evidence); err != nil {
		return nil, nil
	}
	return &custody.LatestCommissioning{DeviceUID: latest.GetLabels()[ops.LabelDeviceUID], FinishedAt: status.FinishedAt.Time, Evidence: evidence}, nil
}

// Duplicate reports whether another Device in the provider project, in any
// namespace, shares one of the Device's identity aliases. Retired Devices
// count until they are deleted. Registration admission checks the other
// provider projects when capacity is registered and enabled.
func Duplicate(ctx context.Context, reader client.Reader, device *inventory.Device) (bool, error) {
	var devices inventory.DeviceList
	if err := reader.List(ctx, &devices); err != nil {
		return false, err
	}
	aliases := inventory.Aliases(device)
	for index := range devices.Items {
		other := &devices.Items[index]
		if other.UID == device.UID {
			continue
		}
		for _, alias := range inventory.Aliases(other) {
			if slices.Contains(aliases, alias) {
				return true, nil
			}
		}
	}
	return false, nil
}

// Project writes the capacity's projected status if it changed. Only the
// projector's identity may write the status of registered capacity. A
// delivery that cannot be read is written Unknown, and the read error is
// returned after the write.
func (p *Projector) Project(ctx context.Context, capacity *metal.MachineCapacity) (bool, error) {
	projection, err := p.Evaluate(ctx, capacity)
	if err != nil {
		return false, err
	}
	delivered, unread := p.Delivery(ctx, capacity)
	next := capacity.DeepCopyObject().(*metal.MachineCapacity)
	for _, condition := range append(projection.Conditions, delivered) {
		apiMeta.SetStatusCondition(&next.Status.Conditions, condition)
	}
	next.Status.Hardware = hardware(projection.Hardware)
	if apiequality.Semantic.DeepEqual(next.Status, capacity.Status) {
		return false, unread
	}
	if err := p.Writer.Status().Update(ctx, next); err != nil {
		if !capacity.Spec.HasSlot() && apierrors.IsInvalid(err) {
			// The stored object no longer satisfies the schema, so the API
			// server refuses any write to it. It is logged and counted, not
			// retried as a failure.
			return false, unread
		}
		return false, errors.Join(err, unread)
	}
	return true, unread
}

// ProjectAll projects every capacity in the namespace, reading each list
// the evaluation needs once for the whole pass.
func (p *Projector) ProjectAll(ctx context.Context) error {
	var capacities metal.MachineCapacityList
	if err := p.Reader.List(ctx, &capacities, client.InNamespace(p.Namespace)); err != nil {
		return err
	}
	pass := p.Snapshot()
	var failed, unread error
	if read := pass.EarlierRuns; read != nil {
		pass.EarlierRuns = func(ctx context.Context) (*custody.EarlierRuns, error) {
			runs, err := read(ctx)
			if err != nil {
				unread = fmt.Errorf("the operations that may still run could not be read: %w", err)
			}
			return runs, err
		}
	}
	var slotless []string
	for index := range capacities.Items {
		if !capacities.Items[index].Spec.HasSlot() {
			slotless = append(slotless, capacities.Items[index].Name)
		}
	}
	capacitiesWithoutSlot.Set(float64(len(slotless)))
	// Logged when the set changes, not on every pass.
	if joined := strings.Join(slotless, ","); joined != p.slotless {
		p.slotless = joined
		if len(slotless) > 0 {
			log.FromContext(ctx).Error(nil, "MachineCapacity predates the slot model and is never sold; delete it and register the server again", "namespace", p.Namespace, "capacities", slotless)
		}
	}
	for index := range capacities.Items {
		if _, err := pass.Project(ctx, &capacities.Items[index]); err != nil && !apierrors.IsConflict(err) {
			failed = errors.Join(failed, fmt.Errorf("%s: %w", capacities.Items[index].Name, err))
		}
	}
	return errors.Join(failed, unread)
}

// hardware converts inspected hardware to the MachineCapacity shape.
func hardware(in *ops.InspectedHardware) metal.Hardware {
	if in == nil {
		return metal.Hardware{}
	}
	out := metal.Hardware{CPU: metal.HardwareCPU{Architecture: in.CPU.Architecture, Model: in.CPU.Model, Sockets: in.CPU.Sockets, Cores: in.CPU.Cores}, Memory: metal.HardwareMemory{Capacity: in.Memory}}
	if in.BootMode != "" {
		out.Firmware = &metal.HardwareFirmware{BootMode: in.BootMode}
	}
	for _, disk := range in.Disks {
		out.Disks = append(out.Disks, metal.HardwareDisk{Name: disk.Name, Capacity: disk.Capacity, Media: disk.Media, Interface: disk.Interface})
	}
	for _, nic := range in.Interfaces {
		out.Interfaces = append(out.Interfaces, metal.HardwareInterface{Name: nic.Name, Type: nic.Type, Speed: nic.Speed})
	}
	return out
}

// Hardware is the capacity hardware a projection carries.
func Hardware(projection custody.CapacityProjection) metal.Hardware {
	return hardware(projection.Hardware)
}

// Offer reports whether the capacity may be offered now, from live inputs,
// and the hardware its latest passed commissioning inspected. It never reads
// the capacity's conditions.
func (p *Projector) Offer(ctx context.Context, capacity *metal.MachineCapacity) (bool, metal.Hardware, error) {
	projection, err := p.Evaluate(ctx, capacity)
	if err != nil {
		return false, metal.Hardware{}, err
	}
	if available := apiMeta.FindStatusCondition(projection.Conditions, custody.ConditionAvailable); available != nil && available.Reason == "CleaningPolicyUnresolved" {
		return false, metal.Hardware{}, fmt.Errorf("%w: %s", ErrUnresolved, capacity.Spec.CleaningPolicyRef.Name)
	}
	if available := apiMeta.FindStatusCondition(projection.Conditions, custody.ConditionAvailable); available != nil && available.Reason == custody.ReasonEarlierWorkUnknown {
		return false, metal.Hardware{}, errors.New(available.Message)
	}
	return projection.Available(), hardware(projection.Hardware), nil
}

// Pass returns an Offer for one allocation pass over many capacities. It
// reads each list the evaluation needs once and reuses it for every
// capacity of the pass.
func (p *Projector) Pass() func(context.Context, *metal.MachineCapacity) (bool, metal.Hardware, error) {
	return p.Snapshot().Offer
}

// Snapshot returns a projector for one pass over many capacities. It reads
// each list, the provider project's Devices, plans and
// commissionings, once and reuses it for the rest of the pass, so a pass
// costs a few lists rather than a few per capacity. Gets still read through.
// Use it for one pass only: it never sees a change made after its first
// read of a list.
func (p *Projector) Snapshot() *Projector {
	q := *p
	q.Reader = &snapshot{Reader: p.Reader, lists: map[string]client.ObjectList{}}
	if p.EarlierRuns != nil {
		var once sync.Once
		var runs *custody.EarlierRuns
		var err error
		q.EarlierRuns = func(ctx context.Context) (*custody.EarlierRuns, error) {
			once.Do(func() { runs, err = p.EarlierRuns(ctx) })
			return runs, err
		}
	}
	return &q
}

// snapshot is a reader that lists each kind, namespace and selector once.
type snapshot struct {
	client.Reader
	mu    sync.Mutex
	lists map[string]client.ObjectList
}

func (s *snapshot) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	options := (&client.ListOptions{}).ApplyOptions(opts)
	key := fmt.Sprintf("%T|%s|%v|%v|%d|%s", list, options.Namespace, options.LabelSelector, options.FieldSelector, options.Limit, options.Continue)
	s.mu.Lock()
	defer s.mu.Unlock()
	if cached, ok := s.lists[key]; ok {
		reflect.ValueOf(list).Elem().Set(reflect.ValueOf(cached.DeepCopyObject()).Elem())
		return nil
	}
	if err := s.Reader.List(ctx, list, opts...); err != nil {
		return err
	}
	s.lists[key] = list.DeepCopyObject().(client.ObjectList)
	return nil
}
