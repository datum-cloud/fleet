package serverstatus

import (
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	api "go.datum.net/fleet/internal/api"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestMatchesTheServersPage proves the port reads every combination of the
// capacity conditions, sale settings and reservation as the Servers page's
// capacityState does. testdata/ui-parity.json is that function's output,
// written by hack/server-status-parity/matrix.ts; regenerate it when either
// side changes on purpose. The page's Device-only and allocation states are
// covered case by case in verdict_test.go.
func TestMatchesTheServersPage(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "ui-parity.json"))
	if err != nil {
		t.Fatal(err)
	}
	type uiCondition struct{ State, Reason, Message string }
	var golden struct {
		Prepared, Healthy, Available []*uiCondition
		Keys                         []string
		States                       string
	}
	if err := json.Unmarshal(data, &golden); err != nil {
		t.Fatal(err)
	}
	add := func(c *metal.MachineCapacity, kind string, u *uiCondition) {
		if u != nil {
			c.Status.Conditions = append(c.Status.Conditions, metav1.Condition{Type: kind, Status: metav1.ConditionStatus(u.State), Reason: u.Reason, Message: u.Message})
		}
	}
	index, mismatches := 0, 0
	for _, p := range golden.Prepared {
		for _, h := range golden.Healthy {
			for _, a := range golden.Available {
				for _, policy := range []string{"Enabled", "Disabled"} {
					for _, located := range []bool{true, false} {
						for _, reserved := range []bool{false, true} {
							c := newCapacity()
							c.Spec.AllocationPolicy = policy
							if !located {
								c.Spec.LocationRef = nil
							}
							add(&c, "Prepared", p)
							add(&c, "Healthy", h)
							add(&c, "Available", a)
							in := Inputs{Now: now}
							if reserved {
								in.Reservation = &Reservation{Consumer: api.TypedReference{APIGroup: ProjectGroup, Kind: "Project", Name: "example-project"}}
							}
							if index >= len(golden.States) {
								t.Fatalf("the golden file has %d states; the loops need more", len(golden.States))
							}
							want := golden.Keys[golden.States[index]-'a']
							if got := capacityVerdict(&c, nil, binding{}, in).primary().state; string(got) != want {
								if mismatches++; mismatches <= 10 {
									t.Errorf("prepared %+v healthy %+v available %+v policy %s located %v reserved %v: got %s, the Servers page reads %s", p, h, a, policy, located, reserved, got, want)
								}
							}
							index++
						}
					}
				}
			}
		}
	}
	if index != len(golden.States) || index < 10000 {
		t.Fatalf("compared %d of %d combinations", index, len(golden.States))
	}
	if mismatches > 0 {
		t.Fatalf("%d of %d combinations differ from the Servers page", mismatches, index)
	}
}
