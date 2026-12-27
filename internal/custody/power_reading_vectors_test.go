package custody

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestPowerReadingVectors holds PowerReading to the cases the staff portal's
// ui/provider/src/lib/power-reading.test.ts also reads, so the portal's copy
// of the rule cannot drift from it. An empty want is no known state.
func TestPowerReadingVectors(t *testing.T) {
	stored, err := os.ReadFile(filepath.Join("..", "..", "ui", "provider", "src", "lib", "power-reading-vectors.json"))
	if err != nil {
		t.Fatal(err)
	}
	type reading struct {
		State      string      `json:"state"`
		ObservedAt metav1.Time `json:"observedAt"`
	}
	var cases []struct {
		Name       string               `json:"name"`
		Read       *reading             `json:"read"`
		LastResult *ops.OperationResult `json:"lastResult"`
		Want       *reading             `json:"want"`
	}
	if err := json.Unmarshal(stored, &cases); err != nil {
		t.Fatal(err)
	}
	if len(cases) == 0 {
		t.Fatal("no vectors")
	}
	const uuid = "00000000-0000-4000-8000-000000000001"
	for _, c := range cases {
		t.Run(c.Name, func(t *testing.T) {
			device := &inventory.Device{}
			device.Spec.Identity.SystemUUID = uuid
			if c.Read != nil {
				device.Status.Discovery = &inventory.DeviceDiscovery{Inventory: &inventory.ObservedInventory{
					ObservedAt: c.Read.ObservedAt, Systems: []inventory.ObservedSystem{{UUID: uuid, PowerState: c.Read.State}}}}
			}
			state, at := PowerReading(device, &ops.DeviceCustody{Spec: ops.DeviceCustodySpec{LastResult: c.LastResult}})
			want := reading{}
			if c.Want != nil {
				want = *c.Want
			}
			if string(state) != want.State || !at.Equal(&want.ObservedAt) {
				t.Fatalf("PowerReading = %q at %v, want %q at %v", state, at, want.State, want.ObservedAt)
			}
		})
	}
}
