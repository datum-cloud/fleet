package redfishwork

import (
	"context"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/sealed"
)

// customer turns the run into an allocation's install, whose disk boot the
// worker confirms and whose window closes only for its owner.
func (r *installRun) customer(t *testing.T) {
	t.Helper()
	const allocation, requestUID = "alloc-example", "00000000-0000-4000-8000-000000000001"
	spec := r.spec
	spec.Authority = ops.Authority{AllocationRef: &ops.LocalReference{Name: allocation}}
	spec.DeviceRef.Name = strings.TrimPrefix(device, "default/")
	spec.HTTPSInstall = &ops.HTTPSInstallInput{BootMACAddress: mac}
	r.reassign(t, spec)
	r.work.Operation.Name = custody.InstallationName(allocation, requestUID)
	r.work.Deadline = r.work.AdmittedAt.Add(custody.ServiceInstallationDeadline)
	r.work.Snapshot.Extra[custody.SnapshotInstallationUID] = requestUID
	if spec.PublicUserData != "" {
		// The digest custody records at admission.
		maps.Copy(r.work.Snapshot.Extra, sealed.PublicUserDataSnapshot(r.work.Operation.Name, spec.PublicUserData))
	}
	r.bmc.lab.operation = r.work.Key()
	r.bmc.key = httpsboot.WindowKey(r.work.Key())
}

// endpointCalls are the calls the worker makes of the endpoint once, each in
// the install that makes it. The open and the reads before an effect are in
// TestHTTPSInstallOutlivesAnEndpointThatIsBeingReplaced.
var endpointCalls = []struct {
	name, call string
	customer   bool
}{
	{"the loader digest", awayLoader, false},
	{"the disk boot confirmation", awayConfirm, true},
	{"the close", awayClose, false},
	{"the owner's close", awayOwnedClose, true},
}

// An endpoint process that is being replaced refuses the connection or
// answers 503 for a moment. Every call the worker makes once is sent again
// until the endpoint answers, so a rollout at that moment does not fail the
// step, and the endpoint applies each call once.
func TestHTTPSInstallRepeatsEveryCallAnEndpointCouldNotAnswer(t *testing.T) {
	for _, tc := range endpointCalls {
		t.Run(tc.name+" is sent again until it is answered", func(t *testing.T) {
			r := newInstallRun(t)
			if tc.customer {
				r.customer(t)
			}
			r.worker.EndpointWait, r.worker.EndpointRetry = 5*time.Second, time.Millisecond
			r.endpoint.away[tc.call] = 3
			result, evidence := r.run(t)
			if result.Phase != ops.PhaseSucceeded {
				t.Fatalf("%+v", result)
			}
			if !slices.ContainsFunc(evidence.Steps, func(step ops.StepEvidence) bool { return step.Name == stepInstallClose }) {
				t.Fatalf("the install did not close its window: %+v", evidence.Steps)
			}
			r.endpoint.mu.Lock()
			defer r.endpoint.mu.Unlock()
			if r.endpoint.away[tc.call] != 0 || r.endpoint.applied[tc.call] != 1 {
				t.Fatalf("the endpoint was away for %d more calls and applied %d", r.endpoint.away[tc.call], r.endpoint.applied[tc.call])
			}
		})
		// The request arrived and its answer did not. The call is sent again,
		// the endpoint answers the repeat as it would have the first, and the
		// install goes on.
		t.Run(tc.name+" is sent again after a lost answer", func(t *testing.T) {
			r := newInstallRun(t)
			if tc.customer {
				r.customer(t)
			}
			r.worker.EndpointWait, r.worker.EndpointRetry = 5*time.Second, time.Millisecond
			r.endpoint.lostAnswers[tc.call] = 1
			result, _ := r.run(t)
			if result.Phase != ops.PhaseSucceeded {
				t.Fatalf("%+v", result)
			}
			status, _ := r.endpoint.window(r.bmc.key)
			if !status.Closed || (tc.customer && status.ReportPhase != httpsboot.ReportPhaseDiskBoot) {
				t.Fatalf("the window after the install: %+v", status)
			}
			r.endpoint.mu.Lock()
			defer r.endpoint.mu.Unlock()
			if r.endpoint.applied[tc.call] != 2 {
				t.Fatalf("the endpoint saw the call %d times, want the one whose answer was lost and its repeat", r.endpoint.applied[tc.call])
			}
		})
	}

	// The confirmation was refused for good and the worker reads the window
	// to see whether it landed. That read is sent again too.
	t.Run("the read after a refused confirmation is sent again", func(t *testing.T) {
		r := newInstallRun(t)
		r.customer(t)
		r.worker.EndpointWait, r.worker.EndpointRetry = 5*time.Second, time.Millisecond
		r.endpoint.lostDiskBootReply = true
		r.endpoint.onConfirm = func() { r.endpoint.unavailable = 3 }
		if result, _ := r.run(t); result.Phase != ops.PhaseSucceeded {
			t.Fatalf("%+v", result)
		}
	})
}

// An endpoint that never answers a call is never read as having applied it.
// The step ends as it did before the call was repeated: unknown or failed,
// and never done.
func TestHTTPSInstallACallNeverAnsweredIsNeverDone(t *testing.T) {
	for _, tc := range endpointCalls {
		t.Run(tc.name, func(t *testing.T) {
			r := newInstallRun(t)
			if tc.customer {
				r.customer(t)
			}
			r.worker.EndpointWait, r.worker.EndpointRetry = 30*time.Millisecond, time.Millisecond
			r.endpoint.away[tc.call] = 1 << 30
			var result custody.SiteResult
			var evidence ops.InstallationEvidence
			if tc.call == awayOwnedClose {
				// An allocation's install is not done until its window is
				// closed, so the worker keeps asking until the operation
				// ends. The run is stopped as its deadline would, once the
				// close was asked for again: a deadline on the clock can
				// pass before a slow run reaches the close at all.
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				r.endpoint.onAway = func(call string, asked int) {
					if call == awayOwnedClose && asked == 3 {
						cancel()
					}
				}
				result, _ = r.runWith(ctx)
			} else {
				result, evidence = r.run(t)
			}
			r.endpoint.mu.Lock()
			applied, asked := r.endpoint.applied[tc.call], 1<<30-r.endpoint.away[tc.call]
			r.endpoint.mu.Unlock()
			if applied != 0 || asked < 2 {
				t.Fatalf("the endpoint applied %d calls and was asked %d times, want none applied and the call repeated", applied, asked)
			}
			switch tc.call {
			case awayLoader:
				if result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, "the boot endpoint is unreachable or failed TLS verification") {
					t.Fatalf("%+v", result)
				}
				if opens, _ := r.endpoint.counts(); opens != 0 {
					t.Fatal("a window was opened at an endpoint whose loader could not be read")
				}
			case awayConfirm:
				if result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, "the endpoint has not confirmed the disk boot report phase") {
					t.Fatalf("%+v", result)
				}
				if !custody.Unproven(ops.OperationStatus{Phase: result.Phase, Reason: result.Reason, AdmittedAt: &metav1.Time{Time: r.work.AdmittedAt}}) {
					t.Fatalf("custody takes %q as proof that nothing ran", result.Reason)
				}
			case awayOwnedClose:
				if result.Phase == ops.PhaseSucceeded {
					t.Fatalf("an allocation's install whose window never closed succeeded: %+v", result)
				}
				if status, _ := r.endpoint.window(r.bmc.key); status.Closed {
					t.Fatal("the test's endpoint closed a window it never answered for")
				}
			default:
				// The install is verified, and its evidence names the close
				// that failed instead of a close that was done.
				if result.Phase != ops.PhaseSucceeded {
					t.Fatalf("%+v", result)
				}
				names := func(step string) bool {
					return slices.ContainsFunc(evidence.Steps, func(e ops.StepEvidence) bool { return e.Name == step })
				}
				if names(stepInstallClose) || !names(closeFailedStep) {
					t.Fatalf("a close the endpoint never answered is in the evidence as done: %+v", evidence.Steps)
				}
				if status, _ := r.endpoint.window(r.bmc.key); status.Closed {
					t.Fatal("the test's endpoint closed a window it never answered for")
				}
			}
		})
	}
}

// A new site process closes a window an earlier one opened, with the owner
// the endpoint reports. The read and the close are both sent again while the
// endpoint cannot answer.
func TestHTTPSInstallAnAdoptedWindowIsClosedAcrossAnEndpointRollout(t *testing.T) {
	r := newInstallRun(t)
	r.customer(t)
	r.lateRestart(t, "Once", rightAfterAdmission)
	r.worker.EndpointWait, r.worker.EndpointRetry = 5*time.Second, time.Millisecond
	r.endpoint.mu.Lock()
	r.endpoint.unavailable, r.endpoint.away[awayOwnedClose] = 2, 3
	r.endpoint.mu.Unlock()
	result, _ := r.run(t)
	if result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, "already holds this operation's install window") {
		t.Fatalf("%+v", result)
	}
	if status, _ := r.endpoint.window(r.bmc.key); !status.Closed {
		t.Fatal("the adopted window was left open")
	}
	r.endpoint.mu.Lock()
	defer r.endpoint.mu.Unlock()
	if r.endpoint.away[awayOwnedClose] != 0 || r.endpoint.applied[awayOwnedClose] != 1 {
		t.Fatalf("the endpoint was away for %d more closes and applied %d", r.endpoint.away[awayOwnedClose], r.endpoint.applied[awayOwnedClose])
	}
}

// During a rollout from one boot image to the next, a process that serves
// another image than the open names answers that another process may serve
// it. The worker sends the open again and it lands on a process with the
// image. When every process answers so, the install is refused as it is for
// an endpoint on another build, with nothing sent to the server.
func TestHTTPSInstallOpensAcrossARolloutToAnotherImage(t *testing.T) {
	t.Run("the open reaches a process with the image", func(t *testing.T) {
		r := newInstallRun(t)
		r.worker.EndpointWait, r.worker.EndpointRetry = 5*time.Second, time.Millisecond
		r.endpoint.otherImageOpens = 3
		if result, _ := r.run(t); result.Phase != ops.PhaseSucceeded {
			t.Fatalf("%+v", result)
		}
		if opens, _ := r.endpoint.counts(); opens != 4 {
			t.Fatalf("%d opens, want the three a process with another image answered and the one that landed", opens)
		}
	})
	t.Run("no process serves the image", func(t *testing.T) {
		r := newInstallRun(t)
		r.worker.EndpointWait, r.worker.EndpointRetry = 30*time.Millisecond, time.Millisecond
		r.endpoint.otherImageOpens = 1 << 30
		result, _ := r.run(t)
		if result.Phase != ops.PhaseFailed || result.Reason != custody.ReasonMediaWindowRefused || !strings.Contains(result.Message, "the boot endpoint serves another installer than this site's build expects") {
			t.Fatalf("%+v", result)
		}
		if _, resets := r.bootRequests(); len(resets) != 0 {
			t.Fatalf("the server was powered for a window no process would open: %v", resets)
		}
		if records, _ := r.runner.Store.Records(installWindowRecord); len(records) != 0 {
			t.Fatal("the report token outlived an open that was refused")
		}
	})
	// A try that got no answer may still open the window on a process with
	// the image. A later answer that the image differs then proves nothing:
	// the open's outcome is unknown, and the undo closes what may be open.
	t.Run("an open that was not answered before the refusal is unknown", func(t *testing.T) {
		r := newInstallRun(t)
		r.worker.EndpointWait, r.worker.EndpointRetry = 30*time.Millisecond, time.Millisecond
		r.endpoint.unavailableOpens, r.endpoint.otherImageOpens = 1, 1<<30
		result, _ := r.run(t)
		if result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, "the install window was requested and its outcome is unknown") || strings.Contains(result.Message, "another installer") {
			t.Fatalf("%+v", result)
		}
		if _, closes := r.endpoint.counts(); closes == 0 {
			t.Fatal("the undo did not close the window that may be open")
		}
	})
}

// The close is answered by one endpoint process and the read that checks it
// may reach another, whose copy of the window does not show the close yet.
// The read is made again; a window that stays open fails the install.
func TestHTTPSInstallReadsACloseAnotherProcessHasNotSeenAgain(t *testing.T) {
	t.Run("the close is seen on a later read", func(t *testing.T) {
		r := newInstallRun(t)
		r.customer(t)
		r.endpoint.behindCloses = closeAttempts - 1
		if result, _ := r.run(t); result.Phase != ops.PhaseSucceeded {
			t.Fatalf("%+v", result)
		}
	})
	t.Run("a window that stays open fails the install", func(t *testing.T) {
		r := newInstallRun(t)
		r.customer(t)
		r.endpoint.behindCloses = 1 << 30
		result, _ := r.run(t)
		if result.Phase != ops.PhaseFailed || !strings.Contains(result.Message, "the customer install window is not confirmed closed") {
			t.Fatalf("%+v", result)
		}
	})
}
