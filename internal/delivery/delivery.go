// Package delivery carries admitted operations from custody to the site
// that serves each Device, and carries their results back. It is the
// coordinator's side of the federation layer. Every pass delivers each
// active operation again, and a site ignores a fence it has already passed.
package delivery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/sealed"
	"go.datum.net/fleet/internal/site"
)

// Site is the coordinator's view of one remote site.
type Site interface {
	// Deliver hands the site one assignment and, beside it, the bootstrap
	// payload its inputs name, if any. It is idempotent.
	Deliver(ctx context.Context, assignment site.Assignment, payload *site.Payload) error
	// Fence returns the site's fence report for a "<namespace>/<name>"
	// Device, and false if the site has not reported one.
	Fence(ctx context.Context, device string) (custody.SiteFence, bool, error)
	// Results returns the results the site holds.
	Results(ctx context.Context) ([]site.Stored, error)
	// Forget tells the site the coordinator answered a result.
	Forget(ctx context.Context, stored site.Stored) error
	// DeliveryMethods returns the delivery methods the site's enrollment
	// declares, as the site reports them for a "<namespace>/<name>"
	// Device, and false if it has reported no current declaration.
	DeliveryMethods(ctx context.Context, device string) ([]custody.OfferedMethod, bool, error)
	// RelayEndpoint returns the relay endpoint the site reports for a
	// "<namespace>/<name>" Device: where a management session's client
	// reaches the site's gateway. It returns false when the site reports
	// none, which is not an error: a site with no gateway has none.
	RelayEndpoint(ctx context.Context, device string) (string, bool, error)
}

// Sites is the routing of Devices to sites. One site serves each Device:
// the site that names it, else the site serving its facility, or else the
// default site. The sites, the Devices they name and the facilities they
// serve come from configuration and never change while the coordinator
// runs. Without facilities the routing is static; with them, Locate places
// each Device again on every pass.
type Sites struct {
	Sites map[string]Site
	// Devices maps a Device name to the name of the site serving it.
	Devices map[string]string
	// Default, when set, is the site serving every Device that Devices
	// does not name.
	Default string
	// Facilities maps a facility name to the site serving the Devices
	// installed in it.
	Facilities map[string]string

	locating   sync.Mutex
	placements map[types.UID]inventory.Placement
	lock       sync.RWMutex
	located    map[string]string
}

// NewSites returns an empty routing.
func NewSites() *Sites {
	return &Sites{Sites: map[string]Site{}, Devices: map[string]string{}}
}

// Attach adds a site and the Devices it serves. It refuses a site name the
// routing already has, and a Device another site serves.
func (s *Sites) Attach(name string, remote Site, devices ...string) error {
	if _, taken := s.Sites[name]; taken {
		return fmt.Errorf("site %s is configured twice", name)
	}
	s.Sites[name] = remote
	for _, device := range devices {
		if err := s.Route(device, name); err != nil {
			return err
		}
	}
	return nil
}

// AttachDefault adds the site that serves every Device no other site is
// configured for. It refuses a second one.
func (s *Sites) AttachDefault(name string, remote Site) error {
	if s.Default != "" {
		return fmt.Errorf("sites %s and %s both serve the Devices no site names", s.Default, name)
	}
	if err := s.Attach(name, remote); err != nil {
		return err
	}
	s.Default = name
	return nil
}

// ServeFacility routes the Devices installed in a facility to a site
// already attached. It refuses a facility another site serves.
func (s *Sites) ServeFacility(facility, name string) error {
	if _, ok := s.Sites[name]; !ok {
		return fmt.Errorf("site %s is not configured", name)
	}
	if serving, taken := s.Facilities[facility]; taken && serving != name {
		return fmt.Errorf("facility %s is routed to site %s and to site %s", facility, serving, name)
	}
	if s.Facilities == nil {
		s.Facilities = map[string]string{}
	}
	s.Facilities[facility] = name
	return nil
}

// Locate places each Device at a site by the facility its DeviceClaim
// installs it in, and replaces the previous placement. A Device two sites
// claim, or whose facility cannot be read, is served by no site. So is a
// Device Locate has not seen. It does nothing when no site serves a
// facility.
func (s *Sites) Locate(ctx context.Context, reader client.Reader, devices []inventory.Device) error {
	if s == nil || len(s.Facilities) == 0 {
		return nil
	}
	s.locating.Lock()
	defer s.locating.Unlock()
	if s.placements == nil {
		s.placements = map[types.UID]inventory.Placement{}
	}
	racks := map[client.ObjectKey]string{}
	located := make(map[string]string, len(devices))
	var failed error
	for index := range devices {
		device := &devices[index]
		facility, err := s.facilityOf(ctx, reader, device, racks)
		name, routed := s.Devices[device.Name]
		serving, served := s.Facilities[facility]
		switch {
		case routed && served && serving != name:
			failed = errors.Join(failed, fmt.Errorf("Device %s is routed to site %s and, by facility %s, to site %s", device.Name, name, facility, serving))
		case routed:
			located[device.Name] = name
		case err != nil:
			failed = errors.Join(failed, fmt.Errorf("locate Device %s: %w", device.Name, err))
		case served:
			located[device.Name] = serving
		default:
			located[device.Name] = s.Default
		}
	}
	s.lock.Lock()
	s.located = located
	s.lock.Unlock()
	return failed
}

func (s *Sites) facilityOf(ctx context.Context, reader client.Reader, device *inventory.Device, racks map[client.ObjectKey]string) (string, error) {
	placement, ok := s.placements[device.UID]
	if !ok || device.UID == "" {
		claim := &inventory.DeviceClaim{}
		if err := reader.Get(ctx, client.ObjectKey{Namespace: device.Namespace, Name: device.Spec.ClaimRef.Name}, claim); err != nil {
			return "", fmt.Errorf("DeviceClaim %s: %w", device.Spec.ClaimRef.Name, err)
		}
		placement = claim.Spec.Placement
		if device.UID != "" {
			s.placements[device.UID] = placement
		}
	}
	switch {
	case placement.FacilityRef != nil && placement.FacilityRef.Name != "":
		return placement.FacilityRef.Name, nil
	case placement.RackRef != nil && placement.RackRef.Name != "":
		key := client.ObjectKey{Namespace: device.Namespace, Name: placement.RackRef.Name}
		if facility, ok := racks[key]; ok {
			return facility, nil
		}
		rack := &inventory.Rack{}
		if err := reader.Get(ctx, key, rack); err != nil {
			return "", fmt.Errorf("Rack %s: %w", key.Name, err)
		}
		if rack.Spec.FacilityRef.Name == "" {
			return "", fmt.Errorf("Rack %s names no facility", key.Name)
		}
		racks[key] = rack.Spec.FacilityRef.Name
		return rack.Spec.FacilityRef.Name, nil
	}
	return "", fmt.Errorf("DeviceClaim %s places it in no facility or rack", device.Spec.ClaimRef.Name)
}

// Route adds one Device to a site already attached. It refuses a Device
// another site serves.
func (s *Sites) Route(device, name string) error {
	if _, ok := s.Sites[name]; !ok {
		return fmt.Errorf("site %s is not configured", name)
	}
	if serving, taken := s.Devices[device]; taken && serving != name {
		return fmt.Errorf("Device %s is routed to site %s and to site %s", device, serving, name)
	}
	s.Devices[device] = name
	return nil
}

// DeliveryMethods reads the site's own declaration, from its enrollment, as
// the site reports it. The coordinator keeps no copy.
func (s *Sites) DeliveryMethods(ctx context.Context, name string, device *inventory.Device) ([]custody.OfferedMethod, bool, error) {
	remote, ok := s.Sites[name]
	if !ok {
		return nil, false, nil
	}
	return remote.DeliveryMethods(ctx, device.Namespace+"/"+device.Name)
}

// RelayEndpoint returns the relay endpoint the site serving the Device
// reports, and false when no site serves it or the site reports none. The
// coordinator keeps no copy. The Fleet provider for Metal copies it to a
// customer's session once the session's operation is delivered.
func (s *Sites) RelayEndpoint(ctx context.Context, device *inventory.Device) (string, bool, error) {
	remote, ok := s.Sites[s.siteOf(device.Name)]
	if !ok {
		return "", false, nil
	}
	endpoint, reported, err := remote.RelayEndpoint(ctx, device.Namespace+"/"+device.Name)
	if err != nil || !reported {
		return "", false, err
	}
	if err := site.ValidRelayEndpoint(endpoint); err != nil {
		return "", false, err
	}
	return endpoint, true, nil
}

var (
	_ custody.Sites           = (*Sites)(nil)
	_ custody.PayloadCarriers = (*Sites)(nil)
)

// siteOf returns the name of the one site serving the Device, or "".
func (s *Sites) siteOf(device string) string {
	name, ok := s.Devices[device]
	if len(s.Facilities) > 0 {
		s.lock.RLock()
		name, ok = s.located[device]
		s.lock.RUnlock()
		if !ok {
			return ""
		}
	}
	if !ok {
		name = s.Default
	}
	if _, attached := s.Sites[name]; !attached {
		return ""
	}
	return name
}

// Serving returns the site that serves the Device, or nothing.
func (s *Sites) Serving(device *inventory.Device) []string {
	if name := s.siteOf(device.Name); name != "" {
		return []string{name}
	}
	return nil
}

// PayloadSweeper is implemented by a site that keeps delivered payloads
// itself, such as the federation hub. SweepPayloads deletes every payload
// it holds that is not for one of the assignments to keep.
type PayloadSweeper interface {
	SweepPayloads(ctx context.Context, keep []site.Assignment) error
}

// PayloadSite is implemented by a site that reports whether it can receive
// bootstrap payloads. A site that does not implement it cannot.
type PayloadSite interface {
	CarriesPayloads() bool
}

// CarriesPayloads reports whether the site serving the Device can receive
// bootstrap payloads. A Device no site serves carries none.
func (s *Sites) CarriesPayloads(device *inventory.Device) bool {
	site, ok := s.Sites[s.siteOf(device.Name)].(PayloadSite)
	return ok && site.CarriesPayloads()
}

func (s *Sites) Fence(ctx context.Context, name string, device *inventory.Device) (custody.SiteFence, bool, error) {
	remote, ok := s.Sites[name]
	if !ok {
		return custody.SiteFence{}, false, nil
	}
	return remote.Fence(ctx, device.Namespace+"/"+device.Name)
}

// Assignment builds the assignment for the active operation from custody
// and the operation's spec, exactly as admitted.
func Assignment(state *ops.DeviceCustody, operation ops.Operation) (site.Assignment, error) {
	active := state.Spec.ActiveOperation
	// The operation records the fence custody admitted it at, so a same-name
	// operation created later is never delivered as this one.
	if admission := operation.OperationStatus().Admission; active == nil || operation.GetName() != active.Name || admission == nil || admission.Fence != active.Fence {
		return site.Assignment{}, errors.New("delivery: the operation is not custody's active operation")
	}
	inputs, err := Inputs(operation)
	if err != nil {
		return site.Assignment{}, err
	}
	assignment := site.Assignment{
		Device:      state.Namespace + "/" + state.Name,
		Operation:   active.OperationReference,
		Fence:       active.Fence,
		AdmittedAt:  active.AdmittedAt.Time,
		Deadline:    active.Deadline.Time,
		Snapshot:    active.Snapshot,
		InputDigest: active.InputDigest,
		Inputs:      inputs,
	}
	// A stopping operation is delivered at the stop's fence, marked as a
	// stop, with everything else as the run was delivered.
	if active.Stop != nil {
		assignment.Fence = active.Stop.Fence
		assignment.Stop = &site.StopAssignment{RunFence: active.Fence}
	}
	return assignment, nil
}

// Inputs is the operation's spec exactly as admitted, as the site receives
// it: a stoppable operation's spec without its stop request.
func Inputs(operation ops.Operation) (json.RawMessage, error) {
	if stoppable, ok := operation.(ops.Stoppable); ok {
		return json.Marshal(stoppable.InputSpec())
	}
	var object struct {
		Spec json.RawMessage `json:"spec"`
	}
	data, err := json.Marshal(operation)
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &object); err != nil {
		return nil, err
	}
	return object.Spec, nil
}

// Courier delivers each Device's active operation to its site and reports
// the site's results to the coordinator.
type Courier struct {
	// Client reads custody and operations. It must read through to the API
	// server.
	Client      client.Reader
	Registry    *custody.Registry
	Coordinator *custody.Coordinator
	Sites       *Sites
	Namespace   string
	// delivered are this pass's delivered assignments that carry a
	// payload, and complete says every Device was reconciled and delivered
	// without error, so the rest of the sites' payloads are not needed.
	delivered []site.Assignment
	complete  bool
}

// Deliver sends a Device's active operation to the site serving it, once
// its admission is copied to the operation's status.
func (c *Courier) Deliver(ctx context.Context, name string) error {
	state := &ops.DeviceCustody{}
	if err := c.Client.Get(ctx, client.ObjectKey{Namespace: c.Namespace, Name: name}, state); apierrors.IsNotFound(err) {
		return nil
	} else if err != nil {
		return err
	}
	active := state.Spec.ActiveOperation
	if active == nil {
		return nil
	}
	kind := c.Registry.Kind(active.Kind)
	if kind == nil {
		return fmt.Errorf("delivery: custody names unregistered kind %s", active.Kind)
	}
	operation := kind.New()
	if err := c.Client.Get(ctx, client.ObjectKey{Namespace: c.Namespace, Name: active.Name}, operation); apierrors.IsNotFound(err) {
		return nil
	} else if err != nil {
		return err
	}
	status := operation.OperationStatus()
	if status.Fence != active.Fence || status.Phase == ops.PhasePending || status.Phase.Ended() {
		return nil
	}
	assignment, err := Assignment(state, operation)
	if err != nil {
		return err
	}
	payload, err := c.payload(ctx, assignment)
	if err != nil {
		return err
	}
	if payload != nil {
		c.delivered = append(c.delivered, assignment)
	}
	device := &inventory.Device{}
	if err := c.Client.Get(ctx, client.ObjectKey{Namespace: c.Namespace, Name: name}, device); err != nil {
		return err
	}
	if installation, ok := operation.(*ops.DeviceInstallation); ok && installation.Spec.HTTPSInstall != nil {
		if refusal := c.Coordinator.CheckHTTPSInstallDispatch(ctx, device, installation); refusal != nil {
			if refusal.Detail != "" {
				return fmt.Errorf("%w: %s", refusal, refusal.Detail)
			}
			return refusal
		}
	}
	for _, serving := range c.Sites.Serving(device) {
		if err := c.Sites.Sites[serving].Deliver(ctx, assignment, payload); err != nil {
			return fmt.Errorf("deliver to %s: %w", serving, err)
		}
	}
	return nil
}

// payload reads the sealed payload the assignment's inputs name, and
// checks it again. The courier is part of the coordinator, the only reader
// of the sealed store.
func (c *Courier) payload(ctx context.Context, assignment site.Assignment) (*site.Payload, error) {
	reference := assignment.Sealed()
	if reference == nil {
		return nil, nil
	}
	sealed := &ops.SealedPayload{}
	if err := c.Client.Get(ctx, client.ObjectKey{Namespace: c.Namespace, Name: reference.Ref}, sealed); err != nil {
		return nil, fmt.Errorf("delivery: the sealed payload: %w", err)
	}
	payload := &site.Payload{Ref: sealed.Name, Digest: sealed.Spec.Digest, Salt: sealed.Spec.Salt, Data: sealed.Spec.Data}
	if sealed.Spec.OperationName != assignment.Operation.Name || !payload.Matches(reference) {
		return nil, errors.New("delivery: the sealed payload does not match the operation")
	}
	return payload, nil
}

// SweepPayloads tells every site that keeps payloads which assignments
// still need one: the active operations delivered in this pass. It does
// nothing after a pass that failed to reconcile or deliver any Device, so
// a payload an active operation needs is never deleted. A payload whose
// operation ended, was cancelled or superseded, or never got a handoff, is
// deleted, whether or not its result was collected.
func (c *Courier) SweepPayloads(ctx context.Context) error {
	if !c.complete {
		return nil
	}
	var failed error
	for name, remote := range c.Sites.Sites {
		if sweeper, ok := remote.(PayloadSweeper); ok {
			if err := sweeper.SweepPayloads(ctx, c.delivered); err != nil {
				failed = errors.Join(failed, fmt.Errorf("sweep payloads at %s: %w", name, err))
			}
		}
	}
	return failed
}

// Collect reports every site's held results to the coordinator, and tells
// the site to forget each one the coordinator accepted or found stale.
func (c *Courier) Collect(ctx context.Context) error {
	var failed error
	names := make([]string, 0, len(c.Sites.Sites))
	for name := range c.Sites.Sites {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		remote := c.Sites.Sites[name]
		held, err := remote.Results(ctx)
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("results from %s: %w", name, err))
			continue
		}
		for _, stored := range held {
			if stored.Device != c.Namespace+"/"+stored.Result.Device || c.Sites.siteOf(stored.Result.Device) != name {
				failed = errors.Join(failed, fmt.Errorf("result from %s is outside its Device enrollment", name))
				continue
			}
			// The site names itself; the coordinator records the site it
			// asked.
			stored.Result.Site = name
			if err := c.Coordinator.AcceptResult(ctx, stored.Result); err != nil && !errors.Is(err, custody.ErrStaleFence) {
				failed = errors.Join(failed, err)
				continue
			}
			if err := remote.Forget(ctx, stored); err != nil {
				failed = errors.Join(failed, err)
			}
		}
	}
	return failed
}

// Loop is the coordinator process: it reconciles every Device's custody,
// delivers active operations, collects results and projects capacity status.
type Loop struct {
	VerifyProvider func(context.Context) error
	Client         client.Reader
	Coordinator    *custody.Coordinator
	Courier        *Courier
	Namespace      string
	// Interval is the time between passes. It defaults to one second.
	Interval time.Duration
	// OnError reports a pass's errors. The loop keeps running.
	OnError func(error)
	// Capacity, when set, projects every MachineCapacity's status after the
	// Devices settle, with the capacity projector's own identity.
	Capacity interface {
		ProjectAll(ctx context.Context) error
	}
	BMCs interface {
		Recover(ctx context.Context, devices []inventory.Device) error
	}
	// Power, when set, sees the Devices and custody each pass read, to
	// announce a power reading that became too old.
	Power interface {
		Expire(devices []inventory.Device, custodies []ops.DeviceCustody)
	}
	// ServerStatus, when set, writes every server's ServerStatus summary
	// after capacity status, so the summary reads the conditions this pass
	// wrote.
	ServerStatus interface {
		ProjectAll(ctx context.Context) error
	}
}

// maxSteps bounds the reconciles of one Device in one pass.
const maxSteps = 32

// Pass reconciles each Device until it settles, delivers, and collects.
func (l *Loop) Pass(ctx context.Context) error {
	if l.VerifyProvider != nil {
		if err := l.VerifyProvider(ctx); err != nil {
			return err
		}
	}
	names := map[string]bool{}
	var devices inventory.DeviceList
	if err := l.Client.List(ctx, &devices, client.InNamespace(l.Namespace)); err != nil {
		return err
	}
	for _, device := range devices.Items {
		names[device.Name] = true
	}
	var failed error
	if err := l.Courier.Sites.Locate(ctx, l.Client, devices.Items); err != nil {
		failed = errors.Join(failed, err)
	}
	var custodies ops.DeviceCustodyList
	if err := l.Client.List(ctx, &custodies, client.InNamespace(l.Namespace)); err != nil {
		return err
	}
	for _, state := range custodies.Items {
		names[state.Name] = true
	}
	sorted := make([]string, 0, len(names))
	for name := range names {
		sorted = append(sorted, name)
	}
	slices.Sort(sorted)
	if l.BMCs != nil {
		if err := l.BMCs.Recover(ctx, devices.Items); err != nil {
			failed = errors.Join(failed, err)
		}
	}
	if l.Power != nil {
		l.Power.Expire(devices.Items, custodies.Items)
	}
	if err := l.Coordinator.VoidMovedProofs(ctx, devices.Items, custodies.Items); err != nil {
		failed = errors.Join(failed, err)
	}
	l.Courier.delivered, l.Courier.complete = nil, true
	for _, name := range sorted {
		if err := l.Settle(ctx, name); err != nil {
			failed = errors.Join(failed, fmt.Errorf("%s: %w", name, err))
			if !errors.Is(err, custody.ErrHeldMarkDropped) {
				l.Courier.complete = false
				continue
			}
		}
		if err := l.Courier.Deliver(ctx, name); err != nil {
			failed = errors.Join(failed, fmt.Errorf("%s: %w", name, err))
			l.Courier.complete = false
		}
	}
	if err := l.Courier.Collect(ctx); err != nil {
		failed = errors.Join(failed, err)
	}
	if err := l.Courier.SweepPayloads(ctx); err != nil {
		failed = errors.Join(failed, err)
	}
	// Results were copied to operation status above, so a payload whose
	// operation ended is deleted in the same pass.
	if _, err := sealed.Sweep(ctx, l.Coordinator.Client, l.Namespace); err != nil {
		failed = errors.Join(failed, err)
	}
	if l.Capacity != nil {
		if err := l.Capacity.ProjectAll(ctx); err != nil {
			failed = errors.Join(failed, fmt.Errorf("capacity: %w", err))
		}
	}
	if l.ServerStatus != nil {
		if err := l.ServerStatus.ProjectAll(ctx); err != nil {
			failed = errors.Join(failed, fmt.Errorf("server status: %w", err))
		}
	}
	return failed
}

// Settle reconciles one Device until a reconcile changes nothing.
func (l *Loop) Settle(ctx context.Context, name string) error {
	for range maxSteps {
		outcome, err := l.Coordinator.Reconcile(ctx, name)
		if err != nil || !outcome.Changed {
			return err
		}
	}
	return nil
}

// Run makes passes until the context ends.
func (l *Loop) Run(ctx context.Context) error {
	interval := l.Interval
	if interval <= 0 {
		interval = time.Second
	}
	for {
		if err := l.Pass(ctx); err != nil && ctx.Err() == nil && l.OnError != nil {
			l.OnError(err)
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(interval):
		}
	}
}
