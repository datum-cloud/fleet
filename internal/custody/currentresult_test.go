package custody

import (
	"testing"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

func TestOnlyABMCResetKeepsAnEarlierResultCurrent(t *testing.T) {
	result := func(fence int64, phase ops.Phase) *ops.OperationResult {
		return &ops.OperationResult{Fence: fence, Phase: phase}
	}
	for name, c := range map[string]struct {
		fence   int64
		bmc     *ops.OperationResult
		current bool
	}{
		"nothing since":                                  {5, nil, true},
		"an earlier reset":                               {5, result(4, ops.PhaseSucceeded), true},
		"a raise with no reset":                          {6, nil, false},
		"a reset succeeded":                              {6, result(6, ops.PhaseSucceeded), true},
		"a reset failed at the site":                     {6, result(6, ops.PhaseFailed), true},
		"the coordinator failed a reset":                 {7, result(6, ops.PhaseFailed), true},
		"a raise after a reset that succeeded":           {7, result(6, ops.PhaseSucceeded), false},
		"two raises after a reset the coordinator ended": {8, result(6, ops.PhaseFailed), false},
	} {
		t.Run(name, func(t *testing.T) {
			last := result(5, ops.PhaseSucceeded)
			got := CurrentResult(&ops.DeviceCustodySpec{Fence: c.fence, LastResult: last, LastBMCResult: c.bmc})
			if (got == last) != c.current || (got == nil) == c.current {
				t.Fatalf("current = %v, want %v", got != nil, c.current)
			}
		})
	}
}
