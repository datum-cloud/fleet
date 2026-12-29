package site

import (
	"context"
	"errors"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

// outcomeKind runs one journaled step, reads or commands power as it is
// told, and returns its error.
type outcomeKind struct {
	fakeKind
	before func(context.Context, *Work) error
	after  func(context.Context, *Work) error
	err    error
}

func (k *outcomeKind) Run(ctx context.Context, work *Work) (any, error) {
	if k.before != nil {
		if err := k.before(ctx, work); err != nil {
			return nil, err
		}
	}
	if err := work.Step(ctx, Step{Name: "arm", Send: func(context.Context) error { return nil }}); err != nil {
		return nil, err
	}
	if k.after != nil {
		if err := k.after(ctx, work); err != nil {
			return nil, err
		}
	}
	if k.err != nil {
		return nil, k.err
	}
	return ops.InstallationEvidence{}, nil
}

func observePower(ctx context.Context, work *Work) error {
	connection := work.Connection.(*RedfishConnection)
	_, err := connection.BMC.Observe(ctx, connection.System)
	return err
}

func TestTheSiteNamesWhatItObservedOnTheResult(t *testing.T) {
	run := func(t *testing.T, kind *outcomeKind, uid string) (result struct {
		ops.Phase
		Cause      ops.CauseReason
		Unsent     bool
		FinalPower *ops.PowerObservation
	}) {
		t.Helper()
		f := newFixture(t, testUUID)
		f.runner.Kinds["DeviceInstallation"] = kind
		stored, err := f.runner.Run(context.Background(), f.assignment(1, uid))
		if err != nil {
			t.Fatal(err)
		}
		result.Phase, result.Cause, result.Unsent, result.FinalPower = stored.Phase, stored.Cause, stored.Unsent, stored.FinalPower
		return result
	}

	t.Run("a refusal before any step sends nothing", func(t *testing.T) {
		got := run(t, &outcomeKind{before: func(context.Context, *Work) error {
			return &Cause{Message: "refused early", Outcome: ops.CauseDiskNotReady}
		}}, "op-unsent")
		if got.Phase != ops.PhaseFailed || !got.Unsent || got.Cause != ops.CauseDiskNotReady {
			t.Fatalf("result = %+v", got)
		}
	})
	t.Run("a named cause after a step", func(t *testing.T) {
		got := run(t, &outcomeKind{err: &Cause{Message: "the fetch window ended", Outcome: ops.CauseInstallerNotStarted}}, "op-named")
		if got.Phase != ops.PhaseFailed || got.Unsent || got.Cause != ops.CauseInstallerNotStarted {
			t.Fatalf("result = %+v", got)
		}
	})
	t.Run("a cause the kind did not name stays unnamed", func(t *testing.T) {
		got := run(t, &outcomeKind{err: &Cause{Message: "something the kind cannot place"}}, "op-unnamed")
		if got.Cause != "" {
			t.Fatalf("result = %+v", got)
		}
	})
	t.Run("a worker that stops on an unplaced error is interrupted", func(t *testing.T) {
		got := run(t, &outcomeKind{err: errors.New("connection reset")}, "op-stopped")
		if got.Cause != ops.CauseInterrupted {
			t.Fatalf("result = %+v", got)
		}
	})
	t.Run("the last power read after the last command is reported", func(t *testing.T) {
		got := run(t, &outcomeKind{after: observePower, err: &Cause{Message: "failed after the read"}}, "op-power")
		if got.FinalPower == nil || got.FinalPower.State != ops.PowerStateOff || got.FinalPower.ObservedAt.IsZero() {
			t.Fatalf("final power = %+v", got.FinalPower)
		}
		succeeded := run(t, &outcomeKind{after: observePower}, "op-power-success")
		if succeeded.Phase != ops.PhaseSucceeded || succeeded.FinalPower == nil {
			t.Fatalf("a success reports %+v", succeeded)
		}
	})
	t.Run("a power command after the last read leaves no reading", func(t *testing.T) {
		got := run(t, &outcomeKind{after: func(ctx context.Context, work *Work) error {
			if err := observePower(ctx, work); err != nil {
				return err
			}
			connection := work.Connection.(*RedfishConnection)
			return connection.BMC.Reset(ctx, connection.System, "On")
		}}, "op-power-reset")
		if got.FinalPower != nil {
			t.Fatalf("final power = %+v", got.FinalPower)
		}
	})
	t.Run("no read reports none", func(t *testing.T) {
		if got := run(t, &outcomeKind{}, "op-no-read"); got.FinalPower != nil {
			t.Fatalf("final power = %+v", got.FinalPower)
		}
	})
}

func TestAnUnobservedReplayIsInterrupted(t *testing.T) {
	f := newFixture(t, testUUID)
	if err := f.runner.Store.Raise(testDevice, 1); err != nil {
		t.Fatal(err)
	}
	if _, err := f.runner.Store.Intend(testDevice, 1, testKey(1, "op-unobserved"), "power-off"); err != nil {
		t.Fatal(err)
	}
	result, err := f.runner.Run(context.Background(), f.assignment(1, "op-unobserved"))
	if err != nil {
		t.Fatal(err)
	}
	if result.Phase != ops.PhaseFailed || result.Cause != ops.CauseInterrupted || result.Unsent {
		t.Fatalf("result = %+v", result)
	}
}

// TestARecordInDoubtIsNeverUnsent: an earlier process may have run the
// assignment, so the result never claims that nothing was sent.
func TestARecordInDoubtIsNeverUnsent(t *testing.T) {
	f := newFixture(t, testUUID)
	f.runner.Begun = &orderedBeginnings{kind: f.kind, read: ErrRecordInDoubt}
	result, err := f.runner.Run(context.Background(), f.assignment(1, "op-doubt"))
	if err != nil {
		t.Fatal(err)
	}
	if result.Phase != ops.PhaseFailed || result.Unsent || f.kind.sends.Load() != 0 {
		t.Fatalf("result = %+v after %d sends", result, f.kind.sends.Load())
	}
}

// TestAResumedRunHasReachedNothingOfItsOwn: Resuming is a takeover, so a
// run that fails right after it reports no step it stopped at, and an undo
// never replaces the step the run reached.
func TestAResumedRunHasReachedNothingOfItsOwn(t *testing.T) {
	now := time.Unix(1700000000, 0)
	work := &Work{clock: func() time.Time { return now }, activity: &activity{report: func(Activity) {}}}
	work.Report(ops.StepResuming, nil)
	if got := work.reached(); got != "" {
		t.Fatalf("reached = %q after Resuming", got)
	}
	work.Report(ops.StepWritingImage, nil)
	work.Undoing(ops.StepResuming)
	if got := work.reached(); got != ops.StepWritingImage {
		t.Fatalf("reached = %q, want %q", got, ops.StepWritingImage)
	}
}
