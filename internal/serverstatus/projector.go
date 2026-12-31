package serverstatus

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/cleaning"
	"go.datum.net/fleet/internal/custody"
	apiequality "k8s.io/apimachinery/pkg/api/equality"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apimeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
)

// ManagedByLabel marks every ServerStatus the projector writes. The projector
// deletes only labelled summaries.
const (
	ManagedByLabel = "app.kubernetes.io/managed-by"
	ManagedByValue = "fleet-server-status-projector"
)

// strandedStates maps the reasons that can keep a server out of use to their
// labels on the gauge. A server can be in more than one state.
var strandedStates = map[string]string{
	custody.ReasonWipeFailed:        "wipe_failed",
	custody.ReasonWipeUnproven:      "wipe_unproven",
	custody.ReasonNoWipeMethod:      "no_wipe_method",
	custody.ReasonDriveMissing:      "drive_missing",
	custody.ReasonDriveUncovered:    "drive_uncovered",
	custody.ReasonNoDriveToWipe:     "no_drive_to_wipe",
	custody.ReasonCustodyLost:       "custody_lost",
	custody.ReasonDeviceRecreated:   "device_recreated",
	custody.ReasonReleaseUnproven:   "release_unproven",
	reasonHolderEnded:               "holder_ended",
	reasonNotACustomer:              "not_a_customer",
	reasonRecovering:                "recovering",
	reasonRecoveryFailed:            "recovery_failed",
	"WipeProofEnded":                "wipe_proof_ended",
	"WipeRequired":                  "wipe_required",
	custody.ReasonNoReleaseWipe:     "no_release_wipe",
	custody.ReasonDrivesNotErasable: "drives_not_erasable",
}

var (
	stranded = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "fleet_stranded_servers",
		Help: "Servers in a state that can keep them out of use, by state, as of the last complete status pass. Some states clear by themselves, so alert on one that lasts.",
	}, []string{"state"})
	lastPass = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "fleet_server_status_last_pass_timestamp_seconds",
		Help: "Unix time of the last status pass that read every server; 0 if there was none.",
	})
)

func init() { metrics.Registry.MustRegister(stranded, lastPass) }

// count sets the gauge from the reasons of every server in one pass.
func count(reasons map[string]int, at time.Time) {
	for reason, state := range strandedStates {
		stranded.WithLabelValues(state).Set(float64(reasons[reason]))
	}
	lastPass.Set(float64(at.Unix()))
}

// Reservations says which consumer each server is reserved for. Today it is
// read from MachineCapacity.spec.reservedFor (CapacityReservations). When
// MachineAssignment (fleet#313) lands, an implementation that lists
// assignments replaces it, and Derive does not change.
type Reservations interface {
	// Reservations returns the reservation of each server in the namespace,
	// by MachineCapacity name. The capacities are the namespace's, already
	// read.
	Reservations(ctx context.Context, namespace string, capacities []metal.MachineCapacity) (map[string]Reservation, error)
}

// CapacityReservations reads reservations from MachineCapacity.spec.reservedFor.
type CapacityReservations struct{}

func (CapacityReservations) Reservations(_ context.Context, _ string, capacities []metal.MachineCapacity) (map[string]Reservation, error) {
	out := map[string]Reservation{}
	for _, c := range capacities {
		if c.Spec.ReservedFor != nil && c.Spec.ReservedFor.Name != "" {
			out[c.Name] = Reservation{Consumer: *c.Spec.ReservedFor, Source: "MachineCapacity"}
		}
	}
	return out, nil
}

// Customers returns the projects that are customers now, by name, or an error
// while that is not known.
type Customers func(ctx context.Context) (map[string]bool, error)

// Projector writes one ServerStatus per server in its namespace. A server is
// a Device for which inventory.IsServer holds (its own function, else its
// DeviceType's class), a Device a MachineCapacity names, or the Device name a
// MachineCapacity references when that Device is missing. Planned capacity,
// with no Device, and Devices that are not servers get no ServerStatus.
type Projector struct {
	// Reader reads the provider project; Writer writes ServerStatus with
	// the projector's identity.
	Reader client.Reader
	Writer client.Client
	// Namespace is the Device namespace.
	Namespace string
	// Reservations defaults to CapacityReservations.
	Reservations Reservations
	// Customers is nil when the manager serves a fixed set of projects, which
	// says nothing about the others.
	Customers Customers
	// BurnInDigest asks the site serving a Device for the digest of the
	// burn-in image it serves. Nil reports none.
	BurnInDigest func(ctx context.Context, device *inventory.Device) (string, error)
	// DiscoveryMaxAge defaults to the coordinator's default.
	DiscoveryMaxAge time.Duration
	Now             func() time.Time

	departures departures
	burnIns    map[types.UID]burnInRead
}

// burnInRead is what a Device's site last said about its burn-in image.
type burnInRead struct {
	digest string
	at     time.Time
}

// burnInDigest asks the Device's site at most once in burnInKept, because a
// pass runs every second. Not knowing the digest costs one field of a summary,
// so a failed read fails nothing: it keeps the last answer. A plan that pins
// an outdated digest runs that older image while the endpoint still holds it.
// Once it does not, the run is refused when its window opens, which can be
// after the worker prepared the server's firmware. One pass at a time uses it.
func (p *Projector) burnInDigest(ctx context.Context, device *inventory.Device) string {
	if p.BurnInDigest == nil {
		return ""
	}
	last, known := p.burnIns[device.UID]
	if known && p.now().Sub(last.at) < burnInKept {
		return last.digest
	}
	if digest, err := p.BurnInDigest(ctx, device); err == nil {
		last.digest = digest
	}
	last.at = p.now()
	if p.burnIns == nil {
		p.burnIns = map[types.UID]burnInRead{}
	}
	p.burnIns[device.UID] = last
	return last.digest
}

// burnInKept is how long a site's answer about its burn-in image counts.
const burnInKept = time.Minute

// customersKept is how long the last good reads of the customers count while
// no new one succeeds.
const customersKept = 10 * time.Minute

// departures counts, for each project that holds a server, the good reads of the
// customers in a row that did not name it. One pass at a time uses it.
type departures struct {
	missed map[string]int
	at     time.Time
}

// read takes the result of one read and returns the projects that are gone: the
// last two good reads did not name them. A failed read adds nobody, so a
// project that became a customer since the last good one is not gone.
func (d *departures) read(customers map[string]bool, err error, allocations []metal.MachineAllocation, now time.Time) map[string]bool {
	if err == nil {
		missed := map[string]int{}
		for index := range allocations {
			phase, project := allocations[index].Status.Phase, allocations[index].Spec.ConsumerRef.Name
			if (phase == metal.AllocationActive || phase == metal.AllocationReleasing) && !customers[project] {
				missed[project] = d.missed[project] + 1
			}
		}
		d.missed, d.at = missed, now
	} else if now.Sub(d.at) >= customersKept {
		d.missed = nil
	}
	gone := map[string]bool{}
	for project, reads := range d.missed {
		gone[project] = reads > 1
	}
	return gone
}

func (p *Projector) now() time.Time {
	if p.Now != nil {
		return p.Now()
	}
	return time.Now()
}

// Inputs reads the inputs of every server in the namespace, each list once.
// A list that cannot be read fails the whole pass: a summary is never
// derived from a partial read.
func (p *Projector) Inputs(ctx context.Context) ([]Inputs, error) {
	var devices inventory.DeviceList
	if err := p.Reader.List(ctx, &devices); err != nil {
		return nil, fmt.Errorf("list Devices: %w", err)
	}
	var deviceTypes inventory.DeviceTypeList
	if err := p.Reader.List(ctx, &deviceTypes, client.InNamespace(p.Namespace)); err != nil {
		return nil, fmt.Errorf("list DeviceTypes: %w", err)
	}
	var capacities metal.MachineCapacityList
	if err := p.Reader.List(ctx, &capacities, client.InNamespace(p.Namespace)); err != nil {
		return nil, fmt.Errorf("list MachineCapacities: %w", err)
	}
	// Allocations before custody: a release frees custody before it ends its
	// allocation, so an allocation read Active with custody read free later
	// has lost its server.
	var allocations metal.MachineAllocationList
	if err := p.Reader.List(ctx, &allocations, client.InNamespace(p.Namespace)); err != nil {
		return nil, fmt.Errorf("list MachineAllocations: %w", err)
	}
	var custodies ops.DeviceCustodyList
	if err := p.Reader.List(ctx, &custodies, client.InNamespace(p.Namespace)); err != nil {
		return nil, fmt.Errorf("list DeviceCustodies: %w", err)
	}
	// A cluster that does not serve recoveries yet has none.
	var recoveries ops.DeviceReleaseRecoveryList
	if err := p.Reader.List(ctx, &recoveries, client.InNamespace(p.Namespace)); err != nil && !apimeta.IsNoMatchError(err) {
		return nil, fmt.Errorf("list DeviceReleaseRecoveries: %w", err)
	}
	recoveriesOf := map[string][]ops.DeviceReleaseRecovery{}
	for _, recovery := range recoveries.Items {
		recoveriesOf[recovery.Spec.DeviceRef.Name] = append(recoveriesOf[recovery.Spec.DeviceRef.Name], recovery)
	}
	// Not knowing the customers costs one line of a summary, so it fails
	// nothing.
	var gone map[string]bool
	if p.Customers != nil {
		customers, err := p.Customers(ctx)
		gone = p.departures.read(customers, err, allocations.Items, p.now())
	}
	reservations := p.Reservations
	if reservations == nil {
		reservations = CapacityReservations{}
	}
	reserved, err := reservations.Reservations(ctx, p.Namespace, capacities.Items)
	if err != nil {
		return nil, fmt.Errorf("read reservations: %w", err)
	}

	now := p.now()
	servers := map[string]*Inputs{}
	server := func(name string) *Inputs {
		if servers[name] == nil {
			servers[name] = &Inputs{Name: name, Now: now, DiscoveryMaxAge: p.DiscoveryMaxAge}
		}
		return servers[name]
	}
	typesByName := map[string]*inventory.DeviceType{}
	for index := range deviceTypes.Items {
		typesByName[deviceTypes.Items[index].Name] = &deviceTypes.Items[index]
	}
	byName := map[string]*inventory.Device{}
	for index := range devices.Items {
		device := &devices.Items[index]
		if device.Namespace != p.Namespace {
			continue
		}
		byName[device.Name] = device
		// The same test the Servers list and the registration picker use.
		var deviceType *inventory.DeviceType
		if device.Spec.DeviceTypeRef != nil {
			deviceType = typesByName[device.Spec.DeviceTypeRef.Name]
		}
		if inventory.IsServer(device, deviceType) {
			server(device.Name).Device = device
		}
	}
	for _, c := range capacities.Items {
		// Planned capacity has no Device: no server to summarise.
		if !c.Spec.HasDevice() {
			continue
		}
		in := server(c.Spec.DeviceName())
		in.Device = byName[c.Spec.DeviceName()]
		in.Capacities = append(in.Capacities, c)
		if r, ok := reserved[c.Name]; ok {
			in.Reservation = &r
		}
	}
	custodyByName := map[string]*ops.DeviceCustody{}
	for index := range custodies.Items {
		custodyByName[custodies.Items[index].Name] = &custodies.Items[index]
	}
	out := make([]Inputs, 0, len(servers))
	for _, in := range servers {
		in.Allocations, in.Gone, in.Recoveries = allocations.Items, gone, recoveriesOf[in.Name]
		in.setCustody(custodyByName[in.Name])
		if in.Device != nil {
			if err := p.confirmHolder(ctx, in); err != nil {
				return nil, fmt.Errorf("read the holder of %s: %w", in.Name, err)
			}
			in.Duplicate = duplicate(in.Device, devices.Items)
			in.BurnInImageDigest = p.burnInDigest(ctx, in.Device)
			in.Replaceable = p.replaceable(ctx, *in)
		}
		out = append(out, *in)
	}
	slices.SortFunc(out, func(a, b Inputs) int { return strings.Compare(a.Name, b.Name) })
	return out, nil
}

// setCustody takes the custody stored under the Device's name, nil when there is
// none, and keeps custody that can be used apart from custody that cannot.
func (in *Inputs) setCustody(state *ops.DeviceCustody) {
	in.Custody, in.UnusableCustody = nil, nil
	switch {
	case state == nil:
	case in.Device != nil && state.Labels[ops.LabelDeviceUID] == string(in.Device.UID) && !custody.Ending(state):
		in.Custody = &state.Spec
	default:
		in.UnusableCustody = &state.Spec
	}
}

// confirmHolder reads the allocation that custody names, then custody, once
// more when the lists say the allocation is over. An allocation created between
// the two lists is in only one of them. One that is over before custody is read
// again, and is still named there, holds the server for nobody.
func (p *Projector) confirmHolder(ctx context.Context, in *Inputs) error {
	for range maxConfirms {
		if _, _, ended := holderEnded(*in); !ended {
			return nil
		}
		name := in.Custody.Holder.AllocationRef.Name
		allocation := &metal.MachineAllocation{}
		err := p.Reader.Get(ctx, client.ObjectKey{Namespace: p.Namespace, Name: name}, allocation)
		if client.IgnoreNotFound(err) != nil {
			return err
		}
		in.Allocations = slices.DeleteFunc(slices.Clone(in.Allocations), func(listed metal.MachineAllocation) bool { return listed.Name == name })
		if err == nil {
			in.Allocations = append(in.Allocations, *allocation)
		}
		state := &ops.DeviceCustody{}
		if err := p.Reader.Get(ctx, client.ObjectKeyFromObject(in.Device), state); client.IgnoreNotFound(err) != nil {
			return err
		} else if err != nil {
			state = nil
		}
		in.setCustody(state)
		if in.Custody == nil || holds(in.Custody.Holder, name) {
			return nil
		}
	}
	return nil
}

// replaceable decides Inputs.Replaceable by the rule that accepts a recovery. It
// reads only for an allocation that a recovery could release and whose policy
// has no method for a drive. A read that fails costs one step of a summary, so it
// fails nothing: the step then still names the policy as a condition. What the
// server's site erases is not read here, so the step says that it can refuse.
func (p *Projector) replaceable(ctx context.Context, in Inputs) map[string]bool {
	var out map[string]bool
	for index := range in.Allocations {
		allocation := &in.Allocations[index]
		if !mayRecover(allocation, in) || !noErasePath(allocation, in.Device) {
			continue
		}
		if _, err := custody.ReplacementPolicy(ctx, p.Reader, in.Device, allocation); err != nil {
			if !errors.Is(err, cleaning.ErrNotReplaceable) {
				log.FromContext(ctx).V(1).Info("whether a recovery may use the capacity's cleaning policy could not be read", "device", in.Name, "allocation", allocation.Name, "error", err.Error())
			}
			continue
		}
		if out == nil {
			out = map[string]bool{}
		}
		out[allocation.Name] = true
	}
	return out
}

// mayRecover leaves out the allocations that no step asks to recover: one that is
// over and no longer named by custody, and one whose customer has the server.
func mayRecover(allocation *metal.MachineAllocation, in Inputs) bool {
	state := releaseCustody(in)
	named := state != nil && state.Holder.AllocationRef != nil && state.Holder.AllocationRef.Name == allocation.Name
	switch allocation.Status.Phase {
	case metal.AllocationReleased:
		return named
	case metal.AllocationActive:
		return !named || state.Holder.Type != ops.HolderAllocation || in.Gone[allocation.Spec.ConsumerRef.Name]
	}
	return true
}

// maxConfirms bounds how often confirmHolder reads a server that changes hands.
const maxConfirms = 3

// duplicate ports capacity.Duplicate over an already read list.
func duplicate(device *inventory.Device, devices []inventory.Device) bool {
	aliases := inventory.Aliases(device)
	for index := range devices {
		other := &devices[index]
		if other.UID == device.UID {
			continue
		}
		for _, alias := range inventory.Aliases(other) {
			if slices.Contains(aliases, alias) {
				return true
			}
		}
	}
	return false
}

// ProjectAll derives every server's summary and writes the ones that changed.
// It deletes summaries it wrote for servers that no longer exist.
func (p *Projector) ProjectAll(ctx context.Context) error {
	inputs, err := p.Inputs(ctx)
	if err != nil {
		return err
	}
	var existing ops.ServerStatusList
	if err := p.Reader.List(ctx, &existing, client.InNamespace(p.Namespace)); err != nil {
		return fmt.Errorf("list ServerStatuses: %w", err)
	}
	current := map[string]*ops.ServerStatus{}
	for index := range existing.Items {
		current[existing.Items[index].Name] = &existing.Items[index]
	}
	var failed error
	seen := map[string]bool{}
	counts := map[string]int{}
	for _, in := range inputs {
		seen[in.Name] = true
		status := Derive(in)
		for _, reason := range status.Reasons {
			counts[reason.Reason]++
		}
		if err := p.write(ctx, in.Name, current[in.Name], status); err != nil && !apierrors.IsConflict(err) && !apierrors.IsAlreadyExists(err) {
			failed = errors.Join(failed, fmt.Errorf("%s: %w", in.Name, err))
		}
	}
	count(counts, p.now())
	for name, status := range current {
		if seen[name] || status.Labels[ManagedByLabel] != ManagedByValue {
			continue
		}
		if err := p.Writer.Delete(ctx, status, client.Preconditions{UID: &status.UID, ResourceVersion: &status.ResourceVersion}); err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
			failed = errors.Join(failed, fmt.Errorf("delete %s: %w", name, err))
		}
	}
	return failed
}

// write creates or updates one summary. It keeps StageSince while the stage
// is unchanged, and skips the write when nothing but ComputedAt would change
// and the stored summary is younger than refreshAfter.
func (p *Projector) write(ctx context.Context, name string, stored *ops.ServerStatus, next ops.ServerStatusStatus) error {
	next.StageSince = &next.ComputedAt
	if stored == nil {
		status := &ops.ServerStatus{
			TypeMeta:   metav1.TypeMeta{APIVersion: ops.GroupVersion.String(), Kind: "ServerStatus"},
			ObjectMeta: metav1.ObjectMeta{Namespace: p.Namespace, Name: name, Labels: map[string]string{ManagedByLabel: ManagedByValue}},
			Status:     next,
		}
		return p.Writer.Create(ctx, status)
	}
	if stored.Status.Stage == next.Stage && stored.Status.StageSince != nil {
		next.StageSince = stored.Status.StageSince
	}
	if unchanged(stored.Status, next) && next.ComputedAt.Sub(stored.Status.ComputedAt.Time) < refreshAfter {
		return nil
	}
	updated := stored.DeepCopy()
	updated.Status = next
	if updated.Labels == nil {
		updated.Labels = map[string]string{}
	}
	updated.Labels[ManagedByLabel] = ManagedByValue
	return p.Writer.Update(ctx, updated)
}

// refreshAfter bounds how old ComputedAt may get on an unchanged summary, so
// a reader can tell a live projector from a stopped one without a write on
// every pass.
const refreshAfter = time.Minute

func unchanged(a, b ops.ServerStatusStatus) bool {
	a.ComputedAt, b.ComputedAt = metav1.Time{}, metav1.Time{}
	return apiequality.Semantic.DeepEqual(a, b)
}
