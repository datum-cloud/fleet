// Package redfishwork runs DeviceInstallation and DeviceWipe over Redfish
// behind the site worker contract. It ports the phases of the Redfish
// executor: power off, arm a one-time boot, power on once, then observe the
// console receipt and, for a network boot, the boot server's delivery
// evidence. Each effect is a journaled step; the framework owns the fence,
// journal, credential, pin, identity and deadline.
//
// Increment B is inert: the old executor in internal/redfish keeps running
// the existing lifecycle until the cutover in Increment C deletes it.
package redfishwork

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/bootnet"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
	"go.datum.net/fleet/internal/site/burnin"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// Kind-specific refusal reasons. Each ends the operation Failed with nothing
// sent.
// They are declared on the DeviceInstallation and DeviceWipe kinds as raised
// by the worker.
const (
	ReasonUnsupportedTarget = custody.ReasonTargetUnsupported
	ReasonTargetDisks       = custody.ReasonTargetDisks
	ReasonInputs            = custody.ReasonInputsUnreadable
)

// phase is one boot of the server.
type phase struct{ name, boot, marker, mode string }

var (
	installPhases = []phase{{"installer", "Pxe", "FLEET-INSTALLED:", "install"}, {"disk", "Hdd", "FLEET-DISK-BOOT:", ""}}
	wipePhases    = []phase{{"wipe", "Pxe", "FLEET-WIPED:", "wipe"}}
)

// Config is what both kinds read at the site.
type Config struct {
	BurnInReceipt           ReceiptReader
	RuntimeHandoff          RuntimeHandoff
	fixtureRuntimeTransport bool
	BootScope               string
	BootSubnetID            uint32
	DHCPBaseRevision        string
	fixtureSeeds            bool // Enabled only by in-package tests; never configurable by a deployment.

	// ConsoleRoot holds each target's serial console capture.
	ConsoleRoot string
	// BootRoot holds the boot server's per-operation delivery evidence.
	BootRoot string
	// Poll is how often the kinds observe the server. It defaults to two
	// seconds.
	Poll time.Duration
	// OffGrace bounds how long the server may stay off without its receipt,
	// and Outage how long the BMC may be unreadable while a phase runs.
	OffGrace, Outage time.Duration
	// BootWindow bounds how long a network boot admission stays open.
	BootWindow time.Duration
	// PowerOffBound bounds how long the server may take to power off. It
	// defaults to five minutes.
	PowerOffBound time.Duration
	// Synced means the site's DHCP is synchronized: a network boot waits
	// until DHCP applied the boot NIC's reservation, and the operation ends
	// only once every expected DHCP instance reported it withdrawn.
	Synced bool
	// DHCPInstances is the enrollment's expected DHCP instance set. Only
	// their reports count, and withdrawal needs every one of them.
	DHCPInstances []string
	// MediaCA is the certificate the site trusts for the central media
	// service, in PEM. The worker verifies the service with it, and the
	// config medium carries it so the installed OS verifies the service
	// when it posts its report. Empty means the site cannot use virtual
	// media.
	MediaCA []byte
	// ReportFrom is where the media service sees the site's installed
	// servers post their first-boot reports from. A window takes no report
	// from elsewhere. A site without it cannot use virtual media.
	ReportFrom []netip.Prefix
	// ReportOrigin is the media service as the site's installed servers
	// reach it to post their reports, as https://IP:port, when that path
	// differs from the recorded media service, such as through a relay that
	// keeps each report's source address. Empty means the media service.
	ReportOrigin string
	// Artifacts holds the image's pinned artifacts and their manifest. A
	// virtual media installation derives its boot medium from them.
	Artifacts string
	// ContactQuiet replaces contactQuiet, the least time after an admission
	// was published before withdrawal can be proven. Tests shorten it.
	ContactQuiet time.Duration
	Now          func() time.Time
}

func (c Config) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c Config) durations() (poll, offGrace, outage, window time.Duration) {
	poll, offGrace, outage, window = c.Poll, c.OffGrace, c.Outage, c.BootWindow
	if poll <= 0 {
		poll = 2 * time.Second
	}
	if offGrace <= 0 {
		offGrace = 30 * time.Second
	}
	if outage <= 0 {
		outage = 5 * time.Minute
	}
	if window <= 0 {
		window = 20 * time.Minute
	}
	return
}

// Installation is the DeviceInstallation worker.
type Installation struct{ Config }

// Wipe is the DeviceWipe worker.
type Wipe struct{ Config }

var (
	_ site.Kind = Installation{}
	_ site.Kind = Wipe{}
)

// conn is the Redfish connection the site prepared. Check refuses any other.
func conn(work *site.Work) *site.RedfishConnection {
	connection, _ := work.Connection.(*site.RedfishConnection)
	return connection
}

func (k Installation) Check(ctx context.Context, work *site.Work) *custody.Refusal {
	if conn(work) == nil {
		return &custody.Refusal{Reason: ReasonUnsupportedTarget, Message: "this site does not reach the server over Redfish"}
	}
	var spec ops.DeviceInstallationSpec
	if err := json.Unmarshal(work.Inputs, &spec); err != nil {
		return &custody.Refusal{Reason: ReasonInputs, Message: "the admitted inputs are not a DeviceInstallation spec"}
	}
	if spec.RuntimeV2 != nil {
		return &custody.Refusal{Reason: ReasonUnsupportedTarget, Message: ErrRuntimeInstallerTransportUnavailable.Error()}
	}
	if input := spec.RuntimeNetwork; input != nil {
		if !k.fixtureRuntimeTransport {
			return &custody.Refusal{Reason: ReasonUnsupportedTarget, Message: ErrRuntimeInstallerTransportUnavailable.Error()}
		}
		if k.RuntimeHandoff == nil || !k.Synced || len(k.DHCPInstances) != 1 || k.DHCPBaseRevision == "" || k.BootScope == "" || k.BootSubnetID == 0 || input.Scope == k.BootScope || input.SubnetID == k.BootSubnetID || input.Interface != spec.BootInterface || spec.Delivery.Method != ops.DeliveryNetworkBoot || spec.BootNetwork == nil {
			return &custody.Refusal{Reason: ReasonUnsupportedTarget, Message: "runtime handoff requires scoped DHCP and the enrolled network transition and authenticated proof adapters"}
		}
		if spec.Bootstrap != nil {
			return &custody.Refusal{Reason: custody.ReasonBootstrapUnsupported, Message: "runtime proof profile does not verify customer bootstrap data"}
		}
		if input.Firmware != strings.ToLower(conn(work).System.BootMode) {
			return &custody.Refusal{Reason: custody.ReasonImageIncompatible, Message: "runtime installer firmware differs from current server mode"}
		}
	}
	if spec.Bootstrap != nil && !k.fixtureSeeds {
		return &custody.Refusal{Reason: custody.ReasonBootstrapUnsupported, Message: "federated customer seeds are disabled"}
	}
	// Firmware settings can change after allocation: read the mode the
	// server boots in now.
	if mode := conn(work).System.BootMode; mode == "" || !contains(spec.Image.FirmwareModes, mode) {
		return &custody.Refusal{Reason: custody.ReasonImageIncompatible, Message: "the image does not list the server's current firmware mode"}
	}
	method, ok := k.method(spec.Delivery.Method)
	if !ok {
		return &custody.Refusal{Reason: custody.ReasonDeliveryInputs, Message: "this site runs no worker for the delivery method"}
	}
	return method.check(ctx, work, spec)
}

// deliveryMethod is one boot delivery method behind the install contract.
// The framework owns the fence, the journal and the result; power and
// evidence are the same for every method. Each method checks its inputs
// before anything is sent, then prepares its delivery under the fence,
// verifies what booted, and proves its delivery path closed before the
// installation can succeed.
type deliveryMethod interface {
	check(ctx context.Context, work *site.Work, spec ops.DeviceInstallationSpec) *custody.Refusal
	install(ctx context.Context, work *site.Work, spec ops.DeviceInstallationSpec) ([]ops.StepEvidence, error)
}

// networkBoot is the network boot method: a boot admission for the boot
// NIC, a network-booted installer, and, at a synchronized site, proof that
// DHCP withdrew the reservation.
type networkBoot struct{ Config }

func (m networkBoot) check(_ context.Context, work *site.Work, spec ops.DeviceInstallationSpec) *custody.Refusal {
	if refusal := custody.OnlyNetworkBoot(spec.Delivery); refusal != nil {
		return refusal
	}
	if len(spec.Image.Downloads) > 0 {
		return &custody.Refusal{Reason: ReasonUnsupportedTarget, Message: "this site's network boot passes no pinned downloads to the installer"}
	}
	if refusal := m.checkBootNetwork(work, spec.BootNetwork); refusal != nil {
		return refusal
	}
	return checkTarget(work, spec.TargetDisks, installPhases)
}

func (m networkBoot) install(ctx context.Context, work *site.Work, _ ops.DeviceInstallationSpec) ([]ops.StepEvidence, error) {
	return m.run(ctx, work, installPhases)
}

// virtualMedia is the virtual media method: a fenced media window, the BMC
// mounting the boot and config media, the install report from the config
// medium's token, and proof from the BMC and the media service that no
// medium, override or window remains.
type virtualMedia struct{ Config }

func (m virtualMedia) check(ctx context.Context, work *site.Work, spec ops.DeviceInstallationSpec) *custody.Refusal {
	if spec.Bootstrap != nil {
		return &custody.Refusal{Reason: custody.ReasonBootstrapUnsupported, Message: "virtual media cannot deliver the admitted customer seed"}
	}
	return m.checkMedia(ctx, work, spec)
}

func (m virtualMedia) install(ctx context.Context, work *site.Work, spec ops.DeviceInstallationSpec) ([]ops.StepEvidence, error) {
	return m.runMedia(ctx, work, spec)
}

func (k Installation) method(method ops.DeliveryMethod) (deliveryMethod, bool) {
	switch method {
	case ops.DeliveryNetworkBoot:
		return networkBoot{k.Config}, true
	case ops.DeliveryVirtualMedia:
		return virtualMedia{k.Config}, true
	}
	return nil, false
}

func (k Wipe) Check(_ context.Context, work *site.Work) *custody.Refusal {
	if conn(work) == nil {
		return &custody.Refusal{Reason: ReasonUnsupportedTarget, Message: "this site does not reach the server over Redfish"}
	}
	var spec ops.DeviceWipeSpec
	if err := json.Unmarshal(work.Inputs, &spec); err != nil {
		return &custody.Refusal{Reason: ReasonInputs, Message: "the admitted inputs are not a DeviceWipe spec"}
	}
	if conn(work).Target.DiskBytes <= 0 {
		return &custody.Refusal{Reason: ReasonTargetDisks, Message: "the site's enrollment records no disk size to verify the wipe against"}
	}
	if refusal := k.checkBootNetwork(work, spec.BootNetwork); refusal != nil {
		return refusal
	}
	names, ok := spec.OverwriteDrives()
	if !ok {
		return &custody.Refusal{Reason: ReasonUnsupportedTarget, Message: "this site cleans only by overwriting every planned drive and reading it back"}
	}
	return checkTarget(work, names, wipePhases)
}

// checkBootNetwork requires a boot address exactly at a synchronized site,
// and the boot NIC's MAC from Device inventory, which the admission snapshot
// carries.
func (c Config) checkBootNetwork(work *site.Work, network *ops.BootNetworkInput) *custody.Refusal {
	switch {
	case c.Synced && network == nil:
		return &custody.Refusal{Reason: custody.ReasonBootNetworkRequired, Message: "this site's DHCP is synchronized, so a network boot needs a boot address"}
	case !c.Synced:
		if refusal := custody.NoBootNetwork(network); refusal != nil {
			return refusal
		}
	}
	if _, ok := bootnet.NormalizeMAC(work.Snapshot.BootMACAddress); !ok {
		return &custody.Refusal{Reason: ReasonUnsupportedTarget, Message: "the admission snapshot records no boot NIC MAC"}
	}
	if network != nil {
		if address, err := netip.ParseAddr(network.Address); err != nil || !address.Is4() || address.String() != network.Address {
			return &custody.Refusal{Reason: ReasonInputs, Message: "the boot address is not one IPv4 host address"}
		}
	}
	return nil
}

// bootAddress is the admitted boot address, or empty.
func bootAddress(work *site.Work) string {
	var inputs struct {
		BootNetwork *ops.BootNetworkInput `json:"bootNetwork"`
	}
	if json.Unmarshal(work.Inputs, &inputs) != nil || inputs.BootNetwork == nil {
		return ""
	}
	address, _ := bootnet.HostAddress(inputs.BootNetwork.Address)
	return address
}

// checkTarget requires the one enrolled disk and every capability the phases
// use. Target disks stay a site-local enrollment fact: the site enrolls one
// disk per server, named disk-0.
func checkTarget(work *site.Work, disks []string, phases []phase) *custody.Refusal {
	if len(disks) != 1 || disks[0] != "disk-0" {
		return &custody.Refusal{Reason: ReasonTargetDisks, Message: "the site enrolls exactly one disk, disk-0"}
	}
	if conn(work).Target.Console == "" {
		return &custody.Refusal{Reason: ReasonUnsupportedTarget, Message: "the site's enrollment names no console for receipts"}
	}
	for _, ph := range phases {
		if !contains(conn(work).System.BootTargets, ph.boot) {
			return &custody.Refusal{Reason: ReasonUnsupportedTarget, Message: "the system does not offer boot override " + ph.boot}
		}
	}
	if !conn(work).System.OffersOnce() {
		return &custody.Refusal{Reason: ReasonUnsupportedTarget, Message: "the system does not offer a one-time boot override"}
	}
	for _, need := range []string{"On", "ForceOff"} {
		if !contains(conn(work).System.ResetTypes, need) {
			return &custody.Refusal{Reason: ReasonUnsupportedTarget, Message: "the system does not offer reset " + need}
		}
	}
	return nil
}

func contains(list []string, value string) bool {
	for _, item := range list {
		if item == value {
			return true
		}
	}
	return false
}

func (k Installation) Run(ctx context.Context, work *site.Work) (any, error) {
	var spec ops.DeviceInstallationSpec
	if err := json.Unmarshal(work.Inputs, &spec); err != nil {
		return nil, &custody.Refusal{Reason: ReasonInputs, Message: "the admitted inputs are not a DeviceInstallation spec"}
	}
	if spec.RuntimeV2 != nil || (spec.RuntimeNetwork != nil && !k.fixtureRuntimeTransport) {
		return nil, ErrRuntimeInstallerTransportUnavailable
	}
	method, ok := k.method(spec.Delivery.Method)
	if !ok {
		return nil, &custody.Refusal{Reason: custody.ReasonDeliveryInputs, Message: "this site runs no worker for the delivery method"}
	}
	steps, err := method.install(ctx, work, spec)
	if err != nil {
		return nil, err
	}
	evidence := ops.InstallationEvidence{Steps: steps}
	if spec.RuntimeNetwork != nil {
		for _, name := range []string{"runtime-network-transition", "runtime-authenticated"} {
			at, done := work.JournaledAt(name)
			if !done {
				return nil, errors.New("runtime success lacks journaled handoff proof")
			}
			evidence.Steps = append(evidence.Steps, ops.StepEvidence{Name: name, CompletedAt: metaNow(at)})
		}
	}
	if payload := work.Bootstrap(); payload != nil {
		evidence.InstallerVerifiedBootstrap = payload.Digest
	}
	return evidence, nil
}

func (k Wipe) Run(ctx context.Context, work *site.Work) (any, error) {
	steps, err := k.run(ctx, work, wipePhases)
	if err != nil {
		return nil, err
	}
	return ops.WipeEvidence{Steps: steps, WipedDisks: []string{"disk-0"}}, nil
}

// powerOn is the journaled payload of a power-on step.
type powerOn struct {
	RequestedAt time.Time `json:"requestedAt"`
}

// Boot is one operation's boot admission. The boot server serves a network
// boot only while an admission is open and its fence is still the Device's
// stored fence.
type Boot struct {
	Purpose   BootPurpose `json:"purpose,omitempty"`
	Scope     string      `json:"scope,omitempty"`
	SubnetID  uint32      `json:"subnetID,omitempty"`
	Operation string      `json:"operation"`
	Fence     int64       `json:"fence"`
	Mode      string      `json:"mode"`
	MAC       string      `json:"mac"`
	// Address is the admitted boot address at a synchronized site. The
	// reservation feed publishes MAC and Address while the boot is open.
	Address string `json:"address,omitempty"`
	Receipt string `json:"receipt"`
	Token   string `json:"token"`
	// Created is when the admission was created; DHCP reports before it
	// are not this operation's.
	Created time.Time `json:"created"`
	// Published is the worker's clock read after the admission was first
	// stored, before any network boot it admits. Every feed issued after it
	// carries the reservation while the admission is open. Created is not
	// enough: the clock is read before the admission is stored, so a feed
	// issued between the two lacks the reservation without proving it gone.
	Published time.Time `json:"published,omitempty"`
	Expires   time.Time `json:"expires"`
	// DurationSeconds is how long a burn-in image runs. Other modes omit it.
	DurationSeconds int64 `json:"durationSeconds,omitempty"`
	// Phase is the network-booting phase, set while it may boot.
	Phase  string `json:"phase,omitempty"`
	Closed bool   `json:"closed,omitempty"`
	// Seed is the operation's bootstrap seed archive, served only while the
	// admission is open and dropped when it closes.
	Seed []byte `json:"seed,omitempty"`
}

const bootRecords = "boot"

type BootPurpose string

const BootPurposeRuntimeInstaller BootPurpose = "protected-runtime-installer"
const BootPurposeRuntimeInstallerV2 BootPurpose = "protected-runtime-installer-v3"

var ErrRuntimeInstallerTransportUnavailable = errors.New("trusted runtime installer transport is not implemented")

func legacyBoot(store *site.Store, device string, boot Boot) bool {
	if boot.Purpose != "" {
		return false
	}
	for _, namespace := range []string{"runtime-admissions", "runtime-admissions-v2", runtimeAdmissionsLegacyV3, runtimeAdmissionsV2} {
		var admission site.Assignment
		found, err := store.GetRecord(device, namespace, boot.Operation, &admission)
		if err != nil || found {
			return false
		}
	}
	return true
}

var _ site.Scrubber = Installation{}

// Scrub drops the seed from every boot admission of the Device below the
// fence, however its install ended.
func (Installation) Scrub(store *site.Store, device string, below int64) error {
	records, err := store.Records(bootRecords)
	if err != nil {
		return err
	}
	for _, record := range records {
		var boot Boot
		if record.Device != device || json.Unmarshal(record.Data, &boot) != nil || boot.Fence >= below || len(boot.Seed) == 0 {
			continue
		}
		boot.Seed = nil
		if err := store.RewriteRecord(device, bootRecords, record.Name, boot); err != nil {
			return err
		}
	}
	return nil
}

// boot reads the operation's boot admission, creating it once. The receipt is
// fixed before any boot, so a replay waits for the same receipt.
func (c Config) boot(ctx context.Context, work *site.Work, mode string) (Boot, error) {
	store := work.Store()
	var boot Boot
	found, err := store.GetRecord(work.Device, bootRecords, work.Key(), &boot)
	if err != nil || found {
		return boot, err
	}
	receipt, token := make([]byte, 32), make([]byte, 32)
	if _, err := rand.Read(receipt); err != nil {
		return boot, err
	}
	if _, err := rand.Read(token); err != nil {
		return boot, err
	}
	_, _, _, window := c.durations()
	mac, _ := bootnet.NormalizeMAC(work.Snapshot.BootMACAddress)
	boot = Boot{Operation: work.Key(), Fence: work.Fence, Mode: mode, MAC: mac, Address: bootAddress(work), Receipt: hex.EncodeToString(receipt), Token: hex.EncodeToString(token), Created: c.now().UTC(), Expires: c.now().Add(window).UTC()}
	boot.Scope, boot.SubnetID = c.BootScope, c.BootSubnetID
	if payload := work.Bootstrap(); payload != nil && mode == "install" {
		if boot.Seed, err = site.SeedArchive(payload, "fleet-"+Key(work.Key())); err != nil {
			return boot, err
		}
	}
	if boot.Address != "" {
		// Publishing the reservation is an effect: from here on the
		// operation can no longer end Failed, so its boot address is kept
		// until withdrawal is proven.
		if err := work.Step(ctx, site.Step{Name: "boot-reservation", Send: func(context.Context) error { return nil }, Idempotent: true}); err != nil {
			return boot, err
		}
	}
	return boot, store.PutRecord(work.Device, work.Fence, bootRecords, work.Key(), boot)
}

func closeBoot(boot *Boot) { boot.Phase, boot.Closed, boot.Seed = "", true, nil }

func (c Config) saveBoot(work *site.Work, boot Boot) error {
	return work.Store().PutRecord(work.Device, work.Fence, bootRecords, work.Key(), boot)
}

func (c Config) run(ctx context.Context, work *site.Work, phases []phase) ([]ops.StepEvidence, error) {
	var spec ops.DeviceInstallationSpec
	if json.Unmarshal(work.Inputs, &spec) != nil || spec.RuntimeV2 != nil {
		return nil, ErrRuntimeInstallerTransportUnavailable
	}
	if input := runtimeInput(work); input != nil {
		if !c.fixtureRuntimeTransport {
			return nil, ErrRuntimeInstallerTransportUnavailable
		}
		if c.RuntimeHandoff == nil {
			return nil, errors.New("runtime enrollment adapter missing")
		}
		if err := work.Step(ctx, site.Step{Name: "runtime-enrollment-prepare", Payload: *input, Idempotent: true, Send: func(ctx context.Context) error { return c.RuntimeHandoff.Prepare(ctx, work) }}); err != nil {
			return nil, err
		}
	}
	mode := phases[0].mode
	boot, err := c.boot(ctx, work, mode)
	if err != nil {
		return nil, err
	}
	// A worker stopped at its deadline closes its admission: nothing can
	// resume the operation, so nothing may boot the server from it. A worker
	// stopped from outside leaves it open for its replacement.
	defer func() {
		if mode != "" && site.DeadlinePassed(ctx) && !boot.Closed {
			closeBoot(&boot)
			_ = c.saveBoot(work, boot)
		}
	}()
	var evidence []ops.StepEvidence
	for _, ph := range phases {
		// A phase verified by an earlier worker is done; resume after it.
		if at, done := work.JournaledAt(ph.name + "-verified"); done {
			evidence = append(evidence, ops.StepEvidence{Name: ph.name, CompletedAt: metaNow(at)})
			continue
		}
		if ph.name == "disk" && runtimeInput(work) != nil {
			if err := c.prepareRuntime(ctx, work, boot); err != nil {
				return nil, err
			}
		}
		// The boot admission is checked only before this phase's boot is
		// requested; a resumed worker whose boot already began observes it.
		requested := work.Journaled(ph.name + "-power-on")
		// Power off and arm the one-time override. Both are safe to send
		// again: no boot of this phase has been requested yet.
		if err := work.Step(ctx, site.Step{Name: ph.name + "-power-off", Send: func(ctx context.Context) error { return c.powerOff(ctx, work) }, Idempotent: true}); err != nil {
			return nil, err
		}
		if ph.mode != "" && !requested {
			if boot.Closed || !c.now().Before(boot.Expires) {
				return nil, errors.New("boot admission expired or closed before the network boot")
			}
		}
		if err := work.Step(ctx, site.Step{Name: ph.name + "-arm", Send: func(ctx context.Context) error { return conn(work).SetBootOnce(ctx, ph.boot) }, Idempotent: true}); err != nil {
			return nil, err
		}
		if ph.mode != "" {
			boot.Phase = ph.name
			// c.boot stored the admission, so this read follows it.
			if boot.Published.IsZero() {
				boot.Published = c.now().UTC()
			}
			if err := c.saveBoot(work, boot); err != nil {
				return nil, err
			}
		}
		if ph.mode != "" && c.Synced && !requested {
			if err := c.awaitReservation(ctx, boot); err != nil {
				return nil, err
			}
		}
		// Power on is sent once. After a crash or lost response it is
		// observed: any sign that the boot began counts, and no sign leaves
		// the outcome unknown rather than sending it again.
		if err := work.Step(ctx, site.Step{
			Name:    ph.name + "-power-on",
			Payload: powerOn{RequestedAt: c.now().UTC()},
			Send:    func(ctx context.Context) error { return conn(work).Reset(ctx, "On") },
			Observe: func(ctx context.Context, _ json.RawMessage) (bool, error) { return c.started(ctx, work, boot, ph) },
		}); err != nil {
			return nil, err
		}
		if err := c.complete(ctx, work, boot, ph); err != nil {
			return nil, err
		}
		if ph.mode != "" {
			closeBoot(&boot)
			if err := c.saveBoot(work, boot); err != nil {
				return nil, err
			}
		}
		// Journal the verified phase, so a resumed worker skips it.
		if err := work.Step(ctx, site.Step{Name: ph.name + "-verified", Send: func(context.Context) error { return nil }, Idempotent: true}); err != nil {
			return nil, err
		}
		evidence = append(evidence, ops.StepEvidence{Name: ph.name, CompletedAt: metaNow(c.now())})
	}
	if c.Synced {
		if err := c.awaitWithdrawal(ctx, work.Store(), work.Device, boot); err != nil {
			return nil, err
		}
	}
	return evidence, nil
}

// defaultPowerOffBound is how long the server may take to power off, as the
// old executor allowed.
const defaultPowerOffBound = 5 * time.Minute

func (c Config) powerOff(ctx context.Context, work *site.Work) error {
	poll, _, _, _ := c.durations()
	requested := false
	bound := c.PowerOffBound
	if bound <= 0 {
		bound = defaultPowerOffBound
	}
	deadline := c.now().Add(bound)
	for {
		power, err := conn(work).Observe(ctx)
		if err != nil {
			return err
		}
		if power.State == "Off" {
			return nil
		}
		if !requested {
			// A slow or lost ForceOff is observed, not trusted.
			if err := conn(work).Reset(ctx, "ForceOff"); errors.Is(err, redfish.ErrUnauthorized) || errors.Is(err, redfish.ErrUnsupported) {
				return err
			}
			requested = true
		}
		if c.now().After(deadline) {
			return errors.New("the server did not power off")
		}
		if err := sleep(ctx, poll); err != nil {
			return err
		}
	}
}

// started reports whether a requested boot may have begun: power not off,
// the override consumed, a receipt, or a boot delivery.
func (c Config) started(ctx context.Context, work *site.Work, boot Boot, ph phase) (bool, error) {
	power, err := conn(work).Observe(ctx)
	if err != nil {
		return false, err
	}
	seen, err := c.receipts(ctx, work, boot, ph)
	if err != nil {
		return false, err
	}
	delivered := ph.mode != "" && c.deliveries(work)["admitted boot.ipxe"]
	return power.State != "Off" || power.OverrideEnabled != "Once" || power.OverrideTarget != ph.boot || seen > 0 || delivered, nil
}

// complete waits for exactly one receipt for this operation and the server
// off again. The BMC may be unreadable for a bounded time.
func (c Config) complete(ctx context.Context, work *site.Work, boot Boot, ph phase) error {
	if input := runtimeInput(work); input != nil {
		return c.completeRuntime(ctx, work, *input, ph.name)
	}
	poll, offGrace, outage, _ := c.durations()
	var offSince, failingSince time.Time
	var absence burnin.Absence
	for {
		power, err := conn(work).Observe(ctx)
		switch {
		case errors.Is(err, redfish.ErrIdentity):
			return err
		case err != nil:
			if failingSince.IsZero() {
				failingSince = c.now()
			}
			if c.now().Sub(failingSince) > outage {
				return fmt.Errorf("the BMC was unreadable while %s ran: %w", ph.name, err)
			}
		default:
			failingSince = time.Time{}
			at := work.Store().Now()
			seen, err := c.receipts(ctx, work, boot, ph)
			if err != nil {
				return err
			}
			if ph.name == burnInPhase.name {
				if err := absence.Observe(work, at, seen); err != nil {
					return err
				}
			}
			if power.State == "Off" {
				if seen == 1 {
					if ph.mode != "" {
						if err := c.verifyDelivery(work, len(boot.Seed) > 0); err != nil {
							return err
						}
					}
					// The installer read the seed back from the target disk
					// and reported its salted digest.
					if ph.name == "installer" && work.Bootstrap() != nil {
						return c.verifyBootstrap(work, boot)
					}
					return nil
				}
				if offSince.IsZero() {
					offSince = c.now()
				}
				if c.now().Sub(offSince) > offGrace {
					return fmt.Errorf("the server powered off without the %s receipt", ph.name)
				}
			} else {
				offSince = time.Time{}
			}
		}
		if err := sleep(ctx, poll); err != nil {
			return err
		}
	}
}

// receipts counts exact receipt lines for this operation on the console.
// More than one means the phase ran twice, which never succeeds.
func (c Config) receipts(ctx context.Context, work *site.Work, boot Boot, ph phase) (int, error) {
	if c.BurnInReceipt != nil {
		if ph.name != burnInPhase.name {
			return 0, errors.New("physical receipts support only burn-in")
		}
		result, err := c.retainedReceipt(ctx, work, boot)
		if err != nil || result == "" {
			return 0, err
		}
		return 1, nil
	}
	data, err := os.ReadFile(filepath.Join(c.ConsoleRoot, filepath.Base(conn(work).Target.Console)))
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	want := []string{ph.marker + boot.Receipt}
	switch ph.name {
	case "wipe":
		want[0] += ":" + strconv.FormatInt(conn(work).Target.DiskBytes, 10)
	case burnInPhase.name:
		// A burn-in receipt carries the image's result.
		want = []string{want[0] + ":passed", want[0] + ":failed"}
	}
	n := 0
	for _, line := range strings.Split(string(data), "\n") {
		if slices.Contains(want, strings.TrimSpace(line)) {
			n++
		}
	}
	if ph.name == "disk" {
		installed, err := c.receipts(ctx, work, boot, installPhases[0])
		if err != nil {
			return 0, err
		}
		if installed != 1 {
			return 0, errors.New("a disk receipt needs exactly one installer receipt")
		}
	}
	if n > 1 {
		return 0, fmt.Errorf("duplicate %s receipt: the phase ran more than once", ph.name)
	}
	return n, nil
}

// BootDirectory is where the boot server writes an operation's delivery
// evidence.
func BootDirectory(root, operationUID string) string {
	sum := sha256.Sum256([]byte(operationUID))
	return filepath.Join(root, hex.EncodeToString(sum[:])[:16])
}

func (c Config) deliveries(work *site.Work) map[string]bool {
	data, _ := os.ReadFile(filepath.Join(BootDirectory(c.BootRoot, work.Key()), "boot-delivery.log"))
	done := map[string]bool{}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) == 4 && (fields[1] == "write-complete" || fields[1] == "admitted") && strings.HasPrefix(fields[3], "bytes=") {
			done[fields[1]+" "+fields[2]] = true
		}
	}
	return done
}

// verifyBootstrap requires exactly one console line in which the installer
// reports the salted digest of the bootstrap data it read back from the
// target disk.
func (c Config) verifyBootstrap(work *site.Work, boot Boot) error {
	data, err := os.ReadFile(filepath.Join(c.ConsoleRoot, filepath.Base(conn(work).Target.Console)))
	if err != nil {
		return err
	}
	want, n := site.BootstrapLine(boot.Receipt, work.Bootstrap().Digest), 0
	for _, line := range strings.Split(string(data), "\n") {
		if strings.TrimSpace(line) == want {
			n++
		}
	}
	if n != 1 {
		return errors.New("the installer did not verify the admitted bootstrap data on disk")
	}
	return nil
}

func (c Config) verifyDelivery(work *site.Work, seed bool) error {
	done := c.deliveries(work)
	names := []string{"boot.ipxe", "kernel", "installer.gz"}
	if seed {
		names = append(names, "seed.cpio")
	}
	for _, name := range names {
		if !done["write-complete "+name] {
			return fmt.Errorf("missing network delivery: %s", name)
		}
	}
	return nil
}

func sleep(ctx context.Context, d time.Duration) error {
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return context.Cause(ctx)
	case <-timer.C:
		return nil
	}
}

func metaNow(at time.Time) metav1.Time { return metav1.NewTime(at.UTC()) }

// OpenAdmission returns the open network boot admission for a boot NIC, as
// the boot server must check it: open for a network-booting phase, not
// expired, and at the Device's stored fence, so a superseded operation can
// never boot the server.
func OpenAdmission(store *site.Store, mac string, now time.Time) (Boot, bool, error) {
	records, err := store.Records(bootRecords)
	if err != nil {
		return Boot{}, false, err
	}
	for _, record := range records {
		var boot Boot
		if json.Unmarshal(record.Data, &boot) != nil || boot.MAC != strings.ToLower(mac) || boot.Phase == "" || boot.Closed || !now.Before(boot.Expires) {
			continue
		}
		fence, _, err := store.Peek(record.Device)
		if err != nil {
			return Boot{}, false, err
		}
		if fence == boot.Fence && legacyBoot(store, record.Device, boot) {
			return boot, true, nil
		}
	}
	return Boot{}, false, nil
}
