package custody

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
)

// TestAWipeReportsItsStepsAsStatusOnly admits a release wipe and copies the
// site's step reports to its status. Reports are ordered by their series
// and sequence, never by a clock; a duplicate changes nothing; a report for
// anything but the running wipe is dropped. Custody never changes, and no
// report proves the wipe.
func TestAWipeReportsItsStepsAsStatusOnly(t *testing.T) {
	e := startEnv(t)
	admit := func(t *testing.T, n int, allocation string) (*env, *ops.DeviceWipe, *ops.DeviceCustody) {
		t.Helper()
		e := e.sub(t)
		device := e.verified(fmt.Sprintf("server-example-%d", n), uid(n), fmt.Sprintf("%064x", n))
		e.allocation(device, allocation, "Releasing")
		if err := e.coord.Claim(e.ctx, device.Name, device.UID, allocation); err != nil {
			t.Fatal(err)
		}
		if err := e.coord.BeginRelease(e.ctx, device.Name, allocation); err != nil {
			t.Fatal(err)
		}
		wipe := e.wipe(device, allocation, 1)
		e.settle(device.Name)
		state := e.custody(device.Name)
		if active := state.Spec.ActiveOperation; active == nil || active.Name != wipe.Name {
			t.Fatalf("active = %+v, want the wipe admitted", active)
		}
		return e, wipe, state
	}
	report := func(e *env, wipe *ops.DeviceWipe, state *ops.DeviceCustody, step string, series time.Time, sequence int64) SiteActivity {
		active := state.Spec.ActiveOperation
		now := e.clock.Now()
		return SiteActivity{Device: state.Name, Operation: active.OperationReference, Fence: active.CurrentFence(), Step: step,
			StepStartedAt: now, ReportedAt: now, Series: series, Sequence: sequence}
	}
	site := func(state *ops.DeviceCustody) string { return state.Spec.ActiveOperation.Site }
	events := func(e *env, name string) []corev1.Event {
		t.Helper()
		var list corev1.EventList
		if err := e.admin.List(e.ctx, &list, client.InNamespace("default")); err != nil {
			t.Fatal(err)
		}
		var out []corev1.Event
		for _, event := range list.Items {
			if event.InvolvedObject.Name == name {
				out = append(out, event)
			}
		}
		return out
	}

	t.Run("a later report replaces an earlier one, and an earlier one is stale", func(t *testing.T) {
		e, wipe, state := admit(t, 801, "alloc-progress-order")
		series := e.clock.Now().Add(-time.Hour)
		deadline := e.clock.Now().Add(20 * time.Minute)
		second := report(e, wipe, state, ops.StepAwaitingInstaller, series, 2)
		second.StepDeadline = &deadline
		if err := e.coord.AcceptActivity(e.ctx, site(state), second); err != nil {
			t.Fatal(err)
		}
		// The first report arrives late, with a later clock than the
		// second: its sequence, not its time, puts it before.
		e.clock.Advance(time.Minute)
		first := report(e, wipe, state, ops.StepPoweringOff, series, 1)
		if err := e.coord.AcceptActivity(e.ctx, site(state), first); !errors.Is(err, ErrActivityRefused) {
			t.Fatalf("an earlier report = %v, want it dropped", err)
		}
		progress := e.status(wipe).Progress
		if progress == nil || progress.Step != ops.StepAwaitingInstaller || progress.Sequence != 2 || progress.StepDeadline == nil || !progress.StepDeadline.Time.Equal(deadline) {
			t.Fatalf("progress = %+v, want the second report", progress)
		}
		// A recreated handoff numbers from 1 again, in a later series.
		recreated := report(e, wipe, state, ops.StepInstallerRunning, series.Add(time.Minute), 1)
		if err := e.coord.AcceptActivity(e.ctx, site(state), recreated); err != nil {
			t.Fatal(err)
		}
		if progress := e.status(wipe).Progress; progress.Step != ops.StepInstallerRunning || progress.Sequence != 1 {
			t.Fatalf("progress = %+v, want the recreated handoff's report", progress)
		}
	})

	t.Run("a duplicate changes nothing and records no second Event", func(t *testing.T) {
		e, wipe, state := admit(t, 802, "alloc-progress-dup")
		series := e.clock.Now()
		first := report(e, wipe, state, ops.StepPoweringOff, series, 1)
		if err := e.coord.AcceptActivity(e.ctx, site(state), first); err != nil {
			t.Fatal(err)
		}
		e.status(wipe)
		version := wipe.ResourceVersion
		if err := e.coord.AcceptActivity(e.ctx, site(state), first); err != nil {
			t.Fatalf("a duplicate = %v, want nil", err)
		}
		if e.status(wipe); wipe.ResourceVersion != version {
			t.Fatal("a duplicate report wrote the status")
		}
		if got := events(e, wipe.Name); len(got) != 1 || got[0].Reason != ops.StepPoweringOff || got[0].Type != corev1.EventTypeNormal || got[0].InvolvedObject.UID != wipe.UID {
			t.Fatalf("wipe Events = %+v, want one PoweringOff", got)
		}
		device := events(e, state.Name)
		if len(device) != 1 || device[0].InvolvedObject.Kind != "Device" || string(device[0].InvolvedObject.UID) != state.Labels[ops.LabelDeviceUID] {
			t.Fatalf("Device Events = %+v, want one on the Device", device)
		}
		// The same step taken again, after the erase, is a second Event.
		e.clock.Advance(2 * time.Hour)
		if err := e.coord.AcceptActivity(e.ctx, site(state), report(e, wipe, state, ops.StepErasing, series, 2)); err != nil {
			t.Fatal(err)
		}
		e.clock.Advance(time.Minute)
		if err := e.coord.AcceptActivity(e.ctx, site(state), report(e, wipe, state, ops.StepPoweringOff, series, 3)); err != nil {
			t.Fatal(err)
		}
		var off int
		for _, event := range events(e, wipe.Name) {
			if event.Reason == ops.StepPoweringOff {
				off++
			}
		}
		if off != 2 {
			t.Fatalf("%d PoweringOff Events, want 2", off)
		}
	})

	t.Run("a report for anything but the running wipe is dropped", func(t *testing.T) {
		e, wipe, state := admit(t, 803, "alloc-progress-drop")
		series := e.clock.Now()
		good := report(e, wipe, state, ops.StepErasing, series, 1)
		for name, change := range map[string]func(*SiteActivity) string{
			"an older fence":    func(r *SiteActivity) string { r.Fence--; return site(state) },
			"another operation": func(r *SiteActivity) string { r.Operation.Name += "-other"; return site(state) },
			"another kind":      func(r *SiteActivity) string { r.Operation.Kind = "DeviceInstallation"; return site(state) },
			"an unknown step":   func(r *SiteActivity) string { r.Step = "Succeeded"; return site(state) },
			"no sequence":       func(r *SiteActivity) string { r.Sequence = 0; return site(state) },
			"no series":         func(r *SiteActivity) string { r.Series = time.Time{}; return site(state) },
			"another site":      func(r *SiteActivity) string { return "site-example-other" },
		} {
			bad := good
			from := change(&bad)
			if name == "another site" && site(state) == "" {
				continue
			}
			if err := e.coord.AcceptActivity(e.ctx, from, bad); !errors.Is(err, ErrActivityRefused) {
				t.Fatalf("%s: %v, want dropped", name, err)
			}
		}
		if progress := e.status(wipe).Progress; progress != nil {
			t.Fatalf("progress = %+v, want none", progress)
		}
	})

	t.Run("the server's last report is set no later than the site's write", func(t *testing.T) {
		e, wipe, state := admit(t, 804, "alloc-progress-clamp")
		ahead := e.clock.Now().Add(5 * time.Minute)
		r := report(e, wipe, state, ops.StepErasing, e.clock.Now(), 1)
		r.LastReportAt = &ahead
		if err := e.coord.AcceptActivity(e.ctx, site(state), r); err != nil {
			t.Fatal(err)
		}
		if progress := e.status(wipe).Progress; progress.LastReportAt == nil || !progress.LastReportAt.Time.Equal(progress.ReportedAt.Time) {
			t.Fatalf("progress = %+v, want the last report set to the write", progress)
		}
	})

	t.Run("reconciles keep the progress and write nothing", func(t *testing.T) {
		e, wipe, state := admit(t, 805, "alloc-progress-keep")
		if err := e.coord.AcceptActivity(e.ctx, site(state), report(e, wipe, state, ops.StepErasing, e.clock.Now(), 1)); err != nil {
			t.Fatal(err)
		}
		kept := e.status(wipe).Progress
		version := wipe.ResourceVersion
		for range 5 {
			e.settle(state.Name)
		}
		if progress := e.status(wipe).Progress; !reflect.DeepEqual(progress, kept) || wipe.ResourceVersion != version {
			t.Fatalf("progress = %+v at %s, want %+v kept at %s", progress, wipe.ResourceVersion, kept, version)
		}
	})

	t.Run("progress is not evidence", func(t *testing.T) {
		e, wipe, state := admit(t, 806, "alloc-progress-evidence")
		before := e.custody(state.Name).Spec
		series := e.clock.Now()
		for index, step := range ops.StepNames(ops.WipeSteps) {
			e.clock.Advance(time.Minute)
			if err := e.coord.AcceptActivity(e.ctx, site(state), report(e, wipe, state, step, series, int64(index+1))); err != nil {
				t.Fatalf("%s: %v", step, err)
			}
		}
		e.settle(state.Name)
		if after := e.custody(state.Name).Spec; !reflect.DeepEqual(after, before) {
			t.Fatalf("custody changed under progress:\n%+v\n%+v", before, after)
		}
		if status := e.status(wipe); status.Phase != ops.PhaseAdmitted || status.Evidence != nil {
			t.Fatalf("status = %s with evidence %v, want Admitted with none", status.Phase, status.Evidence)
		}
		// Every step reported, the last CheckingEvidence: a success with no
		// evidence still proves nothing.
		if err := e.result(state.Name, ops.PhaseSucceeded, ""); err != nil {
			t.Fatal(err)
		}
		e.settle(state.Name)
		status := e.requirePhase(wipe, ops.PhaseFailed, ReasonInvalidEvidence)
		if status.Progress != nil {
			t.Fatalf("an ended wipe keeps progress %+v", status.Progress)
		}
		if gates := e.custody(state.Name).Spec.Holder.OpenGates; !slices.Contains(gates, ops.GateCleaning) {
			t.Fatalf("open gates = %v, want Cleaning still open", gates)
		}
		// The end Event names the outcome: a success that proves nothing is
		// unknown, never a plain failure.
		var ended []corev1.Event
		for _, event := range events(e, wipe.Name) {
			if event.Reason == string(ops.ResultUnknown) {
				ended = append(ended, event)
			}
		}
		if len(ended) != 1 || ended[0].Type != corev1.EventTypeWarning {
			t.Fatalf("end Events = %+v, want one Warning", ended)
		}
		// A report after the end changes nothing.
		if err := e.coord.AcceptActivity(e.ctx, site(state), report(e, wipe, state, ops.StepErasing, series, 99)); !errors.Is(err, ErrActivityRefused) {
			t.Fatalf("a report after the end = %v, want dropped", err)
		}
	})

	// A racing refusal can end an operation that custody still holds, so
	// the status alone has to refuse the report.
	t.Run("a report for an ended wipe that custody still holds is dropped", func(t *testing.T) {
		e, wipe, state := admit(t, 807, "alloc-progress-ended")
		series := e.clock.Now()
		status := e.status(wipe)
		status.Phase = ops.PhaseFailed
		wipe.Status = status
		if err := e.admin.Status().Update(e.ctx, wipe); err != nil {
			t.Fatal(err)
		}
		if active := e.custody(state.Name).Spec.ActiveOperation; active == nil || active.Name != wipe.Name {
			t.Fatalf("active = %+v, want custody still holding the wipe", active)
		}
		if err := e.coord.AcceptActivity(e.ctx, site(state), report(e, wipe, state, ops.StepErasing, series, 1)); !errors.Is(err, ErrActivityRefused) {
			t.Fatalf("a report after the end = %v, want dropped", err)
		}
		if progress := e.status(wipe).Progress; progress != nil {
			t.Fatalf("progress = %+v, want none", progress)
		}
		if got := events(e, wipe.Name); len(got) != 0 {
			t.Fatalf("Events = %+v, want none", got)
		}
	})

	t.Run("an Event that cannot be written does not hold back the status", func(t *testing.T) {
		e, wipe, state := admit(t, 808, "alloc-progress-noevent")
		base, err := client.NewWithWatch(e.config, client.Options{Scheme: e.scheme})
		if err != nil {
			t.Fatal(err)
		}
		var refused int
		e.coord = e.coordinator(interceptor.NewClient(base, interceptor.Funcs{
			Create: func(ctx context.Context, c client.WithWatch, object client.Object, options ...client.CreateOption) error {
				if _, ok := object.(*corev1.Event); ok {
					refused++
					return errors.New("the Events API is unavailable")
				}
				return c.Create(ctx, object, options...)
			},
		}))
		if err := e.coord.AcceptActivity(e.ctx, site(state), report(e, wipe, state, ops.StepErasing, e.clock.Now(), 1)); err != nil {
			t.Fatal(err)
		}
		if progress := e.status(wipe).Progress; progress == nil || progress.Step != ops.StepErasing {
			t.Fatalf("progress = %+v, want the report", progress)
		}
		// One for the operation and one for its Device.
		if refused != 2 {
			t.Fatalf("%d step Events refused, want 2", refused)
		}
		if err := e.result(state.Name, ops.PhaseFailed, ""); err != nil {
			t.Fatal(err)
		}
		e.settle(state.Name)
		e.requirePhase(wipe, ops.PhaseFailed, "")
		if refused != 4 {
			t.Fatalf("%d Events refused, want the 2 end Events as well", refused)
		}
	})
}
