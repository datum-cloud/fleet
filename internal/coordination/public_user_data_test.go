package coordination

import (
	"encoding/json"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"go.datum.net/fleet/internal/site"
)

// TestTheHubReadsWhetherTheSiteCarriesPublicUserData reads the report
// handoff, follows a change, and counts a report that does not say as no.
func TestTheHubReadsWhetherTheSiteCarriesPublicUserData(t *testing.T) {
	f := newFixture(t)
	require := func(want bool, when string) {
		t.Helper()
		if carries, err := f.hub.PublicUserData(f.ctx, device); err != nil || carries != want {
			t.Fatalf("%s: %v, %v, want %v", when, carries, err, want)
		}
	}
	require(false, "an unobserved report")
	f.fed.sync()
	f.observe()
	require(false, "a site that does not say")
	carries := true
	f.cell.PublicUserData = func() bool { return carries }
	f.observe()
	require(true, "a site that carries it")
	carries = false
	f.observe()
	require(false, "a site that stopped carrying it")
}

// A hold written before the report's first observation makes that
// observation, which still says whether the site carries public user-data.
func TestAHoldBeforeTheFirstReportSaysWhetherTheSiteCarriesPublicUserData(t *testing.T) {
	f := newFixture(t)
	// The hub's first read asks for the report handoff.
	if _, err := f.hub.PublicUserData(f.ctx, device); err != nil {
		t.Fatal(err)
	}
	f.fed.sync()
	f.cell.PublicUserData = func() bool { return true }
	if err := f.cell.Hold(f.ctx, device, site.Hold{Name: "example"}); err != nil {
		t.Fatal(err)
	}
	f.fed.sync()
	if carries, err := f.hub.PublicUserData(f.ctx, device); err != nil || !carries {
		t.Fatalf("after a hold = %v, %v", carries, err)
	}
}

// TestAForeignReportCarriesNoPublicUserData alters an accepted report one
// way at a time.
func TestAForeignReportCarriesNoPublicUserData(t *testing.T) {
	for name, mutate := range map[string]func(*HubStatus, *Spec){
		"another cluster": func(s *HubStatus, _ *Spec) { s.Reflected[0].ClusterName = "cell-example-b" },
		"another cell":    func(s *HubStatus, _ *Spec) { s.Reflected[0].Observation.Cell = "cell-example-b" },
		"two cells":       func(s *HubStatus, _ *Spec) { s.Reflected = append(s.Reflected, s.Reflected[0]) },
		"none":            func(s *HubStatus, _ *Spec) { s.Reflected = nil },
		"an assignment's": func(s *HubStatus, _ *Spec) { s.Reflected[0].Observation.AssignmentDigest = keyDigest },
		"another device":  func(_ *HubStatus, spec *Spec) { spec.Device = "default/server-example-002" },
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.cell.PublicUserData = func() bool { return true }
			if _, err := f.hub.PublicUserData(f.ctx, device); err != nil {
				t.Fatal(err)
			}
			f.fed.sync()
			f.observe()
			if carries, err := f.hub.PublicUserData(f.ctx, device); err != nil || !carries {
				t.Fatalf("the unaltered report: %v, %v", carries, err)
			}
			api := f.hub.api()
			object, err := api.Get(f.ctx, ReportName(device), metav1.GetOptions{})
			if err != nil {
				t.Fatal(err)
			}
			var status HubStatus
			spec, err := decode(object, &status)
			if err != nil {
				t.Fatal(err)
			}
			mutate(&status, &spec)
			fields := func(value any) map[string]any {
				data, _ := json.Marshal(value)
				var out map[string]any
				_ = json.Unmarshal(data, &out)
				return out
			}
			object.Object["spec"], object.Object["status"] = fields(spec), fields(status)
			// The fake keeps a status update and a spec update alike.
			if _, err := api.Update(f.ctx, object, metav1.UpdateOptions{}); err != nil {
				t.Fatal(err)
			}
			// A report for another Device under this name sends the hub to
			// its own name for one, which no site has observed yet.
			if carries, _ := f.hub.PublicUserData(f.ctx, device); carries {
				t.Fatal("a foreign report counted")
			}
		})
	}
}
