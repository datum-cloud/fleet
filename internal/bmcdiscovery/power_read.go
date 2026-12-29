package bmcdiscovery

import (
	"context"
	"errors"
	"net/http"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	"go.datum.net/fleet/internal/redfish"
)

// DefaultPowerReadInterval is the period of the power-only read: half the
// age at which a Machine's power reading turns stale, so one missed read
// leaves the reading current and two make it stale.
const DefaultPowerReadInterval = 5 * time.Minute

// powerRead reads the power of a server whose custody names an allocation,
// when its read is due, and returns the reading to record, or nil, with the
// wait until the next one. It follows every rule of a full pass: the
// credential must be one the BMC last accepted at this endpoint, the
// connection is pinned to the approved key, the minimum contact interval
// holds across both kinds of read, and only the System with the recorded
// UUID is read. A failed read records nothing. A refused credential stops
// power reads until the next full pass judges it, so they cannot lock the
// BMC account out.
func (r *Reconciler) powerRead(ctx context.Context, device *inventory.Device, cred Credential, credErr error, now time.Time) (*inventory.ObservedPower, time.Duration) {
	key := client.ObjectKeyFromObject(device)
	if r.PowerInterval <= 0 || !r.heldByAllocation(key, device) {
		return nil, 0
	}
	if pending := r.unwrittenPower(key); pending != nil {
		return pending, 0
	}
	discovery := device.Status.Discovery
	uuid := device.Spec.Identity.SystemUUID
	endpoint := device.Spec.BMC.Endpoint
	if credErr != nil || cred.Pin == "" || uuid == "" || discovery == nil || discovery.LastCredential == nil ||
		!discovery.LastCredential.Accepted || discovery.LastCredential.Endpoint != endpoint || discovery.LastCredential.SecretVersionSHA256 != versionSHA256(cred.Version) ||
		discovery.TLS == nil || discovery.TLS.Endpoint != endpoint || discovery.TLS.PublicKeySHA256 != cred.Pin {
		return nil, 0
	}
	due, wait := r.powerDue(key, endpoint, cred.Version, discovery, now)
	if !due {
		return nil, wait
	}
	canonical, err := redfish.ParseEndpoint(endpoint)
	if err != nil {
		return nil, r.PowerInterval
	}
	reading, err := r.BMC.Power(ctx, canonical, cred.Username, cred.Password, cred.Pin, uuid)
	var answer redfish.Status
	refused := errors.Is(err, redfish.ErrUnauthorized) || errors.As(err, &answer) && answer.Code == http.StatusLocked
	r.recordPower(key, endpoint, cred.Version, refused, now)
	if err != nil {
		log.FromContext(ctx).V(1).Info("the power read failed; nothing is recorded", "device", key.String(), "error", safe(err))
		return nil, r.PowerInterval
	}
	return &inventory.ObservedPower{State: clip(reading.PowerState, 63), ObservedAt: metav1.NewTime(now.UTC().Truncate(time.Second)), Endpoint: endpoint,
		SystemUUID: canonicalUUIDOrEmpty(uuid), BootOverride: observedBootOverride(reading.BootOverride)}, r.PowerInterval
}

// heldByAllocation reports a Device whose watched custody names an
// allocation and records this Device incarnation.
func (r *Reconciler) heldByAllocation(key types.NamespacedName, device *inventory.Device) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	uid, ok := r.allocated[key]
	return ok && uid == string(device.UID)
}

// powerDue reports whether the power read is due, or how long until it is.
// The newest of the last power read, the last full read and the last
// attempt of either sets the schedule.
func (r *Reconciler) powerDue(key types.NamespacedName, endpoint, version string, discovery *inventory.DeviceDiscovery, now time.Time) (bool, time.Duration) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var last time.Time
	if power := discovery.Power; power != nil && power.Endpoint == endpoint {
		last = power.ObservedAt.Time
	}
	if inv := discovery.Inventory; inv != nil && inv.Endpoint == endpoint && inv.ObservedAt.After(last) {
		last = inv.ObservedAt.Time
	}
	if t := r.targets[key]; t != nil && t.endpoint == endpoint && t.version == version {
		if t.refused || t.misses > 0 || t.powerRefused {
			return false, 0
		}
		if t.powerAttempted.After(last) {
			last = t.powerAttempted
		}
	}
	if next := last.Add(r.PowerInterval); now.Before(next) {
		return false, next.Sub(now)
	}
	if contacted, ok := r.contacts[endpoint]; ok && now.Before(contacted.Add(r.MinContact)) {
		return false, contacted.Add(r.MinContact).Sub(now)
	}
	return true, 0
}

func (r *Reconciler) recordPower(key types.NamespacedName, endpoint, version string, refused bool, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.targets == nil {
		r.targets, r.contacts = map[types.NamespacedName]*target{}, map[string]time.Time{}
	}
	r.contacts[endpoint] = now
	t := r.targets[key]
	if t == nil || t.version != version || t.endpoint != endpoint {
		t = &target{version: version, endpoint: endpoint, accepted: true}
		r.targets[key] = t
	}
	t.powerAttempted, t.powerRefused = now, refused
}

func (r *Reconciler) unwrittenPower(key types.NamespacedName) *inventory.ObservedPower {
	r.mu.Lock()
	defer r.mu.Unlock()
	if t := r.targets[key]; t != nil {
		return t.powerUnwritten
	}
	return nil
}

// retainPower keeps a power reading whose status write failed, so the retry
// writes it rather than reading the BMC again.
func (r *Reconciler) retainPower(key types.NamespacedName, discovery *inventory.DeviceDiscovery) {
	r.mu.Lock()
	defer r.mu.Unlock()
	t := r.targets[key]
	if t == nil {
		return
	}
	t.powerUnwritten = nil
	if discovery != nil && discovery.Power != nil && discovery.Power.ObservedAt.Time.Equal(t.powerAttempted.UTC().Truncate(time.Second)) {
		t.powerUnwritten = discovery.Power
	}
}
