package bmcdiscovery

import (
	"context"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/meta"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
)

var hostAddresses = []inventory.DeviceAddress{{Address: "203.0.113.10/24", Family: inventory.AddressFamilyIPv4, Primary: true}}

// edit updates the Device's spec and moves its generation, as the API
// server does for a spec change; the fake client does not.
func (h *harness) edit(t *testing.T, name string, change func(*inventory.Device)) *inventory.Device {
	t.Helper()
	d := h.get(t, name)
	change(d)
	d.Generation++
	if err := h.c.Update(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	got := h.get(t, name)
	if got.Generation != d.Generation {
		t.Fatalf("generation = %d, want %d", got.Generation, d.Generation)
	}
	return got
}

// requireCurrent fails unless every condition is current for the Device,
// both by ConditionCurrent and by its recorded generation once discovery
// has carried it.
func requireCurrent(t *testing.T, d *inventory.Device, carried bool) {
	t.Helper()
	if len(d.Status.Conditions) == 0 {
		t.Fatal("no conditions")
	}
	for _, c := range d.Status.Conditions {
		if !inventory.ConditionCurrent(d, &c) {
			t.Fatalf("%s at generation %d is not current at %d (observed spec %+v)", c.Type, c.ObservedGeneration, d.Generation, d.Status.ObservedSpec)
		}
		if carried && c.ObservedGeneration != d.Generation {
			t.Fatalf("%s at generation %d, want %d", c.Type, c.ObservedGeneration, d.Generation)
		}
	}
	if carried && (d.Status.ObservedSpec == nil || d.Status.ObservedSpec.Generation != d.Generation || d.Status.ObservedSpec.SHA256 != inventory.EvidenceSpecSHA256(&d.Spec)) {
		t.Fatalf("observed spec = %+v at generation %d", d.Status.ObservedSpec, d.Generation)
	}
}

// requireStale fails unless every condition a BMC read sets is stale for
// the Device.
func requireStale(t *testing.T, d *inventory.Device) {
	t.Helper()
	for _, kind := range []string{inventory.ConditionReachable, inventory.ConditionAuthenticated, inventory.ConditionDiscovered, inventory.ConditionResetTypesRead, inventory.ConditionDocumentsRead} {
		if c := meta.FindStatusCondition(d.Status.Conditions, kind); c == nil || inventory.ConditionCurrent(d, c) {
			t.Fatalf("%s = %+v is current at generation %d", kind, c, d.Generation)
		}
	}
}

// TestAnAddressEditKeepsDiscoveryEvidence edits a discovered Device's spec
// between BMC reads. An edit to spec.addresses alone, the first import that
// adds them included, leaves every condition current, before discovery
// reconciles and after, when it carries them to the new generation without
// a BMC read. Any other edit, with or without the addresses, leaves the
// read's conditions stale until the next read, and a later address edit
// does not revive them.
func TestAnAddressEditKeepsDiscoveryEvidence(t *testing.T) {
	const name = "example-device-01"
	h := newHarness(t, device(name, "https://192.0.2.10:443"), secret(name, pinA))
	h.reconcile(t, name)
	discovered := h.get(t, name)
	requireCurrent(t, discovered, true)
	read := condition(t, discovered.Status, inventory.ConditionDiscovered)

	// The first import: no addresses, then some.
	h.now = h.now.Add(10 * time.Minute)
	requireCurrent(t, h.edit(t, name, func(d *inventory.Device) { d.Spec.Addresses = hostAddresses }), false)
	h.reconcile(t, name)
	if probes, reads := h.bmc.calls(); probes != 1 || reads != 1 {
		t.Fatalf("probes %d, reads %d; an address edit reads nothing", probes, reads)
	}
	got := h.get(t, name)
	requireCurrent(t, got, true)
	if carried := condition(t, got.Status, inventory.ConditionDiscovered); !carried.LastTransitionTime.Equal(&read.LastTransitionTime) || carried.Reason != read.Reason {
		t.Fatalf("Discovered = %+v, want %+v at the new generation", carried, read)
	}

	// A renumbering.
	requireCurrent(t, h.edit(t, name, func(d *inventory.Device) {
		d.Spec.Addresses = []inventory.DeviceAddress{{Address: "2001:db8::10/64", Family: inventory.AddressFamilyIPv6, Primary: true}}
	}), false)
	h.reconcile(t, name)
	requireCurrent(t, h.get(t, name), true)

	for _, tc := range []struct {
		name string
		edit func(*inventory.Device)
	}{
		{"addresses and the asset tag", func(d *inventory.Device) { d.Spec.Addresses, d.Spec.AssetTag = hostAddresses, "asset-0001" }},
		{"only the asset tag", func(d *inventory.Device) { d.Spec.AssetTag = "asset-0002" }},
		{"only the interfaces", func(d *inventory.Device) {
			d.Spec.Interfaces = []inventory.Interface{{Name: "primary", MACAddress: "00:00:5e:00:53:01"}}
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			probes, _ := h.bmc.calls()
			requireStale(t, h.edit(t, name, tc.edit))
			h.reconcile(t, name)
			if now, _ := h.bmc.calls(); now != probes {
				t.Fatal("discovery read the BMC before its interval")
			}
			got := h.get(t, name)
			requireStale(t, got)
			// Conditions derived from spec on every pass stay current.
			for _, kind := range []string{inventory.ConditionIdentityMatched, inventory.ConditionPublicKeyUnique} {
				if c := condition(t, got.Status, kind); c.ObservedGeneration != got.Generation {
					t.Fatalf("%s at generation %d, want %d", kind, c.ObservedGeneration, got.Generation)
				}
			}
			// A later address-only edit does not make the stale read current.
			requireStale(t, h.edit(t, name, func(d *inventory.Device) { d.Spec.Addresses = nil }))
			h.reconcile(t, name)
			requireStale(t, h.get(t, name))

			// The next read is current again.
			h.now = h.now.Add(time.Hour)
			h.reconcile(t, name)
			requireCurrent(t, h.get(t, name), true)
		})
	}
}

// TestDiscoveryRecordsTheSpecOfAnEarlierWrite covers a Device whose status an
// earlier discovery wrote without an observed spec. Discovery records the
// spec on its next pass, without a BMC read, when the conditions are at the
// Device's generation. Until then an address edit makes them stale, as
// before.
func TestDiscoveryRecordsTheSpecOfAnEarlierWrite(t *testing.T) {
	const name = "example-device-01"
	h := newHarness(t, device(name, "https://192.0.2.10:443"), secret(name, pinA))
	h.reconcile(t, name)
	strip := func() {
		t.Helper()
		d := h.get(t, name)
		d.Status.ObservedSpec = nil
		if err := h.c.Status().Update(context.Background(), d); err != nil {
			t.Fatal(err)
		}
	}

	strip()
	h.now = h.now.Add(10 * time.Minute)
	h.reconcile(t, name)
	if probes, _ := h.bmc.calls(); probes != 1 {
		t.Fatalf("probes = %d", probes)
	}
	requireCurrent(t, h.get(t, name), true)
	requireCurrent(t, h.edit(t, name, func(d *inventory.Device) { d.Spec.Addresses = hostAddresses }), false)
	h.reconcile(t, name)
	requireCurrent(t, h.get(t, name), true)

	// An address edit made before discovery recorded the spec is stale.
	strip()
	requireStale(t, h.edit(t, name, func(d *inventory.Device) { d.Spec.Addresses = nil }))
	h.reconcile(t, name)
	requireStale(t, h.get(t, name))
}

// TestAnAddressEditDueForAReadIsCarriedFirst edits a Device's addresses when
// its BMC read is due. Discovery writes the carried conditions before it
// reads the BMC, which can take as long as its request timeouts, and reads
// on the pass right after.
func TestAnAddressEditDueForAReadIsCarriedFirst(t *testing.T) {
	const name = "example-device-01"
	h := newHarness(t, device(name, "https://192.0.2.10:443"), secret(name, pinA))
	h.reconcile(t, name)
	h.now = h.now.Add(time.Hour)
	h.edit(t, name, func(d *inventory.Device) { d.Spec.Addresses = hostAddresses })
	res := h.reconcile(t, name)
	if probes, _ := h.bmc.calls(); probes != 1 {
		t.Fatalf("probes = %d; the carry is written before the read", probes)
	}
	requireCurrent(t, h.get(t, name), true)
	if res.RequeueAfter <= 0 || res.RequeueAfter > time.Second {
		t.Fatalf("requeue after %v, want the read right after", res.RequeueAfter)
	}
	h.reconcile(t, name)
	if probes, _ := h.bmc.calls(); probes != 2 {
		t.Fatalf("probes = %d; the due read follows the carry", probes)
	}
	requireCurrent(t, h.get(t, name), true)
}
