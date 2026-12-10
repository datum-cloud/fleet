package serverstatus

import (
	"encoding/json"
	"os"
	"path/filepath"
	"slices"
	"testing"

	api "go.datum.net/fleet/internal/api"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// TestMatchesTheServersPage pins the verdict over every combination of the
// capacity conditions, sale settings and reservation. testdata/ui-parity.json
// was first written from the Servers page's own capacityState, the
// TypeScript function this package ports, so the summary began by reading
// every combination as the page did. The page now reads the summary and that
// function is gone (slice 12), so the file is the record of that agreement:
// a change here is a change to what staff see. After a deliberate one, run
// go test ./internal/serverstatus -run TestMatchesTheServersPage -update.
// The Device-only and allocation states are covered case by case in
// verdict_test.go.
func TestMatchesTheServersPage(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("testdata", "ui-parity.json"))
	if err != nil {
		t.Fatal(err)
	}
	type uiCondition struct {
		State   string `json:"state"`
		Reason  string `json:"reason,omitempty"`
		Message string `json:"message,omitempty"`
	}
	var golden struct {
		Prepared  []*uiCondition `json:"prepared"`
		Healthy   []*uiCondition `json:"healthy"`
		Available []*uiCondition `json:"available"`
		Keys      []string       `json:"keys"`
		States    string         `json:"states"`
	}
	if err := json.Unmarshal(data, &golden); err != nil {
		t.Fatal(err)
	}
	add := func(c *metal.MachineCapacity, kind string, u *uiCondition) {
		if u != nil {
			c.Status.Conditions = append(c.Status.Conditions, metav1.Condition{Type: kind, Status: metav1.ConditionStatus(u.State), Reason: u.Reason, Message: u.Message})
		}
	}
	if *update {
		golden.Keys, golden.States = nil, ""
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
							got := string(capacityVerdict(&c, nil, binding{}, in).primary().state)
							if *update {
								if !slices.Contains(golden.Keys, got) {
									golden.Keys = append(golden.Keys, got)
								}
								golden.States += string(rune('a' + slices.Index(golden.Keys, got)))
							}
							if index >= len(golden.States) {
								t.Fatalf("the golden file has %d states; the loops need more", len(golden.States))
							}
							if want := golden.Keys[golden.States[index]-'a']; got != want {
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
	if *update {
		out, err := json.Marshal(golden)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join("testdata", "ui-parity.json"), append(out, '\n'), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	if index != len(golden.States) || index < 10000 {
		t.Fatalf("compared %d of %d combinations", index, len(golden.States))
	}
	if mismatches > 0 {
		t.Fatalf("%d of %d combinations differ from the Servers page", mismatches, index)
	}
}
