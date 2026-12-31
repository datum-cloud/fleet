package fixture

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"

	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
)

// Discover is fixture discovery for a site's synthetic Devices. BMC
// discovery runs at the site and writes only the status of the Devices that
// site serves; a synthetic Device has no BMC, so this writes what discovery
// would observe: the enrolled key at the recorded endpoint, the enrolled
// system identity, and power off with no reset types offered. A Device
// whose recorded identity differs from the enrollment gets IdentityMatched
// False.
func Discover(ctx context.Context, api client.Client, enrollment Enrollment, now time.Time) error {
	return DiscoverPower(ctx, api, enrollment, now, nil)
}

func (t Target) systemID() string {
	if t.SystemID != "" {
		return t.SystemID
	}
	return "simulated"
}

// PowerObserver reports a synthetic Device's power state and the reset
// types its site's power worker offers, as BMC discovery would read them.
type PowerObserver func(device string) (state string, resetTypes []string, err error)

// DiscoverPower is Discover with the power each Device reports. Without an
// observer, every Device reports power off and records no reset types. A
// Device whose power the observer cannot read keeps its last discovery.
func DiscoverPower(ctx context.Context, api client.Client, enrollment Enrollment, now time.Time, observe PowerObserver) error {
	var failed error
	for key, target := range enrollment {
		namespace, name, _ := strings.Cut(key, "/")
		device := &inventory.Device{}
		if err := api.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, device); err != nil {
			failed = errors.Join(failed, client.IgnoreNotFound(err))
			continue
		}
		if device.Spec.BMC == nil {
			continue
		}
		observed := metav1.NewTime(now.UTC().Truncate(time.Second))
		endpoint := device.Spec.BMC.Endpoint
		matched := endpoint == target.BMCEndpoint && strings.EqualFold(device.Spec.Identity.SystemUUID, target.SystemUUID)
		device.Status.Discovery = &inventory.DeviceDiscovery{
			LastAttemptAt:       &observed,
			LastAttemptEndpoint: endpoint,
			TLS:                 &inventory.ObservedTLS{ObservedAt: observed, Endpoint: endpoint, PublicKeySHA256: target.BMCPublicKeySHA256},
			Inventory: &inventory.ObservedInventory{ObservedAt: observed, Endpoint: endpoint, Systems: []inventory.ObservedSystem{{
				ID: target.systemID(), UUID: target.SystemUUID, PowerState: "Off", Storage: Drives(key, target),
			}}},
		}
		if observe != nil {
			// A server the observer cannot read keeps its last discovery:
			// writing power off would report a running server as off.
			state, offered, err := observe(key)
			if err != nil {
				failed = errors.Join(failed, err)
				continue
			}
			// The observer read the reset types the simulated server
			// offers, as BMC discovery marks a system whose ActionInfo it
			// read.
			system := &device.Status.Discovery.Inventory.Systems[0]
			system.PowerState, system.ResetTypes, system.ResetTypesObserved = state, offered, true
		}
		status, reason := metav1.ConditionTrue, "FixtureEnrollment"
		if !matched {
			status, reason = metav1.ConditionFalse, "FixtureEnrollmentDiffers"
		}
		apiMeta.SetStatusCondition(&device.Status.Conditions, metav1.Condition{Type: inventory.ConditionDiscovered, Status: metav1.ConditionTrue, Reason: "FixtureEnrollment", Message: "Synthetic discovery from the simulator site's enrollment.", ObservedGeneration: device.Generation})
		apiMeta.SetStatusCondition(&device.Status.Conditions, metav1.Condition{Type: inventory.ConditionIdentityMatched, Status: status, Reason: reason, Message: "Synthetic discovery from the simulator site's enrollment.", ObservedGeneration: device.Generation})
		// As BMC discovery does, record the spec these conditions describe,
		// so an edit to spec.addresses alone leaves them current.
		device.Status.ObservedGeneration = device.Generation
		device.Status.ObservedSpec = &inventory.ObservedSpec{Generation: device.Generation, SHA256: inventory.EvidenceSpecSHA256(&device.Spec)}
		if err := api.Status().Update(ctx, device); err != nil {
			failed = errors.Join(failed, err)
		}
	}
	return failed
}

// Run writes fixture discovery now and then every interval, as BMC
// discovery refreshes a real Device, until the context ends.
func Run(ctx context.Context, api client.Client, enrollment Enrollment, interval time.Duration, onError func(error)) {
	for {
		if err := Discover(ctx, api, enrollment, time.Now()); err != nil && ctx.Err() == nil && onError != nil {
			onError(err)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(interval):
		}
	}
}

// SimulatedModel is the model every fixture drive reports, so a simulated
// drive can never match a qualified real one.
const SimulatedModel = "Fleet simulated drive"

// SimulatedDriveBytes is the capacity of a fixture drive.
const SimulatedDriveBytes = 2 << 30

// Drives is what fixture discovery reports for an enrolled Device: one
// simulated NVMe drive per enrolled disk, in order, with a serial number
// derived from the Device and the disk. Serial numbers sort in enrollment
// order, so the manifest names each drive as the site enrolls it. A target
// with as many DiskSerials as Disks reports those serials instead.
func Drives(device string, target Target) *inventory.ObservedStorage {
	out := &inventory.ObservedStorage{}
	for i, disk := range target.Disks {
		sum := sha256.Sum256([]byte(device + "/" + disk))
		serial := fmt.Sprintf("SIM-%02d-%s", i, strings.ToUpper(hex.EncodeToString(sum[:6])))
		if len(target.DiskSerials) == len(target.Disks) {
			serial = target.DiskSerials[i]
		}
		out.Drives = append(out.Drives, inventory.ObservedDrive{ID: disk, SerialNumber: serial, Model: SimulatedModel,
			Firmware: "sim", Protocol: "NVMe", MediaType: "SSD", CapacityBytes: SimulatedDriveBytes})
	}
	return out
}
