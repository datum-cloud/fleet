// Package delivery carries admitted operations from custody to the sites
// that serve each Device, and carries their results back. It is the
// coordinator's side of the federation layer. Delivery is replayed from
// custody after any crash, so a site sees each assignment at least once and
// ignores a fence it has already passed.
package delivery

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"sync"

	"github.com/google/uuid"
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
}

// Sites routes explicit fixtures separately from placement-resolved physical Devices.
type Sites struct {
	Sites map[string]Site
	// Devices maps a Device name to the names of the sites serving it.
	Devices                map[string][]string
	PhysicalCell           string
	CommissioningDeviceUID string
	Reader                 client.Reader
	Registry               *custody.Registry
	Resolve                func(context.Context, *inventory.Device) string
	mu                     sync.Mutex
	routes                 map[string]observedRoute
}

// DeliveryMethods reads the site's own declaration, from its enrollment, as
// the site reports it. The coordinator keeps no copy.
func (s *Sites) DeliveryMethods(ctx context.Context, name string, device *inventory.Device) ([]custody.OfferedMethod, bool, error) {
	if name == s.PhysicalCell && s.physical(device) {
		return nil, false, nil
	}
	remote, ok := s.Sites[name]
	if !ok {
		return nil, false, nil
	}
	return remote.DeliveryMethods(ctx, device.Namespace+"/"+device.Name)
}

var (
	_ custody.Sites           = (*Sites)(nil)
	_ custody.PayloadCarriers = (*Sites)(nil)
)

func (s *Sites) Serving(device *inventory.Device) []string {
	if s.Resolve != nil && len(s.Devices[device.Name]) == 0 {
		s.mu.Lock()
		defer s.mu.Unlock()
		if r := s.routes[device.Name]; r.key != "" && r.uid == string(device.UID) {
			return []string{s.PhysicalCell}
		}
		return nil
	}
	var out []string
	for _, name := range s.Devices[device.Name] {
		if _, ok := s.Sites[name]; ok {
			out = append(out, name)
		}
	}
	return out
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

// CarriesPayloads reports whether every site serving the Device can
// receive bootstrap payloads. A Device no site serves carries none.
func (s *Sites) CarriesPayloads(device *inventory.Device) bool {
	serving := s.Serving(device)
	for _, name := range serving {
		if site, ok := s.Sites[name].(PayloadSite); !ok || !site.CarriesPayloads() {
			return false
		}
	}
	return len(serving) > 0
}

func (s *Sites) Fence(ctx context.Context, name string, device *inventory.Device) (custody.SiteFence, bool, error) {
	if name == s.PhysicalCell && s.physical(device) {
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.physicalFenceLocked(ctx, device)
	}
	remote, ok := s.Sites[name]
	if !ok {
		return custody.SiteFence{}, false, nil
	}
	return remote.Fence(ctx, device.Namespace+"/"+device.Name)
}

func (s *Sites) physicalFenceLocked(ctx context.Context, device *inventory.Device) (custody.SiteFence, bool, error) {
	bound, ok := s.Sites[s.PhysicalCell].(interface {
		PhysicalFence(context.Context, string, types.UID) (custody.SiteFence, bool, error)
	})
	var report custody.SiteFence
	var err error
	if ok {
		report, ok, err = bound.PhysicalFence(ctx, device.Namespace+"/"+device.Name, device.UID)
	}
	route := s.routes[device.Name]
	if !ok || err != nil || report.Stopped < 0 || report.Seen < report.Stopped || (route.uid == string(device.UID) && (report.Seen < route.report.Seen || report.Stopped < route.report.Stopped)) {
		delete(s.routes, device.Name)
		return custody.SiteFence{}, false, err
	}
	if route.key != "" && route.uid == string(device.UID) {
		route.report = report
		s.routes[device.Name] = route
	}
	return report, true, nil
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
	var object struct {
		Spec json.RawMessage `json:"spec"`
	}
	data, err := json.Marshal(operation)
	if err != nil {
		return site.Assignment{}, err
	}
	if err := json.Unmarshal(data, &object); err != nil {
		return site.Assignment{}, err
	}
	return site.Assignment{
		Device:      state.Namespace + "/" + state.Name,
		Operation:   active.OperationReference,
		Fence:       active.Fence,
		AdmittedAt:  active.AdmittedAt.Time,
		Deadline:    active.Deadline.Time,
		Snapshot:    active.Snapshot,
		InputDigest: active.InputDigest,
		Inputs:      object.Spec,
	}, nil
}

// Courier delivers each Device's active operation to its sites and reports
// their results to the coordinator.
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

// Deliver sends a Device's active operation to every site serving it, once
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
	if !c.Sites.Current(ctx, device, active.Snapshot) {
		return errors.New("delivery: admission is not for the current route")
	}
	if c.Sites.physical(device) {
		if !c.Sites.physicalOperation(device, operation) || !physicalLifetime(state, operation) {
			return errors.New("delivery: physical operation does not match custody admission")
		}
		if state.Labels[ops.LabelDeviceUID] != string(device.UID) || operation.GetLabels()[ops.LabelDeviceUID] != string(device.UID) {
			return errors.New("delivery: Device lifetime mismatch")
		}
		report, ok, err := c.Sites.Fence(ctx, c.Sites.PhysicalCell, device)
		if err != nil {
			return err
		}
		if !ok || report.Seen > active.Fence {
			return errors.New("delivery: physical fence unavailable or superseded")
		}
		if !bootSupported(operation, device, report) {
			return errors.New("delivery: physical commissioning requires current one-time PXE evidence")
		}
		if report.Stopped == active.Fence {
			if recovery, ok := operation.(*ops.DeviceRecovery); !ok || !recovery.Spec.ResolvesToNone() {
				return nil
			}
			digest, err := assignment.Digest()
			if err != nil {
				return err
			}
			if report.RecoveryDigest == digest {
				return nil
			}
		}
	}
	var failed error
	for _, serving := range c.Sites.Serving(device) {
		if err := c.Sites.Sites[serving].Deliver(ctx, assignment, payload); err != nil {
			failed = errors.Join(failed, fmt.Errorf("deliver to %s: %w", serving, err))
		}
	}
	return failed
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
// the site to forget each one the coordinator accepted or rejected as stale.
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
			if stored.Device != c.Namespace+"/"+stored.Result.Device || (name != c.Sites.PhysicalCell && !slices.Contains(c.Sites.Devices[stored.Result.Device], name)) {
				failed = errors.Join(failed, fmt.Errorf("result from %s is outside its Device enrollment", name))
				continue
			}
			if name == c.Sites.PhysicalCell {
				device := &inventory.Device{}
				if err := c.Client.Get(ctx, client.ObjectKey{Namespace: c.Namespace, Name: stored.Result.Device}, device); err != nil {
					failed = errors.Join(failed, err)
					continue
				}
				state := &ops.DeviceCustody{}
				if err := c.Client.Get(ctx, client.ObjectKeyFromObject(device), state); err != nil {
					failed = errors.Join(failed, err)
					continue
				}
				if !c.Sites.physical(device) || state.Labels[ops.LabelDeviceUID] != string(device.UID) || (state.Spec.ActiveOperation != nil && !c.Sites.Current(ctx, device, state.Spec.ActiveOperation.Snapshot)) {
					failed = errors.Join(failed, errors.New("result Device no longer matches enrollment"))
					continue
				}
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
// delivers active operations, collects results, projects capacity status and
// sweeps retention.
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
	// lastSweep is when retention last ran.
	lastSweep time.Time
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
		l.Courier.Sites.observe(ctx, &device)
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
	var failed error
	l.Courier.delivered, l.Courier.complete = nil, true
	for _, name := range sorted {
		if err := l.Settle(ctx, name); err != nil {
			failed = errors.Join(failed, fmt.Errorf("%s: %w", name, err))
			l.Courier.complete = false
			continue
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
	if time.Since(l.lastSweep) > time.Hour {
		if _, err := l.Coordinator.SweepRetention(ctx); err != nil {
			failed = errors.Join(failed, err)
		} else {
			l.lastSweep = time.Now()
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

type observedRoute struct {
	uid, key, token string
	report          custody.SiteFence
	preexisting     map[types.UID]bool
}

func (s *Sites) physical(d *inventory.Device) bool {
	return s.Resolve != nil && len(s.Devices[d.Name]) == 0
}
func (s *Sites) observe(ctx context.Context, d *inventory.Device) observedRoute {
	if !s.physical(d) {
		return observedRoute{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	key := s.Resolve(ctx, d)
	var report custody.SiteFence
	if key != "" {
		var reported bool
		var err error
		report, reported, err = s.physicalFenceLocked(ctx, d)
		if err != nil || !reported {
			key = ""
		}
	}
	if key == "" {
		delete(s.routes, d.Name)
		return observedRoute{}
	}
	if r := s.routes[d.Name]; r.key == key && r.uid == string(d.UID) {
		return r
	}
	preexisting := map[types.UID]bool{}
	for _, kind := range s.Registry.Kinds() {
		list := kind.NewList()
		if err := s.Reader.List(ctx, list, client.InNamespace(d.Namespace)); err != nil {
			delete(s.routes, d.Name)
			return observedRoute{}
		}
		for _, operation := range kind.Items(list) {
			if operation.Envelope().DeviceRef.Name == d.Name {
				preexisting[operation.GetUID()] = true
			}
		}
	}
	r := observedRoute{uid: string(d.UID), key: key, token: uuid.NewString(), report: report, preexisting: preexisting}
	if s.routes == nil {
		s.routes = map[string]observedRoute{}
	}
	s.routes[d.Name] = r
	return r
}
func (s *Sites) AdmissionRoute(ctx context.Context, d *inventory.Device, operation ops.Operation) (string, bool) {
	if !s.physical(d) {
		return "", true
	}
	if !s.physicalOperation(d, operation) {
		return "", false
	}
	r := s.observe(ctx, d)
	return r.token, r.key != "" && operation.GetUID() != "" && !r.preexisting[operation.GetUID()] && bootSupported(operation, d, r.report)
}

func bootSupported(operation ops.Operation, device *inventory.Device, report custody.SiteFence) bool {
	if _, commissioning := operation.(*ops.DeviceCommissioning); !commissioning {
		return true
	}
	discovery := device.Status.Discovery
	return report.CommissioningUUID != "" && report.CommissioningUUID == device.Spec.Identity.SystemUUID && report.CommissioningKey != "" && discovery != nil && discovery.TLS != nil && report.CommissioningKey == discovery.TLS.PublicKeySHA256
}

func (s *Sites) physicalOperation(device *inventory.Device, operation ops.Operation) bool {
	commissioning := s.CommissioningDeviceUID != "" && string(device.UID) == s.CommissioningDeviceUID && operation.GetLabels()[ops.LabelDeviceUID] == s.CommissioningDeviceUID
	switch request := operation.(type) {
	case *ops.DeviceCommissioning:
		return commissioning
	case *ops.DevicePowerOperation:
		return s.CommissioningDeviceUID == ""
	case *ops.DeviceRecovery:
		if commissioning && request.Spec.ResolvesToNone() {
			return true
		}
		return s.CommissioningDeviceUID == "" && request.Spec.Decision == ops.DecisionSettle && request.Spec.Hold != nil && request.Spec.Hold.Kind == "DevicePowerOperation"
	}
	return false
}

func physicalLifetime(state *ops.DeviceCustody, operation ops.Operation) bool {
	extra := state.Spec.ActiveOperation.Snapshot.Extra
	return state.UID != "" && extra[custody.PhysicalCustodyUIDKey] == string(state.UID) && operation.GetUID() != "" && extra[custody.PhysicalOperationUIDKey] == string(operation.GetUID())
}

func (s *Sites) RecoveryDigest(device *inventory.Device, state *ops.DeviceCustody, operation ops.Operation) (string, error) {
	if !s.physicalOperation(device, operation) || !physicalLifetime(state, operation) || state.Labels[ops.LabelDeviceUID] != string(device.UID) {
		return "", nil
	}
	assignment, err := Assignment(state, operation)
	if err != nil {
		return "", err
	}
	return assignment.Digest()
}

func (s *Sites) MatchesResult(ctx context.Context, state *ops.DeviceCustody, operation ops.Operation, result custody.SiteResult) (bool, error) {
	if result.AssignmentDigest == "" || result.Site != s.PhysicalCell || !physicalLifetime(state, operation) {
		return false, nil
	}
	device := &inventory.Device{}
	if err := s.Reader.Get(ctx, client.ObjectKeyFromObject(state), device); err != nil {
		return false, err
	}
	if !s.physical(device) || state.Labels[ops.LabelDeviceUID] != string(device.UID) || operation.GetLabels()[ops.LabelDeviceUID] != string(device.UID) || !s.Current(ctx, device, state.Spec.ActiveOperation.Snapshot) {
		return false, nil
	}
	assignment, err := Assignment(state, operation)
	if err != nil {
		return false, err
	}
	digest, err := assignment.Digest()
	return digest == result.AssignmentDigest, err
}
func (s *Sites) Current(ctx context.Context, d *inventory.Device, snapshot ops.DeviceSnapshot) bool {
	token := snapshot.Extra[custody.PhysicalRouteKey]
	if !s.physical(d) {
		return token == ""
	}
	uid, pinned := snapshot.Extra[custody.PhysicalDeviceUIDKey]
	if d.UID == "" || (pinned && uid != string(d.UID)) || (!pinned && s.CommissioningDeviceUID != "") {
		return false
	}
	return token != "" && token == s.observe(ctx, d).token
}

func (s *Sites) RequiresFence(device *inventory.Device) bool { return s.physical(device) }
