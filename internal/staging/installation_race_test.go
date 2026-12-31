package staging

import (
	"context"
	"errors"
	"testing"
	"time"

	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/manager"
)

const lateImage = "example-late-image"

// installations is an installer whose cases share one API server. Each case
// has its own Machine, named for it, and adds a server for it.
type installations struct {
	*installer
	servers int
}

func startInstallations(t *testing.T) *installations {
	i := &installations{installer: startStack(t).installer()}
	i.publishImage(imageName, fleetv1.ImageAvailable)
	return i
}

func (i *installations) run(t *testing.T, name string, test func(t *testing.T, machine *fleetv1.Machine)) {
	t.Run(name, func(t *testing.T) {
		outer, provider, public, live := i.t, i.allocator.Provider, i.handler.Public, i.handler.Live
		i.t = t
		defer func() { i.t, i.allocator.Provider, i.handler.Public, i.handler.Live = outer, provider, public, live }()
		i.servers++
		i.server(i.servers)
		test(t, i.bound(name))
	})
}

// machineLater creates a Machine with a server, created after from now.
func (i *installations) machineLater(name string, after time.Duration) *fleetv1.Machine {
	i.servers++
	i.server(i.servers)
	machine := &fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name, CreationTimestamp: metav1.NewTime(time.Now().Add(after))}, Spec: fleetv1.MachineSpec{
		MachineClassRef: fleetv1.LocalReference{Name: className}, MachineProfileRef: fleetv1.LocalReference{Name: profileName}, LocationRef: fleetv1.LocalReference{Name: locationName}}}
	i.createIn(i.public, machine)
	drive(i.t, i.ctx, i.handlerFor(i.public, i.project), i.project, machine, 2)
	return i.getIn(i.public, machine)
}

func (i *installer) request(installation *fleetv1.Installation) manager.ProjectRequest {
	return manager.ProjectRequest{AuthorityID: consumerProject.AuthorityID, ProjectUID: consumerProject.UID, Namespace: installation.Namespace, Name: installation.Name, UID: installation.UID}
}

// make creates an Installation under a name, created after from now.
func (i *installer) make(name string, machine *fleetv1.Machine, image, predecessor string, after time.Duration) *fleetv1.Installation {
	i.t.Helper()
	installation := &fleetv1.Installation{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name, CreationTimestamp: metav1.NewTime(time.Now().Add(after))}, Spec: fleetv1.InstallationSpec{
		MachineRef: fleetv1.MachineReference{Name: machine.Name}, ImageRef: fleetv1.LocalReference{Name: image}, ExpectedPredecessor: fleetv1.InstallationPredecessor{Type: "None"}}}
	if predecessor != "" {
		installation.Spec.ExpectedPredecessor = fleetv1.InstallationPredecessor{Type: "Installation", Name: predecessor}
	}
	if err := i.public.Create(i.ctx, installation); err != nil {
		i.t.Fatal(err)
	}
	return installation
}

func (i *installer) remove(object client.Object) {
	i.t.Helper()
	if err := i.public.Delete(i.ctx, object); err != nil {
		i.t.Fatal(err)
	}
}

// operationsFor are the DeviceInstallations under the Machine's allocation.
func (i *installer) operationsFor(machine *fleetv1.Machine) []ops.DeviceInstallation {
	i.t.Helper()
	var out []ops.DeviceInstallation
	for _, operation := range i.operations() {
		if operation.Spec.Authority.AllocationRef.Name == i.allocationOf(machine).Name {
			out = append(out, operation)
		}
	}
	return out
}

func (i *installer) operationFor(machine *fleetv1.Machine, installation *fleetv1.Installation) *ops.DeviceInstallation {
	i.t.Helper()
	for _, operation := range i.operationsFor(machine) {
		if operation.Labels[ops.LabelInstallationUID] == string(installation.UID) {
			return &operation
		}
	}
	i.t.Fatalf("%s has no operation", installation.Name)
	return nil
}

// end ends an operation 2 seconds ago. One that counts as admitted is admitted
// first, so it has a fence of its own.
func (i *installer) end(operation *ops.DeviceInstallation, phase ops.Phase, reason string, admitted bool) {
	i.t.Helper()
	finished := metav1.NewTime(time.Now().Add(-2 * time.Second).UTC().Truncate(time.Second))
	i.until(operation.Name+" ends "+string(phase), func() bool {
		if err := i.admin.Get(i.ctx, client.ObjectKeyFromObject(operation), operation); err != nil {
			i.t.Fatal(err)
		}
		status := ops.OperationStatus{Phase: phase, Reason: reason, FinishedAt: &finished}
		if admitted {
			if operation.Status.Admission == nil {
				return false
			}
			status.Fence, status.Admission = operation.Status.Fence, operation.Status.Admission
		}
		operation.Status = status
		err := i.admin.Status().Update(i.ctx, operation)
		if err != nil && !apierrors.IsConflict(err) {
			i.t.Fatal(err)
		}
		return err == nil
	})
}

func (i *installer) finish(installation *fleetv1.Installation, phase string) {
	i.t.Helper()
	i.until(installation.Name+" is "+phase, func() bool {
		i.reconcile(installation)
		got := i.current(installation).Status
		if (got.Phase == InstallationReady || got.Phase == InstallationFailed) && got.Phase != phase {
			i.t.Fatalf("%s: %+v", installation.Name, got)
		}
		return got.Phase == phase
	})
}

func (i *installer) refusedFor(installation *fleetv1.Installation, reason string) {
	i.t.Helper()
	i.reconcile(installation)
	assertInstallation(i.t, i.current(installation), InstallationFailed, reason, reason, metav1.ConditionFalse)
}

func (i *installer) waitsFor(installation *fleetv1.Installation, reason string) {
	i.t.Helper()
	i.reconcile(installation)
	assertInstallation(i.t, i.current(installation), InstallationPending, reason, reason, metav1.ConditionUnknown)
}

func (i *installer) names(machine *fleetv1.Machine) string {
	i.t.Helper()
	if ref := i.getIn(i.public, machine).Status.CurrentInstallationRef; ref != nil {
		return ref.Name
	}
	return ""
}

// released releases a deleted Machine's server, which removes the Machine.
func (i *installer) released(machine *fleetv1.Machine) {
	i.t.Helper()
	handler := i.handlerFor(i.public, consumerProject)
	i.until("the Machine is gone", func() bool {
		handler.ReconcileEvent(i.ctx, projectRequest(consumerProject, machine))
		return apierrors.IsNotFound(i.public.Get(i.ctx, client.ObjectKeyFromObject(machine), &fleetv1.Machine{}))
	})
}

// providerHook is the allocator's provider client. during runs once, just
// before a DeviceInstallation is created, as another manager replica would,
// listing runs once, just before they are listed, and lists counts the lists of DeviceInstallations.
type providerHook struct {
	client.Client
	during  func()
	listing func()
	lists   int
}

func (c *providerHook) Create(ctx context.Context, object client.Object, opts ...client.CreateOption) error {
	if _, ok := object.(*ops.DeviceInstallation); ok && c.during != nil {
		during := c.during
		c.during = nil
		during()
	}
	return c.Client.Create(ctx, object, opts...)
}

func (c *providerHook) List(ctx context.Context, list client.ObjectList, opts ...client.ListOption) error {
	if _, ok := list.(*ops.DeviceInstallationList); ok {
		c.lists++
		if listing := c.listing; listing != nil {
			c.listing = nil
			listing()
		}
		options := (&client.ListOptions{}).ApplyOptions(opts)
		if options.LabelSelector == nil || options.LabelSelector.Empty() {
			return errors.New("a list of every DeviceInstallation")
		}
	}
	return c.Client.List(ctx, list, opts...)
}

// TestInstallationsNeverEraseAnother covers requests that compete for one
// server. It and the next two are separate tests so that CI runs them in
// separate jobs.
func TestInstallationsNeverEraseAnother(t *testing.T) {
	i := startInstallations(t)

	for _, tt := range []struct {
		name, reason string
		phase        ops.Phase
		admitted     bool
		refused      string
	}{
		{"waits-then-the-other-succeeds", "", ops.PhaseSucceeded, true, "PredecessorMismatch"},
		{"waits-then-the-other-was-not-admitted", "HolderMismatch", ops.PhaseFailed, false, ""},
		{"waits-then-the-other-was-withdrawn", custody.ReasonWithdrawn, ops.PhaseCancelled, true, ""},
		{"waits-then-the-other-passed-its-deadline", custody.ReasonDeadlineExceeded, ops.PhaseFailed, true, "PredecessorUnknown"},
		{"waits-then-the-evidence-was-rejected", custody.ReasonInvalidEvidence, ops.PhaseFailed, true, "PredecessorUnknown"},
	} {
		i.run(t, tt.name, func(t *testing.T, machine *fleetv1.Machine) {
			first, second := i.ask(machine, imageName, ""), i.ask(machine, imageName, "")
			i.reconcile(first)
			i.waitsFor(second, "PredecessorInstalling")
			written := i.current(second).ResourceVersion
			hook := &providerHook{Client: i.admin}
			i.allocator.Provider = hook
			i.reconcile(second)
			if hook.lists != 1 || i.current(second).ResourceVersion != written {
				t.Fatalf("a waiting Installation listed the installations %d times, resourceVersion %s", hook.lists, i.current(second).ResourceVersion)
			}
			if created := i.operationsFor(machine); len(created) != 1 {
				t.Fatalf("operations = %d, want 1", len(created))
			}
			if tt.phase == ops.PhaseSucceeded {
				i.finish(first, InstallationReady)
			} else {
				i.end(i.operationFor(machine, first), tt.phase, tt.reason, tt.admitted)
				i.reconcile(first)
			}
			switch tt.refused {
			case "":
				i.finish(second, InstallationReady)
				if got := i.names(machine); got != second.Name {
					t.Fatalf("the Machine names %q, want %q", got, second.Name)
				}
			default:
				i.refusedFor(second, tt.refused)
				if created := i.operationsFor(machine); len(created) != 1 {
					t.Fatalf("operations = %d, want 1", len(created))
				}
			}
			if tt.refused == "PredecessorUnknown" {
				// Asked for after the result was known to be unknown.
				i.finish(i.ask(machine, imageName, ""), InstallationReady)
			}
		})
	}

	for _, tt := range []struct {
		name      string
		reinstall bool
		unknown   bool
	}{{name: "two-managers-create-both"}, {name: "two-managers-create-both-reinstalls", reinstall: true}, {name: "two-managers-and-an-unknown-result", unknown: true}} {
		i.run(t, tt.name, func(t *testing.T, machine *fleetv1.Machine) {
			predecessor, before := "", 0
			if tt.reinstall {
				installed := i.ask(machine, imageName, "")
				i.finish(installed, InstallationReady)
				predecessor, before = installed.Name, 1
			}
			one, two := i.ask(machine, imageName, predecessor), i.ask(machine, imageName, predecessor)
			i.allocator.Provider = &providerHook{Client: i.admin, during: func() { i.reconcile(two) }}
			i.reconcile(one)
			if created := i.operationsFor(machine); len(created) != before+2 {
				t.Fatalf("operations = %d, want both of the race", len(created))
			}
			if tt.unknown {
				i.end(i.operationFor(machine, one), ops.PhaseFailed, custody.ReasonDeadlineExceeded, true)
			}
			i.until("both end", func() bool {
				i.reconcile(one)
				i.reconcile(two)
				return i.current(one).Status.CompletedAt != nil && i.current(two).Status.CompletedAt != nil
			})
			won, lost := i.current(one), i.current(two)
			if tt.unknown {
				assertInstallation(t, lost, InstallationFailed, "PredecessorUnknown", "PredecessorUnknown", metav1.ConditionFalse)
				return
			}
			if won.Status.Phase != InstallationReady {
				won, lost = lost, won
			}
			if won.Status.Phase != InstallationReady {
				t.Fatalf("neither ran: %+v %+v", won.Status, lost.Status)
			}
			assertInstallation(t, lost, InstallationFailed, "PredecessorMismatch", "PredecessorMismatch", metav1.ConditionFalse)
			if i.operationFor(machine, lost).Status.Admission != nil {
				t.Fatal("the refused installation was admitted")
			}
			if got := i.names(machine); got != won.Name {
				t.Fatalf("the Machine names %q, but its server runs %q", got, won.Name)
			}
		})
	}

	i.run(t, "the-other-finishes-just-before-the-list", func(t *testing.T, machine *fleetv1.Machine) {
		first, second := i.ask(machine, imageName, ""), i.ask(machine, imageName, "")
		i.reconcile(first)
		i.waitsFor(second, "PredecessorInstalling")
		i.allocator.Provider = &providerHook{Client: i.admin, listing: func() { i.finish(first, InstallationReady) }}
		// The Machine this pass read is stale by now, so its write conflicts.
		if out := i.handler.ReconcileEvent(i.ctx, i.request(second)); !apierrors.IsConflict(out.RetryError) {
			t.Fatalf("retry = %v, want a conflict", out.RetryError)
		}
		i.refusedFor(second, "PredecessorMismatch")
		if created := i.operationsFor(machine); len(created) != 1 {
			t.Fatalf("operations = %d, want 1", len(created))
		}
	})

	i.run(t, "a-chain-of-three", func(t *testing.T, machine *fleetv1.Machine) {
		first := i.ask(machine, imageName, "")
		second := i.ask(machine, imageName, first.Name)
		third := i.ask(machine, imageName, second.Name)
		i.waitsFor(third, "PredecessorInstalling")
		i.waitsFor(second, "PredecessorInstalling")
		i.finish(first, InstallationReady)
		i.waitsFor(third, "PredecessorInstalling")
		i.finish(second, InstallationReady)
		i.finish(third, InstallationReady)
	})

	i.run(t, "the-first-is-reported-last", func(t *testing.T, machine *fleetv1.Machine) {
		first := i.ask(machine, imageName, "")
		i.finish(first, InstallationReady)
		second := i.ask(machine, imageName, first.Name)
		i.finish(second, InstallationReady)
		unreported := i.current(first)
		unreported.Status.Phase = InstallationInstalling
		if err := i.public.Status().Update(i.ctx, unreported); err != nil {
			t.Fatal(err)
		}
		i.reconcile(first)
		if got := i.names(machine); got != second.Name {
			t.Fatalf("the Machine names %q, want %q", got, second.Name)
		}
	})

	i.run(t, "deleted-while-it-runs", func(t *testing.T, machine *fleetv1.Machine) {
		deleted := i.ask(machine, imageName, "")
		i.reconcile(deleted)
		i.remove(i.current(deleted))
		waiting := i.ask(machine, imageName, "")
		i.waitsFor(waiting, "PredecessorInstalling")
		i.until("the operation ends", func() bool { return i.operationFor(machine, deleted).Status.Phase.Ended() })
		i.refusedFor(waiting, "PredecessorMismatch")
		if got := i.names(machine); got != deleted.Name {
			t.Fatalf("the Machine names %q, want %q", got, deleted.Name)
		}
		i.finish(i.ask(machine, imageName, deleted.Name), InstallationReady)
	})
}

// TestAReusedInstallationNameNeverErasesAnother covers Installations whose
// names are used again, and those an earlier Fleet made.
func TestAReusedInstallationNameNeverErasesAnother(t *testing.T) {
	i := startInstallations(t)
	i.run(t, "a-name-used-again-while-another-waits", func(t *testing.T, machine *fleetv1.Machine) {
		original := i.ask(machine, imageName, "")
		i.finish(original, InstallationReady)
		other := i.make("waits-for-its-image", machine, lateImage, original.Name, 0)
		i.waitsFor(other, "Delayed")
		i.remove(i.current(original))
		again := i.make(original.Name, machine, imageName, original.Name, 0)
		i.finish(again, InstallationReady)
		i.publishImage(lateImage, fleetv1.ImageAvailable)
		i.refusedFor(other, "PredecessorMismatch")
		i.finish(i.ask(machine, imageName, again.Name), InstallationReady)
	})
	i.run(t, "a-name-used-again-follows-in-turn", func(t *testing.T, machine *fleetv1.Machine) {
		original := i.ask(machine, imageName, "")
		i.finish(original, InstallationReady)
		i.remove(i.current(original))
		again := i.make(original.Name, machine, imageName, original.Name, 0)
		i.reconcile(again)
		next := i.make("follows-the-second", machine, imageName, original.Name, 2*time.Second)
		i.waitsFor(next, "PredecessorInstalling")
		i.finish(again, InstallationReady)
		i.finish(next, InstallationReady)
	})

	// An earlier Fleet recorded neither a name nor a predecessor.
	unnamed := func(machine *fleetv1.Machine, installation *fleetv1.Installation) {
		operation := i.operationFor(machine, installation)
		operation.Annotations = nil
		if err := i.admin.Update(i.ctx, operation); err != nil {
			i.t.Fatal(err)
		}
	}
	for _, tt := range []struct {
		name, reason string
		admitted     bool
		refused      string
	}{
		{"a-failed-one-has-the-name", "HolderMismatch", false, "PredecessorMismatch"},
		{"one-with-the-name-ended-unknown", custody.ReasonDeadlineExceeded, true, "PredecessorUnknown"},
	} {
		i.run(t, tt.name, func(t *testing.T, machine *fleetv1.Machine) {
			original := i.ask(machine, imageName, "")
			i.finish(original, InstallationReady)
			i.remove(i.current(original))
			again := i.make(original.Name, machine, imageName, original.Name, -time.Minute)
			i.reconcile(again)
			waiting := i.ask(machine, imageName, original.Name)
			i.waitsFor(waiting, "PredecessorInstalling")
			i.end(i.operationFor(machine, again), ops.PhaseFailed, tt.reason, tt.admitted)
			i.reconcile(again)
			i.refusedFor(waiting, tt.refused)
			// The advice leads to an Installation that runs.
			i.finish(i.ask(machine, imageName, original.Name), InstallationReady)
		})
	}

	i.run(t, "a-name-used-again-across-an-upgrade", func(t *testing.T, machine *fleetv1.Machine) {
		original := i.ask(machine, imageName, "")
		i.finish(original, InstallationReady)
		unnamed(machine, original)
		i.remove(i.current(original))
		before := i.make("asked-before", machine, imageName, original.Name, -time.Hour)
		after := i.make("asked-after", machine, lateImage+"-upgrade", original.Name, custody.DefaultSkewMargin+time.Minute)
		i.waitsFor(after, "Delayed")
		again := i.make(original.Name, machine, imageName, original.Name, custody.DefaultSkewMargin+2*time.Minute)
		i.refusedFor(before, "PredecessorMismatch")
		i.finish(again, InstallationReady)
		i.publishImage(lateImage+"-upgrade", fleetv1.ImageAvailable)
		i.refusedFor(after, "PredecessorMismatch")
	})
	i.run(t, "the-machine-names-one-that-ran-before", func(t *testing.T, machine *fleetv1.Machine) {
		original := i.ask(machine, imageName, "")
		i.finish(original, InstallationReady)
		second := i.ask(machine, imageName, original.Name)
		i.reconcile(second)
		i.until("the operation is admitted", func() bool { return i.operationFor(machine, second).Status.Admission != nil })
		unnamed(machine, second)
		i.remove(i.current(second))
		i.until("the operation succeeds", func() bool { return i.operationFor(machine, second).Status.Phase == ops.PhaseSucceeded })
		i.remove(i.current(original))
		if got := i.names(machine); got != original.Name {
			t.Fatalf("the Machine names %q, want %q", got, original.Name)
		}
		i.refusedFor(i.make("asked-for-the-first", machine, imageName, original.Name, -time.Hour), "PredecessorMismatch")
	})

	i.run(t, "made-by-an-earlier-fleet", func(t *testing.T, machine *fleetv1.Machine) {
		first := i.ask(machine, imageName, "")
		i.reconcile(first)
		unnamed(machine, first)
		status := i.current(first)
		status.Status.MachineUID, status.Status.PredecessorUID, status.Status.LastRunUID = "", "", ""
		if err := i.public.Status().Update(i.ctx, status); err != nil {
			t.Fatal(err)
		}
		i.finish(first, InstallationReady)
		if got := i.current(first); i.names(machine) != first.Name || got.Status.MachineUID != string(machine.UID) {
			t.Fatalf("the Machine names %q, status %+v", i.names(machine), got.Status)
		}
		i.finish(i.ask(machine, imageName, first.Name), InstallationReady)
	})
	for _, reinstall := range []bool{false, true} {
		name := "made-by-an-earlier-fleet-and-deleted"
		if reinstall {
			name += "-reinstall"
		}
		i.run(t, name, func(t *testing.T, machine *fleetv1.Machine) {
			predecessor := ""
			if reinstall {
				base := i.ask(machine, imageName, "")
				i.finish(base, InstallationReady)
				predecessor = base.Name
			}
			first := i.ask(machine, imageName, predecessor)
			i.reconcile(first)
			i.until("the operation is admitted", func() bool { return i.operationFor(machine, first).Status.Admission != nil })
			unnamed(machine, first)
			i.remove(i.current(first))
			i.until("the operation succeeds", func() bool { return i.operationFor(machine, first).Status.Phase == ops.PhaseSucceeded })
			early := i.ask(machine, imageName, predecessor)
			i.refusedFor(early, "PredecessorMismatch")
			if reinstall {
			} else {
			}
			i.finish(i.make(name, machine, imageName, predecessor, custody.DefaultSkewMargin+time.Minute), InstallationReady)
		})
	}
}

// TestAnInstallOverAnOSNothingNames sends what the command line sends for a
// Machine that has an OS, or may have one, and names no current installation:
// None, after the person said that the OS may go. It installs, and never over a
// named installation that succeeded in between.
func TestAnInstallOverAnOSNothingNames(t *testing.T) {
	i := startInstallations(t)
	const after = custody.DefaultSkewMargin + time.Minute
	// installed gives the Machine an OS from an earlier Fleet, which recorded
	// no name, and deletes its Installation.
	installed := func(t *testing.T, machine *fleetv1.Machine) {
		t.Helper()
		first := i.ask(machine, imageName, "")
		i.reconcile(first)
		i.until("the operation is admitted", func() bool { return i.operationFor(machine, first).Status.Admission != nil })
		operation := i.operationFor(machine, first)
		operation.Annotations = nil
		if err := i.admin.Update(i.ctx, operation); err != nil {
			t.Fatal(err)
		}
		i.remove(i.current(first))
		i.until("the operation succeeds", func() bool { return i.operationFor(machine, first).Status.Phase == ops.PhaseSucceeded })
		if name := i.names(machine); name != "" {
			t.Fatalf("the Machine names %q", name)
		}
	}
	// failed runs an install that may have changed the disk.
	failed := func(t *testing.T, machine *fleetv1.Machine) {
		t.Helper()
		broken := i.make("broken-"+machine.Name, machine, imageName, "", after)
		i.reconcile(broken)
		i.end(i.operationFor(machine, broken), ops.PhaseFailed, custody.ReasonDeadlineExceeded, true)
		i.reconcile(broken)
		if got := i.current(broken); got.Status.Phase != InstallationFailed || untouched(got) || i.names(machine) != "" {
			t.Fatalf("status = %+v, the Machine names %q", got.Status, i.names(machine))
		}
	}
	for name, before := range map[string][]func(*testing.T, *fleetv1.Machine){
		"installed": {installed}, "unknown": {failed}, "installed-then-unknown": {installed, failed},
	} {
		i.run(t, name, func(t *testing.T, machine *fleetv1.Machine) {
			for _, step := range before {
				step(t, machine)
			}
			i.finish(i.make("over-"+name, machine, imageName, "", 2*after), InstallationReady)
		})
		i.run(t, name+"-and-another-comes-first", func(t *testing.T, machine *fleetv1.Machine) {
			for _, step := range before {
				step(t, machine)
			}
			image := lateImage + "-" + name
			seen := i.make("seen-"+name, machine, image, "", 2*after)
			i.waitsFor(seen, "Delayed")
			unseen := i.make("unseen-"+name, machine, imageName, "", 2*after)
			i.finish(i.make("named-"+name, machine, imageName, "", 2*after), InstallationReady)
			i.publishImage(image, fleetv1.ImageAvailable)
			ran := len(i.operationsFor(machine))
			i.refusedFor(seen, "PredecessorMismatch")
			i.refusedFor(unseen, "PredecessorMismatch")
			i.refusedFor(i.make("later-"+name, machine, imageName, "", 3*after), "PredecessorMismatch")
			if now := len(i.operationsFor(machine)); now != ran {
				t.Fatalf("%d operations, want %d", now, ran)
			}
		})
	}
}

// TestAnInstallationKeepsToItsMachine covers Machines whose names are used
// again, and what Fleet needs to record the one an Installation is for.
func TestAnInstallationKeepsToItsMachine(t *testing.T) {
	i := startInstallations(t)
	usedAgain := func(t *testing.T, machine *fleetv1.Machine, replacedFirst bool) {
		pending, earlier := i.make("pending-"+machine.Name, machine, "example-absent-image", "", 0), i.make("earlier-"+machine.Name, machine, imageName, "", 0)
		i.waitsFor(pending, "Delayed")
		// An earlier Fleet admitted this one and recorded no Machine.
		status := i.current(earlier)
		status.Status = fleetv1.InstallationStatus{Phase: InstallationInstalling, ResolvedImage: &fleetv1.ResolvedImage{Name: imageName, Digest: imageDigest}}
		if err := i.public.Status().Update(i.ctx, status); err != nil {
			t.Fatal(err)
		}
		i.remove(i.getIn(i.public, machine))
		handler := i.handlerFor(i.public, consumerProject)
		i.until("the Machine is gone", func() bool {
			handler.ReconcileEvent(i.ctx, projectRequest(consumerProject, machine))
			return apierrors.IsNotFound(i.public.Get(i.ctx, client.ObjectKeyFromObject(machine), &fleetv1.Machine{}))
		})
		if replacedFirst {
			replacement := i.bound(machine.Name)
			i.refusedFor(pending, "MachineReplaced")
			i.refusedFor(earlier, "MachineReplaced")
			if created := i.operationsFor(replacement); len(created) != 0 {
				t.Fatalf("created %d operations on the new Machine's server", len(created))
			}
			return
		}
		i.refusedFor(pending, "MachineNotFound")
		i.refusedFor(earlier, "MachineNotFound")
		replacement := i.bound(machine.Name)
		i.refusedFor(pending, "MachineNotFound")
		i.refusedFor(earlier, "MachineNotFound")
		if created := i.operationsFor(replacement); len(created) != 0 {
			t.Fatalf("created %d operations on the new Machine's server", len(created))
		}
		i.finish(i.ask(replacement, imageName, ""), InstallationReady)
	}
	i.run(t, "a-machine-used-again", func(t *testing.T, machine *fleetv1.Machine) { usedAgain(t, machine, false) })
	// Fleet looks at the requests again only once the new Machine exists.
	i.run(t, "a-machine-used-again-unseen", func(t *testing.T, machine *fleetv1.Machine) { usedAgain(t, machine, true) })

	// never requires that the request stays refused for the reason, and that
	// the customer's own request runs on the Machine.
	never := func(refused *fleetv1.Installation, reason string, machine *fleetv1.Machine) {
		i.t.Helper()
		i.refusedFor(refused, reason)
		if made := i.operationsFor(machine); len(made) != 0 {
			i.t.Fatalf("created %d operations on the later Machine's server", len(made))
		}
		i.finish(i.make(refused.Name+"-again", machine, imageName, "", 2*time.Hour), InstallationReady)
	}

	i.run(t, "asked-for-ahead-of-its-machine", func(t *testing.T, machine *fleetv1.Machine) {
		ahead := i.make("ahead", &fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Name: "awaited"}}, imageName, "", 0)
		i.refusedFor(ahead, "MachineNotFound")
		never(ahead, "MachineNotFound", i.machineLater("awaited", time.Hour))
	})
	i.run(t, "asked-for-during-the-release", func(t *testing.T, machine *fleetv1.Machine) {
		// Fleet recorded this one's Machine before the release.
		waiting := i.make("waits-for-its-image", machine, "example-absent-image", "", 0)
		i.waitsFor(waiting, "Delayed")
		before := i.make("before-the-release", machine, imageName, "", 0)
		i.remove(i.getIn(i.public, machine))
		during := i.make("during-the-release", machine, imageName, "", time.Minute)
		for _, refused := range []*fleetv1.Installation{waiting, before, during} {
			i.refusedFor(refused, "MachineDeleting")
			if got := i.current(refused).Status; got.MachineUID != string(machine.UID) || !untouched(i.current(refused)) {
				t.Fatalf("%s: status = %+v", refused.Name, got)
			}
		}
		i.released(machine)
		never(during, "MachineDeleting", i.machineLater(machine.Name, time.Hour))
	})
	i.run(t, "first-seen-after-the-next-machine", func(t *testing.T, machine *fleetv1.Machine) {
		before := i.make("unseen-before-the-release", machine, imageName, "", 0)
		i.remove(i.getIn(i.public, machine))
		during := i.make("unseen-during-the-release", machine, imageName, "", time.Minute)
		i.released(machine)
		between := i.make("unseen-between-machines", machine, imageName, "", 2*time.Minute)
		next := i.machineLater(machine.Name, time.Hour)
		i.refusedFor(before, "MachineReplaced")
		never(between, "MachineReplaced", next)
		// Seen only after the customer's own install on the new Machine.
		i.refusedFor(during, "MachineReplaced")
	})
	i.run(t, "recorded-on-a-later-machine-by-an-earlier-fleet", func(t *testing.T, machine *fleetv1.Machine) {
		early := i.make("early", &fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Name: "later"}}, imageName, "", 0)
		later := i.machineLater("later", time.Hour)
		status := i.current(early)
		status.Status = fleetv1.InstallationStatus{Phase: InstallationPending, MachineUID: string(later.UID), PredecessorUID: custody.NoPredecessor, LastRunUID: custody.NoPredecessor}
		if err := i.public.Status().Update(i.ctx, status); err != nil {
			t.Fatal(err)
		}
		never(early, "MachineReplaced", later)
	})
}

// TestAnInstallationReadsItsMachinePastTheCache covers a cache that shows an
// Installation before its Machine or its operation.
func TestAnInstallationReadsItsMachinePastTheCache(t *testing.T) {
	i := startInstallations(t)
	i.run(t, "asked-for-at-once-after-its-machine", func(t *testing.T, machine *fleetv1.Machine) {
		now := time.Now().Truncate(time.Second)
		fresh := i.machineLater("fresh", time.Until(now))
		installation := i.make("at-once", fresh, imageName, "", 0)
		installation.CreationTimestamp = fresh.CreationTimestamp
		if err := i.public.Update(i.ctx, installation); err != nil {
			t.Fatal(err)
		}
		if got := i.current(installation); !got.CreationTimestamp.Equal(&fresh.CreationTimestamp) {
			t.Fatalf("created %s and %s, want the same second", fresh.CreationTimestamp, got.CreationTimestamp)
		}
		// The cache has the Installation and not yet its Machine.
		i.handler.Public = withoutMachines{i.public}
		var behind manager.InProgressError
		if out := i.handler.ReconcileEvent(i.ctx, i.request(installation)); !errors.As(out.RetryError, &behind) {
			t.Fatalf("retry = %v, want to wait for the cache", out.RetryError)
		}
		if got := i.current(installation).Status; got.Phase != "" {
			t.Fatalf("status = %+v", got)
		}
		// A live read that fails decides nothing either.
		i.handler.Live = failingPublic{i.public, fresh.Name}
		if out := i.handler.ReconcileEvent(i.ctx, i.request(installation)); !errors.Is(out.RetryError, errInternal) {
			t.Fatalf("retry = %v", out.RetryError)
		}
		assertInstallation(t, i.current(installation), InstallationPending, "Delayed", "Delayed", metav1.ConditionUnknown)
		i.handler.Public, i.handler.Live = i.public, i.public
		i.finish(installation, InstallationReady)
	})
	i.run(t, "a-refusal-looks-for-its-operation-past-the-cache", func(t *testing.T, machine *fleetv1.Machine) {
		installation := i.ask(machine, imageName, "")
		i.reconcile(installation)
		// Fleet stopped between creating the operation and reporting it.
		status := i.current(installation)
		status.Status = fleetv1.InstallationStatus{MachineUID: status.Status.MachineUID, PredecessorUID: status.Status.PredecessorUID, LastRunUID: status.Status.LastRunUID}
		if err := i.public.Status().Update(i.ctx, status); err != nil {
			t.Fatal(err)
		}
		i.remove(i.getIn(i.public, machine))
		provider := i.handler.Provider
		t.Cleanup(func() { i.handler.Provider = provider })
		i.handler.Provider = withoutOperations{provider}
		i.reconcile(installation)
		assertInstallation(t, i.current(installation), InstallationInstalling, "Delayed", "Delayed", metav1.ConditionUnknown)
	})
}

// TestAnInstallationsStatusKeepsToItsMachine covers what an Installation's
// status says and records of its Machine.
func TestAnInstallationsStatusKeepsToItsMachine(t *testing.T) {
	i := startInstallations(t)
	i.run(t, "says-why-fleet-tries-again", i.saysWhyFleetTriesAgain)
	i.run(t, "keeps-its-status-without-its-machine", i.keepsItsStatusWithoutItsMachine)
	i.run(t, "refuses-first-boot-data-by-name", i.refusesFirstBootDataByName)
	i.run(t, "refuses-without-internal-names", i.refusesWithoutInternalNames)
	i.run(t, "waits-without-internal-names", i.waitsWithoutInternalNames)
	i.run(t, "installs-only-from-the-first-step", i.installsOnlyFromTheFirstStep)
	i.run(t, "keeps-its-earlier-status-without-its-machine", i.keepsItsEarlierStatusWithoutItsMachine)

	// Last, because it changes the API server's schema.
	i.run(t, "the-api-does-not-store-the-record", func(t *testing.T, machine *fleetv1.Machine) {
		installation := i.ask(machine, imageName, "")
		mirror := &fleetv1.Installation{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: installation.Name}, Spec: installation.Spec}
		i.create(mirror)
		i.dropRecordedFields(mirror)
		// Status writes go to the real API server, and what it stored is
		// copied back, as a consumer project with the older schema.
		i.handler.Public = interceptor.NewClient(i.public.(client.WithWatch), interceptor.Funcs{SubResourceUpdate: func(ctx context.Context, c client.Client, _ string, object client.Object, opts ...client.SubResourceUpdateOption) error {
			written, ok := object.(*fleetv1.Installation)
			if !ok {
				return c.Status().Update(ctx, object, opts...)
			}
			meta := written.ObjectMeta
			var stored fleetv1.Installation
			if err := i.admin.Get(ctx, client.ObjectKeyFromObject(mirror), &stored); err != nil {
				return err
			}
			written.ObjectMeta = stored.ObjectMeta
			if err := i.admin.Status().Update(ctx, written); err != nil {
				return err
			}
			stored = fleetv1.Installation{}
			if err := i.admin.Get(ctx, client.ObjectKeyFromObject(mirror), &stored); err != nil {
				return err
			}
			stored.ObjectMeta = meta
			if err := c.Status().Update(ctx, &stored); err != nil {
				return err
			}
			written.ObjectMeta = stored.ObjectMeta
			return nil
		}})
		out := i.handler.ReconcileEvent(i.ctx, i.request(installation))
		if !errors.Is(out.RetryError, errMachineNotRecorded) || len(i.operationsFor(machine)) != 0 {
			t.Fatalf("retry = %v, operations = %d", out.RetryError, len(i.operationsFor(machine)))
		}
		assertInstallation(t, i.current(installation), InstallationPending, "Delayed", "Delayed", metav1.ConditionUnknown)
		i.handler.Public = i.public
		i.finish(installation, InstallationReady)
	})
}

// withoutMachines is a cache of the consumer project that has no Machine yet.
type withoutMachines struct{ client.Client }

func (c withoutMachines) Get(ctx context.Context, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
	if _, ok := object.(*fleetv1.Machine); ok {
		return apierrors.NewNotFound(fleetv1.GroupVersion.WithResource("machines").GroupResource(), key.Name)
	}
	return c.Client.Get(ctx, key, object, opts...)
}

// withoutOperations is a provider cache that has no DeviceInstallation yet.
type withoutOperations struct{ client.Client }

func (c withoutOperations) Get(ctx context.Context, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
	if _, ok := object.(*ops.DeviceInstallation); ok {
		return apierrors.NewNotFound(ops.GroupVersion.WithResource("deviceinstallations").GroupResource(), key.Name)
	}
	return c.Client.Get(ctx, key, object, opts...)
}

// dropRecordedFields serves the Installation schema of an earlier Fleet, and
// waits until the API server drops the fields.
func (i *installer) dropRecordedFields(probe *fleetv1.Installation) {
	i.t.Helper()
	scheme := runtime.NewScheme()
	if err := apiextensionsv1.AddToScheme(scheme); err != nil {
		i.t.Fatal(err)
	}
	api, err := client.New(i.config, client.Options{Scheme: scheme})
	if err != nil {
		i.t.Fatal(err)
	}
	crd := &apiextensionsv1.CustomResourceDefinition{}
	if err := api.Get(i.ctx, client.ObjectKey{Name: "installations.metal.datumapis.com"}, crd); err != nil {
		i.t.Fatal(err)
	}
	for _, field := range []string{"machineUID", "predecessorUID", "lastRunUID"} {
		status := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["status"]
		if _, ok := status.Properties[field]; !ok {
			i.t.Fatalf("the Installation CRD has no status.%s", field)
		}
		delete(status.Properties, field)
	}
	if err := api.Update(i.ctx, crd); err != nil {
		i.t.Fatal(err)
	}
	i.until("the API server drops the fields", func() bool {
		var stored fleetv1.Installation
		if err := i.admin.Get(i.ctx, client.ObjectKeyFromObject(probe), &stored); err != nil {
			return false
		}
		stored.Status.MachineUID = "probe"
		if err := i.admin.Status().Update(i.ctx, &stored); err != nil {
			return false
		}
		var after fleetv1.Installation
		return i.admin.Get(i.ctx, client.ObjectKeyFromObject(probe), &after) == nil && after.Status.MachineUID == ""
	})
}
