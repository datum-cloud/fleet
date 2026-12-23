package coordination

import (
	"encoding/json"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	"go.datum.net/fleet/internal/site"
)

// TestTheHubReadsWhetherSSHToTheSiteWasTested reads the report handoff,
// follows a change, and counts a report that does not say as no. The other
// report of the site does not stand for this one.
func TestTheHubReadsWhetherSSHToTheSiteWasTested(t *testing.T) {
	f := newFixture(t)
	require := func(want bool, when string) {
		t.Helper()
		if tested, err := f.hub.InternetSSH(f.ctx, device); err != nil || tested != want {
			t.Fatalf("%s: %v, %v, want %v", when, tested, err, want)
		}
	}
	require(false, "an unobserved report")
	f.fed.sync()
	f.observe()
	require(false, "a site that does not say")
	f.cell.PublicUserData = func() bool { return true }
	f.observe()
	require(false, "a site that only carries user-data")
	tested := true
	f.cell.InternetSSH = func() bool { return tested }
	f.observe()
	require(true, "a tested site")
	tested = false
	f.observe()
	require(false, "a site whose setting was cleared")
}

// A hold written before the report's first observation makes that
// observation, which still says whether SSH was tested.
func TestAHoldBeforeTheFirstReportSaysWhetherSSHWasTested(t *testing.T) {
	f := newFixture(t)
	if _, err := f.hub.InternetSSH(f.ctx, device); err != nil {
		t.Fatal(err)
	}
	f.fed.sync()
	f.cell.InternetSSH = func() bool { return true }
	if err := f.cell.Hold(f.ctx, device, site.Hold{Name: "example"}); err != nil {
		t.Fatal(err)
	}
	f.fed.sync()
	if tested, err := f.hub.InternetSSH(f.ctx, device); err != nil || !tested {
		t.Fatalf("after a hold = %v, %v", tested, err)
	}
}

// TestAForeignReportSaysSSHWasNotTested alters an accepted report one way at
// a time.
func TestAForeignReportSaysSSHWasNotTested(t *testing.T) {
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
			f.cell.InternetSSH = func() bool { return true }
			if _, err := f.hub.InternetSSH(f.ctx, device); err != nil {
				t.Fatal(err)
			}
			f.fed.sync()
			f.observe()
			if tested, err := f.hub.InternetSSH(f.ctx, device); err != nil || !tested {
				t.Fatalf("the unaltered report: %v, %v", tested, err)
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
			if tested, _ := f.hub.InternetSSH(f.ctx, device); tested {
				t.Fatal("a foreign report counted")
			}
		})
	}
}
