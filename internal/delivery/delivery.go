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
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/controller-runtime/pkg/metrics"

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
	// ReleaseWipe returns what the site says its release wipe erases for a
	// "<namespace>/<name>" Device. A site whose report does not say erases
	// nothing. One that has not reported yet is
	// custody.ErrReleaseWipeNotReported.
	ReleaseWipe(ctx context.Context, device string) (custody.WipeCapability, error)
	// BurnInDigest returns the digest of the burn-in image the site serves,
	// which a plan pins, or "" when the site serves none or does not say.
	BurnInDigest(ctx context.Context, device string) (string, error)
	// PublicUserData reports whether the site says its installs carry public
	// user-data to a "<namespace>/<name>" Device. A site that does not say
	// reports false.
	PublicUserData(ctx context.Context, device string) (bool, error)
	// InternetSSH reports whether the site says that SSH from the internet to
	// its servers was tested. A site that does not say reports false.
	InternetSSH(ctx context.Context, device string) (bool, error)
}

const (
	placementUnreadable = "Unreadable"
	placementUnroutable = "Unroutable"
)

var (
	unplacedDevices = prometheus.NewGaugeVec(prometheus.GaugeOpts{
		Name: "fleet_delivery_devices_unplaced",
		Help: "Devices the last placement pass could not place, by reason: Unreadable when a placement read failed, Unroutable when the claim, Rack or Facility is missing or two sites claim the Device.",
	}, []string{"reason"})
	sweepHeld = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "fleet_delivery_payload_sweep_held",
		Help: "1 when the last pass deleted no payloads because it could not reconcile or deliver every Device, else 0.",
	})
	waitingForSite = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "fleet_delivery_operations_waiting_for_site",
		Help: "Operations not admitted because no site serves their Device.",
	})
	oldestWaitingForSite = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "fleet_delivery_oldest_waiting_for_site_timestamp_seconds",
		Help: "Unix time since which the oldest operation waiting for a site could have been admitted; 0 if none waits.",
	})
	lastPass = prometheus.NewGauge(prometheus.GaugeOpts{
		Name: "fleet_delivery_last_pass_timestamp_seconds",
		Help: "Unix time the leading coordinator last completed a pass without an error; 0 if it has not, or this manager does not lead.",
	})
)

func init() {
	metrics.Registry.MustRegister(unplacedDevices, sweepHeld, waitingForSite, oldestWaitingForSite, lastPass, droppedSteps)
}

var droppedSteps = prometheus.NewCounterVec(prometheus.CounterOpts{
	Name: "fleet_delivery_step_reports_dropped_total",
	Help: "Step reports the coordinator dropped, by kind: for no running operation, from another site, stale, or malformed. Each report is counted once, however often the site sends it. A report the status already holds is not counted.",
}, []string{"kind"})

// StepReporter is a Site that carries each running operation's step report.
// A site that is not one reports no steps.
type StepReporter interface {
	// Reports returns the results the site holds, as Results does, and the
	// step reports, both from one read of the site.
	Reports(ctx context.Context) ([]site.Stored, []custody.SiteActivity, error)
}

type Answerer interface {
	Answer(ctx context.Context, stored site.Stored) error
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

	locating sync.Mutex
	lock     sync.RWMutex
	located  map[string]location
}

type location struct {
	uid  types.UID
	site string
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
// installs it in, and replaces the previous placement. It reads the claim,
// its Rack and its Facility on every pass. A Device two sites claim, whose
// claim, Rack or Facility does not exist, or that Locate has not seen, is
// served by no site. A Device whose placement cannot be read this pass
// keeps the site it had. It does nothing when no site serves a facility.
func (s *Sites) Locate(ctx context.Context, reader client.Reader, devices []inventory.Device) error {
	if s == nil || len(s.Facilities) == 0 {
		return nil
	}
	s.locating.Lock()
	defer s.locating.Unlock()
	s.lock.RLock()
	previous := s.located
	s.lock.RUnlock()
	reads := placementReads{reader: reader, racks: map[client.ObjectKey]rackRead{}, facilities: map[client.ObjectKey]error{}}
	located := make(map[string]location, len(devices))
	var failed error
	var unreadableCount, unroutableCount int
	for index := range devices {
		device := &devices[index]
		facility, err := reads.facilityOf(ctx, device)
		name, routed := s.Devices[device.Name]
		serving, served := s.Facilities[facility]
		var unread unreadable
		switch {
		case routed && served && serving != name:
			unroutableCount++
			failed = errors.Join(failed, fmt.Errorf("Device %s is routed to site %s and, by facility %s, to site %s", device.Name, name, facility, serving))
		case routed:
			located[device.Name] = location{uid: device.UID, site: name}
		case err != nil:
			failed = errors.Join(failed, fmt.Errorf("locate Device %s: %w", device.Name, err))
			if !errors.As(err, &unread) {
				unroutableCount++
				continue
			}
			unreadableCount++
			if last, ok := previous[device.Name]; ok && last.uid == device.UID {
				located[device.Name] = last
			}
		case served:
			located[device.Name] = location{uid: device.UID, site: serving}
		default:
			located[device.Name] = location{uid: device.UID, site: s.Default}
		}
	}
	s.lock.Lock()
	s.located = located
	s.lock.Unlock()
	unplacedDevices.WithLabelValues(placementUnreadable).Set(float64(unreadableCount))
	unplacedDevices.WithLabelValues(placementUnroutable).Set(float64(unroutableCount))
	return failed
}

type unreadable struct{ error }

func (u unreadable) Unwrap() error { return u.error }

type rackRead struct {
	facility string
	err      error
}

type placementReads struct {
	reader     client.Reader
	racks      map[client.ObjectKey]rackRead
	facilities map[client.ObjectKey]error
}

func (r *placementReads) get(ctx context.Context, key client.ObjectKey, object client.Object, kind string) error {
	err := r.reader.Get(ctx, key, object)
	switch {
	case err == nil:
		return nil
	case apierrors.IsNotFound(err):
		return fmt.Errorf("%s %s: %w", kind, key.Name, err)
	default:
		return unreadable{fmt.Errorf("%s %s: %w", kind, key.Name, err)}
	}
}

func (r *placementReads) facilityOf(ctx context.Context, device *inventory.Device) (string, error) {
	claim := &inventory.DeviceClaim{}
	if err := r.get(ctx, client.ObjectKey{Namespace: device.Namespace, Name: device.Spec.ClaimRef.Name}, claim, "DeviceClaim"); err != nil {
		return "", err
	}
	placement := claim.Spec.Placement
	var facility string
	switch {
	case placement.FacilityRef != nil && placement.FacilityRef.Name != "":
		facility = placement.FacilityRef.Name
	case placement.RackRef != nil && placement.RackRef.Name != "":
		read := r.rackFacility(ctx, client.ObjectKey{Namespace: device.Namespace, Name: placement.RackRef.Name})
		if read.err != nil {
			return "", read.err
		}
		facility = read.facility
	default:
		return "", fmt.Errorf("DeviceClaim %s places it in no facility or rack", claim.Name)
	}
	key := client.ObjectKey{Namespace: device.Namespace, Name: facility}
	err, cached := r.facilities[key]
	if !cached {
		err = r.get(ctx, key, &inventory.Facility{}, "Facility")
		r.facilities[key] = err
	}
	if err != nil {
		return "", err
	}
	return facility, nil
}

func (r *placementReads) rackFacility(ctx context.Context, key client.ObjectKey) rackRead {
	if read, ok := r.racks[key]; ok {
		return read
	}
	rack := &inventory.Rack{}
	var read rackRead
	switch err := r.get(ctx, key, rack, "Rack"); {
	case err != nil:
		read.err = err
	case rack.Spec.FacilityRef.Name == "":
		read.err = fmt.Errorf("Rack %s names no facility", key.Name)
	default:
		read.facility = rack.Spec.FacilityRef.Name
	}
	r.racks[key] = read
	return read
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
// coordinator keeps no copy.
func (s *Sites) RelayEndpoint(ctx context.Context, device *inventory.Device) (string, bool, error) {
	return s.relayEndpoint(ctx, s.siteOf(device.Name), device)
}

func (s *Sites) relayEndpoint(ctx context.Context, name string, device *inventory.Device) (string, bool, error) {
	remote, ok := s.Sites[name]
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

// ReleaseWipe returns what the site says its release wipe erases for the
// Device. A site that is not configured erases nothing.
func (s *Sites) ReleaseWipe(ctx context.Context, name string, device *inventory.Device) (custody.WipeCapability, error) {
	remote, ok := s.Sites[name]
	if !ok {
		return custody.WipeCapability{}, nil
	}
	return remote.ReleaseWipe(ctx, device.Namespace+"/"+device.Name)
}

// BurnInDigest returns the digest of the burn-in image that the site serving
// the Device reports, or "" when no site serves it or its site reports none.
func (s *Sites) BurnInDigest(ctx context.Context, device *inventory.Device) (string, error) {
	remote, ok := s.Sites[s.siteOf(device.Name)]
	if !ok {
		return "", nil
	}
	return remote.BurnInDigest(ctx, device.Namespace+"/"+device.Name)
}

// PublicUserData reports whether the site says its installs carry public
// user-data to the Device. A site that is not configured reports false.
func (s *Sites) PublicUserData(ctx context.Context, name string, device *inventory.Device) (bool, error) {
	remote, ok := s.Sites[name]
	if !ok {
		return false, nil
	}
	return remote.PublicUserData(ctx, device.Namespace+"/"+device.Name)
}

// InternetSSH reports whether the site says that SSH from the internet to its
// servers was tested. A site that is not configured reports false.
func (s *Sites) InternetSSH(ctx context.Context, name string, device *inventory.Device) (bool, error) {
	remote, ok := s.Sites[name]
	if !ok {
		return false, nil
	}
	return remote.InternetSSH(ctx, device.Namespace+"/"+device.Name)
}

var (
	_ custody.Sites           = (*Sites)(nil)
	_ custody.PayloadCarriers = (*Sites)(nil)
	_ custody.PlacedSites     = (*Sites)(nil)
	_ custody.ConfiguredSites = (*Sites)(nil)
)

// siteOf returns the name of the one site serving the Device, or "".
func (s *Sites) siteOf(device string) string {
	name, ok := s.Devices[device]
	if len(s.Facilities) > 0 {
		s.lock.RLock()
		var at location
		at, ok = s.located[device]
		s.lock.RUnlock()
		name = at.site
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

// Unplaced reports that facilities place the Devices and that this one has
// no site now, such as before the first pass that can read its placement.
func (s *Sites) Unplaced(device *inventory.Device) bool {
	return len(s.Facilities) > 0 && s.siteOf(device.Name) == ""
}

// Configured reports whether a site of that name is attached.
func (s *Sites) Configured(name string) bool {
	_, attached := s.Sites[name]
	return attached
}

// ErrSiteUnrecorded means custody does not record which site an operation
// was admitted at, so another site may already run it.
var ErrSiteUnrecorded = errors.New("delivery: custody records no site for the operation; roll out the DeviceCustody definition first, then create the operation again")

// runs returns the one site that may run the active operation, or "" when
// no site serves the Device. It is the site recorded at admission, also
// after the Device moved. When facilities route Devices, an operation with
// no recorded site is not delivered, because the Device may have moved since
// its admission. Its stop still is; see stopAt.
func (s *Sites) runs(device *inventory.Device, active *ops.ActiveOperation) (string, error) {
	if active.Site != "" {
		if _, attached := s.Sites[active.Site]; !attached {
			return "", fmt.Errorf("delivery: the operation was admitted at site %s, which is not configured", active.Site)
		}
		return active.Site, nil
	}
	serving := s.siteOf(device.Name)
	if serving != "" && len(s.Facilities) > 0 && active.Stop == nil {
		return "", ErrSiteUnrecorded
	}
	return serving, nil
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
	// payload, and those custody still names active but this pass could not
	// deliver, and complete says every Device was reconciled and delivered
	// without error, so the rest of the sites' payloads are not needed.
	delivered []site.Assignment
	complete  bool
	// dropped is the last step report dropped for each site and Device, so
	// a report the site keeps sending is counted and logged once.
	dropped map[string]string
	// failing is, by Device, when deliveries of its running fence began to
	// fail. Now is the courier's clock, time.Now when unset.
	failing   map[string]failingDelivery
	failingMu sync.Mutex
	Now       func() time.Time
}

// Deliver sends a Device's active operation to the site it was admitted at,
// once its admission is copied to the operation's status. When the Device was
// recorded again since the admission, only a stop is sent.
func (c *Courier) Deliver(ctx context.Context, name string) (err error) {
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
	running := site.Assignment{Device: state.Namespace + "/" + state.Name, Operation: active.OperationReference, Fence: active.CurrentFence()}
	operation := kind.New()
	if err := c.Client.Get(ctx, client.ObjectKey{Namespace: c.Namespace, Name: active.Name}, operation); apierrors.IsNotFound(err) {
		c.delivered = append(c.delivered, running)
		return nil
	} else if err != nil {
		return err
	}
	status := operation.OperationStatus()
	if status.Fence != active.Fence || status.Phase == ops.PhasePending || status.Phase.Ended() {
		c.delivered = append(c.delivered, running)
		return nil
	}
	// A run the site has not started yet says why it waits. Only a kind
	// that reports steps waits so: its first step clears the reason.
	var checking, unconfigured bool
	if active.Stop == nil && len(kind.Steps) != 0 && status.Progress == nil {
		defer func() { c.decideWaiting(ctx, name, *active, err, checking, unconfigured) }()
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
	if err := c.Client.Get(ctx, client.ObjectKey{Namespace: c.Namespace, Name: name}, device); apierrors.IsNotFound(err) && active.Stop != nil {
		// The site that runs the operation is told to stop it also once the
		// Device is gone.
		device.Namespace, device.Name = c.Namespace, name
	} else if err != nil {
		return err
	}
	// An operation is delivered only for the Device it was admitted for. One
	// that a site already has stays active until its result or its deadline.
	if active.Stop == nil && custody.AdmittedForAnother(state, operation, device) {
		return nil
	}
	if installation, ok := operation.(*ops.DeviceInstallation); ok && installation.Spec.HTTPSInstall != nil {
		if refusal := c.Coordinator.CheckHTTPSInstallDispatch(ctx, device, installation); refusal != nil {
			checking = true
			if refusal.Detail != "" {
				return fmt.Errorf("%w: %s", refusal, refusal.Detail)
			}
			return refusal
		}
	}
	serving, err := c.Sites.runs(device, active)
	if err != nil || serving == "" && active.Stop == nil {
		unconfigured = true
		return err
	}
	to := []string{serving}
	if active.Stop != nil && active.Site == "" {
		to, err = c.stopAt(ctx, assignment, serving)
	}
	for _, name := range to {
		if refused := c.carriesPublicUserData(ctx, name, device, active, operation); refused != nil {
			err = errors.Join(err, fmt.Errorf("deliver to %s: %w", name, refused))
			continue
		}
		if delivered := c.Sites.Sites[name].Deliver(ctx, assignment, payload); delivered != nil {
			err = errors.Join(err, fmt.Errorf("deliver to %s: %w", name, delivered))
		}
	}
	return err
}

// waitingFailures is how long deliveries of one fence may fail before the
// run reads SiteUnavailable. One failed pass changes nothing.
const waitingFailures = time.Minute

// failingDelivery is when deliveries of a Device's fence began to fail.
type failingDelivery struct {
	fence int64
	since time.Time
}

// decideWaiting records why an admitted run the site has not started waits:
// ServerCheck while the repeated check before a customer install cannot
// decide, SiteUnavailable while its site is not configured or deliveries
// have failed for waitingFailures, and WaitingForSite once a delivery
// succeeds. The first failure's time is kept in memory only, so a restarted
// coordinator starts again from WaitingForSite. It decides a reason, never a
// phase, and a reason it cannot record is logged and left for the next pass.
func (c *Courier) decideWaiting(ctx context.Context, name string, active ops.ActiveOperation, delivered error, checking, unconfigured bool) {
	now := time.Now()
	if c.Now != nil {
		now = c.Now()
	}
	if c.Coordinator == nil {
		return
	}
	c.failingMu.Lock()
	defer c.failingMu.Unlock()
	if c.failing == nil {
		c.failing = map[string]failingDelivery{}
	}
	first, ok := c.failing[name]
	if !ok || first.fence != active.Fence {
		first = failingDelivery{fence: active.Fence, since: now}
	}
	reason, since := ops.WaitingForSite, now
	switch {
	case delivered == nil && !checking && !unconfigured:
		delete(c.failing, name)
	case checking:
		c.failing[name] = first
		reason, since = ops.WaitingServerCheck, first.since
	case unconfigured || now.Sub(first.since) >= waitingFailures:
		c.failing[name] = first
		reason, since = ops.WaitingSiteUnavailable, first.since
	default:
		c.failing[name] = first
		return
	}
	if err := c.Coordinator.SetWaiting(ctx, name, active.OperationReference, active.Fence, reason, since); err != nil {
		log.FromContext(ctx).Info("the waiting reason could not be recorded", "device", name, "operation", active.Name, "fence", active.Fence, "reason", string(reason), "error", err.Error())
	}
}

// carriesPublicUserData refuses to hand a run that sets public user-data to a
// site that reports that it does not carry it, as one does whose install
// worker was turned off since admission. It does not protect against a site
// rolled back to a build that predates the field: that build can leave an
// earlier yes in its report. Such a site refuses the assignment itself, because
// the snapshot carries a bootstrap digest. A stop installs nothing, so it is
// always delivered.
func (c *Courier) carriesPublicUserData(ctx context.Context, name string, device *inventory.Device, active *ops.ActiveOperation, operation ops.Operation) error {
	installation, ok := operation.(*ops.DeviceInstallation)
	if !ok || installation.Spec.PublicUserData == "" || active.Stop != nil {
		return nil
	}
	carries, err := c.Sites.PublicUserData(ctx, name, device)
	if err != nil {
		return fmt.Errorf("the site could not be asked whether it carries public user-data: %w", err)
	}
	if !carries {
		return errors.New("the site does not report that it carries public user-data")
	}
	return nil
}

// stopAt returns the sites to stop an operation at when custody records no
// site for it: each site that holds an unanswered assignment of the
// operation, or the serving site when none does. A site that cannot be read
// is an error, and the serving site is then not assumed to run it.
func (c *Courier) stopAt(ctx context.Context, stop site.Assignment, serving string) ([]string, error) {
	var at []string
	var failed error
	for name, remote := range c.Sites.Sites {
		holder, ok := remote.(AssignmentHolder)
		if !ok {
			continue
		}
		held, err := holder.Unanswered(ctx)
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("assignments at %s: %w", name, err))
			continue
		}
		if slices.ContainsFunc(held, func(stored site.Stored) bool {
			return stored.Device == stop.Device && stored.Result.Operation == stop.Operation && (stored.Result.Fence == stop.Stop.RunFence || stored.Result.Fence == stop.Fence)
		}) {
			at = append(at, name)
		}
	}
	if len(at) == 0 && failed == nil && serving != "" {
		at = append(at, serving)
	}
	slices.Sort(at)
	return at, failed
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
// still need one: the active operations delivered in this pass, including
// those of Devices no site serves, and the ones custody still names active
// whose object is gone, recreated or not current. It does nothing after a
// pass that failed to reconcile or deliver any Device, so a payload an
// active operation needs is never deleted. A payload custody no longer names
// active is deleted, whether or not its result was collected.
func (c *Courier) SweepPayloads(ctx context.Context) error {
	if !c.complete {
		sweepHeld.Set(1)
		return nil
	}
	sweepHeld.Set(0)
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
// the site to forget each one the coordinator accepted or found stale. A
// result from a site that neither serves its Device nor was recorded at the
// operation's admission never reaches custody: it is forgotten once stale
// and refused until then.
//
// Each site is read once for its results and its step reports. The results
// are reported first, so the step report of an operation they end is dropped.
func (c *Courier) Collect(ctx context.Context) error {
	var failed error
	names := make([]string, 0, len(c.Sites.Sites))
	for name := range c.Sites.Sites {
		names = append(names, name)
	}
	slices.Sort(names)
	for _, name := range names {
		remote := c.Sites.Sites[name]
		held, steps, err := reports(ctx, remote)
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("results from %s: %w", name, err))
			continue
		}
		for _, stored := range held {
			if stored.Device != c.Namespace+"/"+stored.Result.Device {
				failed = errors.Join(failed, fmt.Errorf("result from %s is outside its Device enrollment", name))
				continue
			}
			reporter, err := c.reporter(ctx, stored.Result.Device)
			if err != nil {
				failed = errors.Join(failed, fmt.Errorf("check result from %s for Device %s: %w", name, stored.Device, err))
				continue
			}
			if reporter != name {
				if err := c.forgetStale(ctx, name, remote, stored); err != nil {
					failed = errors.Join(failed, err)
				}
				continue
			}
			// The site names itself; the coordinator records the site it
			// asked.
			stored.Result.Site = name
			// The final step list is merged while the operation still runs,
			// so the write that ends it closes the merged record. A list the
			// coordinator drops changes nothing. A list it could not write
			// holds the result for the next pass, which reads both again.
			if len(stored.Steps) > 0 && !site.Progressing(stored.Result.Phase) {
				list := custody.SiteSteps{Device: stored.Result.Device, Operation: stored.Result.Operation, Fence: stored.Result.Fence, Steps: stored.Steps}
				if err := c.Coordinator.AcceptSteps(ctx, name, list); err != nil && !errors.Is(err, custody.ErrActivityRefused) && !apierrors.IsInvalid(err) {
					failed = errors.Join(failed, fmt.Errorf("step list from %s for Device %s: %w", name, stored.Device, err))
					continue
				} else if err != nil {
					log.FromContext(ctx).V(1).Info("final step list dropped", "site", name, "device", stored.Result.Device, "operation", stored.Result.Operation.Name, "reason", err.Error())
				}
			}
			if err := c.Coordinator.AcceptResult(ctx, stored.Result); err != nil && !errors.Is(err, custody.ErrStaleFence) {
				failed = errors.Join(failed, err)
				continue
			}
			if err := remote.Forget(ctx, stored); err != nil {
				failed = errors.Join(failed, err)
			}
		}
		if err := c.collectSteps(ctx, name, steps); err != nil {
			failed = errors.Join(failed, err)
		}
	}
	return failed
}

// reports reads what a site holds for the coordinator: its results, and the
// step reports of a site that makes them.
func reports(ctx context.Context, remote Site) ([]site.Stored, []custody.SiteActivity, error) {
	if reporter, ok := remote.(StepReporter); ok {
		return reporter.Reports(ctx)
	}
	held, err := remote.Results(ctx)
	return held, nil, err
}

// collectSteps copies the site's step reports to the operations' status. A
// report from a site that is not the operation's reporter is dropped. A
// dropped report changes nothing and is not an error.
func (c *Courier) collectSteps(ctx context.Context, name string, reports []custody.SiteActivity) error {
	var failed error
	if c.dropped == nil {
		c.dropped = map[string]string{}
	}
	prefix := name + "/"
	seen := map[string]bool{}
	for _, report := range reports {
		seen[prefix+report.Device] = true
		site, err := c.reporter(ctx, report.Device)
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("check step report from %s for Device %s: %w", name, report.Device, err))
			continue
		}
		err = errors.New("the site is not the Device's reporter")
		if site == name {
			err = c.Coordinator.AcceptActivity(ctx, name, report)
		}
		switch {
		case err == nil:
		case errors.Is(err, custody.ErrActivityRefused), site != name, apierrors.IsInvalid(err):
			// Progress is never worth failing the pass: a status the API server
			// rejects, such as a step an older CRD does not list, is dropped.
			key := fmt.Sprintf("%s/%d/%d/%d", report.Operation.Name, report.Fence, report.Series.Unix(), report.Sequence)
			if c.dropped[prefix+report.Device] == key {
				continue
			}
			c.dropped[prefix+report.Device] = key
			droppedSteps.WithLabelValues(report.Operation.Kind).Inc()
			log.FromContext(ctx).V(1).Info("step report dropped", "site", name, "device", report.Device, "operation", report.Operation.Name, "step", report.Step, "sequence", report.Sequence, "reason", err.Error())
		default:
			failed = errors.Join(failed, fmt.Errorf("step report from %s for Device %s: %w", name, report.Device, err))
		}
	}
	for key := range c.dropped {
		if strings.HasPrefix(key, prefix) && !seen[key] {
			delete(c.dropped, key)
		}
	}
	return failed
}

// reporter returns the one site whose results custody accepts for the
// Device: the site its active operation was admitted at, or else the site
// serving the Device.
func (c *Courier) reporter(ctx context.Context, device string) (string, error) {
	active, err := c.active(ctx, device)
	if err != nil {
		return "", err
	}
	if active != nil && active.Site != "" {
		return active.Site, nil
	}
	return c.Sites.siteOf(device), nil
}

// RelayEndpoint returns the relay endpoint for the session that runs on the
// Device: the one that the site running it reports, also after the Device
// moved. The Fleet provider for Metal copies it to a customer's session.
func (c *Courier) RelayEndpoint(ctx context.Context, device *inventory.Device) (string, bool, error) {
	name, err := c.reporter(ctx, device.Name)
	if err != nil {
		return "", false, err
	}
	return c.Sites.relayEndpoint(ctx, name, device)
}

func (c *Courier) active(ctx context.Context, device string) (*ops.ActiveOperation, error) {
	state := &ops.DeviceCustody{}
	if err := c.Coordinator.Client.Get(ctx, client.ObjectKey{Namespace: c.Namespace, Name: device}, state); err != nil {
		return nil, client.IgnoreNotFound(err)
	}
	return state.Spec.ActiveOperation, nil
}

// AssignmentHolder is implemented by a site that keeps each assignment until
// the coordinator answers it, such as the federation hub.
type AssignmentHolder interface {
	// Unanswered returns the operation and the fence of each assignment that
	// has no answer.
	Unanswered(ctx context.Context) ([]site.Stored, error)
}

// Retire answers each assignment that a site still holds for a Device
// another site now serves, once custody ended its operation. A restarted
// site process then does not recover it on a server that is no longer its
// own. The site that serves the Device keeps its assignments, because a
// recovery there can undo what an ended operation left on the server.
func (c *Courier) Retire(ctx context.Context) error {
	if len(c.Sites.Sites) < 2 {
		return nil
	}
	var failed error
	for name, remote := range c.Sites.Sites {
		holder, ok := remote.(AssignmentHolder)
		if !ok {
			continue
		}
		held, err := holder.Unanswered(ctx)
		if err != nil {
			failed = errors.Join(failed, fmt.Errorf("assignments at %s: %w", name, err))
			continue
		}
		for _, stored := range held {
			serving := c.Sites.siteOf(stored.Result.Device)
			if stored.Device != c.Namespace+"/"+stored.Result.Device || serving == "" || serving == name {
				continue
			}
			active, err := c.active(ctx, stored.Result.Device)
			if err == nil && (active == nil || (active.Site != name && active.OperationReference != stored.Result.Operation)) {
				err = remote.Forget(ctx, stored)
			}
			if err != nil {
				failed = errors.Join(failed, fmt.Errorf("retire an assignment for Device %s at %s: %w", stored.Device, name, err))
			}
		}
	}
	return failed
}

func (c *Courier) forgetStale(ctx context.Context, name string, remote Site, stored site.Stored) error {
	stale, err := c.Coordinator.ResultStale(ctx, stored.Result)
	if err != nil {
		return fmt.Errorf("check result from %s for Device %s: %w", name, stored.Device, err)
	}
	if !stale {
		return fmt.Errorf("result from %s is outside its Device enrollment", name)
	}
	forget := remote.Forget
	if answerer, ok := remote.(Answerer); ok {
		forget = answerer.Answer
	}
	if err := forget(ctx, stored); err != nil {
		return fmt.Errorf("forget stale result from %s for Device %s: %w", name, stored.Device, err)
	}
	return nil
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
	// waiting is, by Device name, the last settled outcome with operations
	// that wait for a site. A Device that cannot be reconciled keeps its own.
	waiting map[string]custody.Outcome
}

// maxSteps bounds the reconciles of one Device in one pass.
const maxSteps = 32

// Pass reconciles each Device until it settles, delivers, and collects.
func (l *Loop) Pass(ctx context.Context) error {
	ctx = custody.WithEventBudget(ctx)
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
	failed := l.Courier.Sites.Locate(ctx, l.Client, devices.Items)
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
	maps.DeleteFunc(l.waiting, func(name string, _ custody.Outcome) bool { return !names[name] })
	l.exportWaiting()
	if err := l.Courier.Collect(ctx); err != nil {
		failed = errors.Join(failed, err)
	}
	if err := l.Courier.Retire(ctx); err != nil {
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
	if failed == nil {
		lastPass.Set(float64(time.Now().Unix()))
	}
	return failed
}

// Settle reconciles one Device until a reconcile changes nothing.
func (l *Loop) Settle(ctx context.Context, name string) error {
	for range maxSteps {
		outcome, err := l.Coordinator.Reconcile(ctx, name)
		if err != nil && !errors.Is(err, custody.ErrHeldMarkDropped) {
			return err
		}
		if err != nil || !outcome.Changed {
			l.recordWaiting(name, outcome)
			return err
		}
	}
	return nil
}

func (l *Loop) recordWaiting(name string, outcome custody.Outcome) {
	if outcome.WaitingForSite == 0 {
		delete(l.waiting, name)
		return
	}
	if l.waiting == nil {
		l.waiting = map[string]custody.Outcome{}
	}
	l.waiting[name] = outcome
}

func (l *Loop) exportWaiting() {
	var count int
	var oldest time.Time
	for _, outcome := range l.waiting {
		if count == 0 || outcome.WaitingSince.Before(oldest) {
			oldest = outcome.WaitingSince
		}
		count += outcome.WaitingForSite
	}
	waitingForSite.Set(float64(count))
	if count == 0 {
		oldestWaitingForSite.Set(0)
		return
	}
	oldestWaitingForSite.Set(float64(oldest.Unix()))
}

// Run makes passes until the context ends. It then reports no operation
// waiting for a site and no completed pass, because another coordinator may
// lead.
func (l *Loop) Run(ctx context.Context) error {
	defer func() {
		l.waiting = nil
		l.exportWaiting()
		lastPass.Set(0)
	}()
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
