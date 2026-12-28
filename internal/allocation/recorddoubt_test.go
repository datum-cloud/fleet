package allocation

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"sigs.k8s.io/controller-runtime/pkg/client"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
)

// doubting is a site's records that may have lost those of the first wipes.
type doubting struct {
	site.ProcessBeginnings
	wipes atomic.Int32
}

func (d *doubting) Began(ctx context.Context, assignment site.Assignment) (bool, error) {
	if assignment.Operation.Kind == "DeviceWipe" && d.wipes.Add(-1) >= 0 {
		return false, site.ErrRecordInDoubt
	}
	return d.ProcessBeginnings.Began(ctx, assignment)
}

// TestAWipeTheSiteCannotVouchForUsesOneTry: a release wipe refused because
// its begun record may have been lost counts as a failed one. The release
// makes the next wipe itself and frees the server only on that one's
// evidence. When every try ends so, the release stops with the server held.
func TestAWipeTheSiteCannotVouchForUsesOneTry(t *testing.T) {
	e := startEnv(t)
	records := &doubting{}
	e.runner.Begun = records
	device := e.server(1)
	held, err := e.allocator.Allocate(e.ctx, e.request(1))
	if err != nil {
		t.Fatal(err)
	}
	records.wipes.Store(1)
	e.release(held, machine(1))
	for step, want := range map[int32]ops.Phase{1: ops.PhaseFailed, 2: ops.PhaseSucceeded} {
		wipe := &ops.DeviceWipe{}
		if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: custody.WipeName(held.Name, step)}, wipe); err != nil || wipe.Status.Phase != want {
			t.Fatalf("wipe step %d = %+v, %v", step, wipe.Status, err)
		}
		if step == 1 && (wipe.Status.Reason != custody.ReasonStepFailed || !strings.Contains(wipe.Status.Message, "the outcome is unknown")) {
			t.Fatalf("wipe step 1 = %+v", wipe.Status)
		}
	}

	if held, err = e.allocator.Allocate(e.ctx, e.request(2)); err != nil {
		t.Fatal(err)
	}
	records.wipes.Store(maxWipeSteps)
	e.releaseUntilWipeFails(held, machine(2), "the release freed a server no wipe is shown to have cleaned")
	e.requireEveryWipeStepFailed(held, custody.ReasonStepFailed)
	e.requireReleaseStillOpen(device, held)
}
