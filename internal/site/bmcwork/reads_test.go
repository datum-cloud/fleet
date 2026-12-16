package bmcwork

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/site"
	"go.datum.net/fleet/internal/site/systemreads"
)

const (
	resetReads         = 3
	resetUnprovenReads = 65
)

func TestSystemReadsOfABMCReset(t *testing.T) {
	for name, tc := range map[string]struct {
		setup  func(*bmc)
		phase  ops.Phase
		budget int
	}{
		"a BMC away for two minutes": {func(b *bmc) { b.outage = 12 }, ops.PhaseSucceeded, resetReads},
		"a BMC that never went away": {func(b *bmc) { b.outage = 0 }, ops.PhaseFailed, resetUnprovenReads},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				b := newBMC(t)
				tc.setup(b)
				worker := runner(b)
				memory := systemreads.Serve(t, b.server, system)
				access := worker.Access.(site.RedfishAccess)
				access.Dial = memory.Dial
				worker.Access, worker.Poll = access, 0
				worker.Kinds[Kind] = Reset{}
				work := assignment(b)
				work.Deadline = time.Now().Add(2 * DefaultWithin)
				result, err := worker.Run(context.Background(), work)
				if err != nil || result.Phase != tc.phase || b.count() != 1 {
					t.Fatalf("result = %+v, %v, %d resets", result, err, b.count())
				}
				systemreads.Within(t, "a reset of "+name, memory.Reads(), tc.budget)
			})
		})
	}
}
