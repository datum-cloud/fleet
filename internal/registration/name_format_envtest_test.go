package registration

import (
	"context"
	"strings"
	"testing"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const nameFormatDenied = "An inventory record must be named with a random ID"

// inventoryRecords returns one valid record of each checked kind, all with
// the given name. References between them are by name and are not checked
// here, so they need not resolve.
func inventoryRecords(name string) []client.Object {
	metadata := func() metav1.ObjectMeta { return metav1.ObjectMeta{Name: name, Namespace: "default"} }
	display := inventory.PhysicalMetadata{DisplayName: "Example " + name}
	facility := inventory.LocalReference{Name: "facility-example"}
	return []client.Object{
		&inventory.DeviceClaim{ObjectMeta: metadata(), Spec: inventory.DeviceClaimSpec{Lifecycle: inventory.ClaimInstallation, DeviceTypeRef: inventory.LocalReference{Name: "model-example"}, Placement: inventory.Placement{Scope: "Facility", FacilityRef: &facility}}},
		&inventory.Device{ObjectMeta: metadata(), Spec: inventory.DeviceSpec{ClaimRef: inventory.LocalReference{Name: "slot-example"}, Identity: inventory.DeviceIdentity{Model: "example", Serial: "serial-" + name}}},
		&inventory.Facility{ObjectMeta: metadata(), Spec: inventory.FacilitySpec{PhysicalMetadata: display}},
		&inventory.Site{ObjectMeta: metadata(), Spec: inventory.SiteSpec{PhysicalMetadata: display, Code: "ex1"}},
		&inventory.Rack{ObjectMeta: metadata(), Spec: inventory.RackSpec{PhysicalMetadata: display, FacilityRef: facility, HeightUnits: 42}},
		&inventory.Cable{ObjectMeta: metadata(), Spec: inventory.CableSpec{PhysicalMetadata: display, Medium: "Power", Lanes: []inventory.CableLane{{ID: "one", A: inventory.CableEndpoint{PowerFeedRef: &inventory.LocalReference{Name: "feed-example"}, ComponentID: "output", Position: 1}, B: inventory.CableEndpoint{DeviceRef: &inventory.LocalReference{Name: "server-example"}, ComponentID: "inlet", Position: 1}}}}},
		&inventory.PowerPanel{ObjectMeta: metadata(), Spec: inventory.PowerPanelSpec{PhysicalMetadata: display, FacilityRef: facility}},
		&inventory.PowerFeed{ObjectMeta: metadata(), Spec: inventory.PowerFeedSpec{PhysicalMetadata: display, FacilityRef: facility, Terminations: []inventory.PowerFeedTermination{{ID: "output", Name: "output", Type: "PowerOutlet"}}}},
		&inventory.Manufacturer{ObjectMeta: metadata(), Spec: inventory.ManufacturerSpec{PhysicalMetadata: display, CanonicalName: "Example " + name}},
		&inventory.DeviceType{ObjectMeta: metadata(), Spec: inventory.DeviceTypeSpec{PhysicalMetadata: display, ManufacturerRef: inventory.LocalReference{Name: "vendor-example"}, Model: "model-" + name}},
	}
}

func kindOf(t *testing.T, api *liveAPI, object client.Object) string {
	t.Helper()
	kinds, _, err := api.scheme.ObjectKinds(object)
	if err != nil {
		t.Fatal(err)
	}
	return kinds[0].Kind
}

func requireNameRefused(t *testing.T, err error) {
	t.Helper()
	if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), nameFormatDenied) || !strings.Contains(err.Error(), "such as k7m2x9q4ab") {
		t.Fatalf("expected the inventory name refusal, got %v", err)
	}
}

// TestInventoryNameFormat applies the component's manifests as a deploying
// repository does after moving its records, with Device deletion protection
// beside it, and checks every inventory kind.
func TestInventoryNameFormat(t *testing.T) {
	api := startAPI(t)
	ctx := context.Background()

	// Records created before the check, with names in the old style.
	legacy := inventoryRecords("netbox-00000000aaaa")
	var legacyDevice *inventory.Device
	for _, record := range legacy {
		if err := api.admin.Create(ctx, record); err != nil {
			t.Fatalf("creating %s before the check: %v", kindOf(t, api, record), err)
		}
		if device, ok := record.(*inventory.Device); ok {
			legacyDevice = device
		}
	}

	api.apply(nameFormatPolicyFile)
	api.eventually("inventory name policy", func() bool {
		probe := inventoryRecords("server-01")[2]
		err := api.admin.Create(ctx, probe, client.DryRunAll)
		return apierrors.IsInvalid(err) && strings.Contains(err.Error(), nameFormatDenied)
	})
	api.installDeletionProtection(legacyDevice)

	t.Run("a random ID is admitted for every kind", func(t *testing.T) {
		for _, record := range inventoryRecords("k7m2x9q4ab") {
			if err := api.admin.Create(ctx, record); err != nil {
				t.Fatalf("creating %s k7m2x9q4ab: %v", kindOf(t, api, record), err)
			}
		}
	})
	t.Run("a name outside the format is refused for every kind", func(t *testing.T) {
		refused := []string{
			"netbox-00000000bbbb", // the old importer's format
			"server-01",
			"k7m2x9q4ai", // i
			"k7m2x9q4al", // l
			"k7m2x9q4ao", // o
			"k7m2x9q4au", // u
			"7k2mx9q4ab", // digit first
			"k7m2x9q4a",  // nine characters
			"k7m2x9q4abc",
		}
		for _, name := range refused {
			for _, record := range inventoryRecords(name) {
				requireNameRefused(t, api.admin.Create(ctx, record))
				if api.exists(record) {
					t.Fatalf("%s %s persisted", kindOf(t, api, record), name)
				}
			}
		}
	})
	t.Run("an uppercase name is refused", func(t *testing.T) {
		// The API server's own name validation refuses uppercase before
		// admission; the offline test shows the policy refuses it too.
		for _, record := range inventoryRecords("K7M2X9Q4AB") {
			if err := api.admin.Create(ctx, record); !apierrors.IsInvalid(err) {
				t.Fatalf("creating %s K7M2X9Q4AB: %v", kindOf(t, api, record), err)
			}
		}
	})
	t.Run("a generated name is refused", func(t *testing.T) {
		// The API server generates the name before admission, so the policy
		// sees example- and a five-character suffix, not an ID.
		for _, record := range inventoryRecords("example") {
			record.SetName("")
			record.SetGenerateName("example-")
			requireNameRefused(t, api.admin.Create(ctx, record))
		}
	})
	t.Run("a host report named after an old-style Device is admitted", func(t *testing.T) {
		if err := api.admin.Get(ctx, client.ObjectKeyFromObject(legacyDevice), legacyDevice); err != nil {
			t.Fatal(err)
		}
		report := &inventory.DeviceHostReport{ObjectMeta: metav1.ObjectMeta{Name: legacyDevice.Name, Namespace: "default"}, Spec: inventory.DeviceHostReportSpec{
			DeviceRef: inventory.HostReportDeviceRef{Name: legacyDevice.Name, UID: string(legacyDevice.UID)}, SystemUUID: "aaaaaaaa-aaaa-4aaa-8aaa-aaaaaaaaaaa9",
			Source: inventory.HostReportSourceRunningOS, ObservedAt: metav1.NewTime(time.Now().Truncate(time.Second)),
		}}
		if err := api.admin.Create(ctx, report); err != nil {
			t.Fatalf("host report for %s: %v", legacyDevice.Name, err)
		}
	})
	t.Run("capacity outside the inventory group is not checked", func(t *testing.T) {
		capacity := &metal.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Name: "legacy-record", Namespace: "default"}, Spec: metal.MachineCapacitySpec{DeviceClaimRef: metal.LocalReference{Name: "slot-example"}, ExpectedMachineProfileRef: &metal.LocalReference{Name: "profile-example"}, AllocationPolicy: "Disabled", ReclaimPolicy: "Retain"}}
		if err := api.admin.Create(ctx, capacity); err != nil {
			t.Fatalf("capacity with an old-style name: %v", err)
		}
	})
	t.Run("records created before the check can be updated and deleted", func(t *testing.T) {
		for _, record := range legacy {
			kind := kindOf(t, api, record)
			if err := api.admin.Get(ctx, client.ObjectKeyFromObject(record), record); err != nil {
				t.Fatal(err)
			}
			record.SetLabels(map[string]string{"example.com/edited": "true"})
			if err := api.admin.Update(ctx, record); err != nil {
				t.Fatalf("updating %s %s: %v", kind, record.GetName(), err)
			}
			if device, ok := record.(*inventory.Device); ok {
				// Deletion protection still holds: retire the Device first.
				if err := api.admin.Delete(ctx, device); !apierrors.IsForbidden(err) || !strings.Contains(err.Error(), deletionDenied) {
					t.Fatalf("deleting an Active Device: %v", err)
				}
				api.retire(device)
			}
			if err := api.admin.Delete(ctx, record); err != nil {
				t.Fatalf("deleting %s %s: %v", kind, record.GetName(), err)
			}
			if api.exists(record) {
				t.Fatalf("%s %s survived deletion", kind, record.GetName())
			}
		}
	})
}
