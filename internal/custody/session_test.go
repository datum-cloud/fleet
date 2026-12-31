package custody

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const sessionKind = "DeviceManagementSession"

var sessionKey = "ed25519:" + base64.StdEncoding.EncodeToString([]byte(strings.Repeat("k", 32)))

func (e *env) session(device *inventory.Device, allocation string, sequence int64, profile ops.ManagementProfile, ttl time.Duration) *ops.DeviceManagementSession {
	e.t.Helper()
	operation := &ops.DeviceManagementSession{ObjectMeta: metav1.ObjectMeta{Name: SessionName(allocation, sequence), Namespace: "default"}, Spec: ops.DeviceManagementSessionSpec{
		OperationEnvelope: envelope(device, providerUser, allocated(allocation)), Sequence: sequence, Profile: profile, ClientPublicKey: sessionKey, TTL: metav1.Duration{Duration: ttl},
	}}
	e.create(operation)
	return operation
}

// claimed creates a Verified Device held by the allocation.
func (e *env) claimed(n int, allocation string) *inventory.Device {
	e.t.Helper()
	device := e.verified(fmt.Sprintf("server-session-%03d", n), uid(n), fmt.Sprintf("%064x", n))
	if err := e.coord.Claim(e.ctx, device.Name, device.UID, allocation); err != nil {
		e.t.Fatal(err)
	}
	return device
}

// requestStop sets the session's stop request, as the Metal provider does.
func (e *env) requestStop(session *ops.DeviceManagementSession) {
	e.t.Helper()
	if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(session), session); err != nil {
		e.t.Fatal(err)
	}
	session.Spec.StopRequested = true
	if err := e.admin.Update(e.ctx, session); err != nil {
		e.t.Fatal(err)
	}
}

// siteResult reports a session result at a given fence.
func (e *env) siteResult(device string, session *ops.DeviceManagementSession, fence int64, phase ops.Phase, evidence string) error {
	e.t.Helper()
	var raw []byte
	if evidence != "" {
		raw = []byte(evidence)
	}
	return e.coord.AcceptResult(e.ctx, SiteResult{Site: testSite, Device: device, Operation: reference(sessionKind, session), Fence: fence, Phase: phase, Evidence: raw})
}

func sessionEvidence(at time.Time, proven bool) string {
	return fmt.Sprintf(`{"commands":[{"command":"PowerCycle","sentAt":%q,"proven":%t}]}`, at.Format(time.RFC3339), proven)
}

func TestManagementSessions(t *testing.T) {
	e := startEnv(t)
	n := 1500
	next := func() int { n++; return n }

	t.Run("a session is admitted for its allocation with its lifetime as the deadline and the stop request outside its inputs", func(t *testing.T) {
		e := e.sub(t)
		allocation := "alloc-session-admit"
		device := e.claimed(next(), allocation)
		session := e.session(device, allocation, 1, ops.ProfileBoot, 15*time.Minute)
		e.settle(device.Name)
		active := e.custody(device.Name).Spec.ActiveOperation
		if active == nil || active.Kind != sessionKind || active.Stop != nil || !active.Deadline.Time.Equal(e.clock.Now().Add(15*time.Minute)) {
			t.Fatalf("active = %+v", active)
		}
		stripped := session.Spec
		stripped.StopRequested = false
		withStop := stripped
		withStop.StopRequested = true
		digest, _ := SpecDigest(stripped)
		other, _ := DeviceManagementSessionKind().Digest(&ops.DeviceManagementSession{Spec: withStop})
		if active.InputDigest != digest || other != digest {
			t.Fatalf("digest %s, stripped %s, with a stop request %s", active.InputDigest, digest, other)
		}
		e.requirePhase(session, ops.PhaseAdmitted, "")
	})

	t.Run("a session waits for discovery to read the system with the recorded UUID, then is admitted", func(t *testing.T) {
		e := e.sub(t)
		allocation := "alloc-session-discovery"
		device := e.claimed(next(), allocation)
		if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(device), device); err != nil {
			t.Fatal(err)
		}
		key := device.Status.Discovery.TLS.PublicKeySHA256
		device.Status.Discovery.Inventory.Systems[0].UUID = uid(next())
		if err := e.admin.Status().Update(e.ctx, device); err != nil {
			t.Fatal(err)
		}
		session := e.session(device, allocation, 1, ops.ProfileBoot, 15*time.Minute)
		e.settle(device.Name)
		e.requirePhase(session, ops.PhasePending, ReasonDiscoveryNotCurrent)
		e.discover(device, key, e.clock.Now())
		e.settle(device.Name)
		e.requirePhase(session, ops.PhaseAdmitted, "")
		if snapshot := e.status(session).Snapshot; snapshot == nil || snapshot.Extra[SnapshotSystemID] != "System-1" {
			t.Fatalf("snapshot = %+v", snapshot)
		}
	})

	t.Run("the site's progress publishes the session's connection in its status until the final result", func(t *testing.T) {
		e := e.sub(t)
		allocation := "alloc-session-progress"
		device := e.claimed(next(), allocation)
		session := e.session(device, allocation, 1, ops.ProfileBoot, 10*time.Minute)
		e.settle(device.Name)
		fence := e.custody(device.Name).Spec.ActiveOperation.Fence
		pin := strings.Repeat("ab", 32)
		if err := e.siteResult(device.Name, session, fence, ops.PhaseDispatched, `{"connection":{"route":"route-0123456789abcdef","gatewayPin":"`+pin+`"}}`); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		status := e.requirePhase(session, ops.PhaseDispatched, "")
		var progress ops.SessionEvidence
		if status.Evidence == nil || json.Unmarshal(status.Evidence.Raw, &progress) != nil || progress.Connection == nil ||
			progress.Connection.Route != "route-0123456789abcdef" || progress.Connection.GatewayPin != pin {
			t.Fatalf("status evidence = %v", status.Evidence)
		}
		// The same progress again changes nothing.
		if err := e.siteResult(device.Name, session, fence, ops.PhaseDispatched, `{"connection":{"route":"route-other-0123456789","gatewayPin":"`+pin+`"}}`); err != nil {
			t.Fatal(err)
		}
		if got := e.custody(device.Name).Spec.ActiveOperation.Progress; got == nil || !strings.Contains(string(got.Raw), "route-0123456789abcdef") {
			t.Fatalf("progress = %v", got)
		}
		if err := e.siteResult(device.Name, session, fence, ops.PhaseSucceeded, sessionEvidence(e.clock.Now(), true)); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		status = e.requirePhase(session, ops.PhaseSucceeded, "")
		if status.Evidence == nil || strings.Contains(string(status.Evidence.Raw), "connection") {
			t.Fatalf("final evidence = %v", status.Evidence)
		}
	})

	t.Run("progress evidence the kind refuses ends the session", func(t *testing.T) {
		e := e.sub(t)
		allocation := "alloc-session-bad-progress"
		device := e.claimed(next(), allocation)
		session := e.session(device, allocation, 1, ops.ProfilePower, 10*time.Minute)
		e.settle(device.Name)
		fence := e.custody(device.Name).Spec.ActiveOperation.Fence
		if err := e.siteResult(device.Name, session, fence, ops.PhaseDispatched, `{"connection":{"route":"short","gatewayPin":"x"}}`); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		e.requirePhase(session, ops.PhaseFailed, ReasonInvalidEvidence)
	})

	t.Run("a final result that carries the connection is not a success", func(t *testing.T) {
		e := e.sub(t)
		allocation := "alloc-session-final-connection"
		device := e.claimed(next(), allocation)
		session := e.session(device, allocation, 1, ops.ProfilePower, 10*time.Minute)
		e.settle(device.Name)
		fence := e.custody(device.Name).Spec.ActiveOperation.Fence
		if err := e.siteResult(device.Name, session, fence, ops.PhaseSucceeded, `{"connection":{"route":"route-0123456789abcdef","gatewayPin":"`+strings.Repeat("ab", 32)+`"}}`); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		e.requirePhase(session, ops.PhaseFailed, ReasonInvalidEvidence)
	})

	t.Run("a session that is not its allocation's name is refused", func(t *testing.T) {
		e := e.sub(t)
		allocation := "alloc-session-name"
		device := e.claimed(next(), allocation)
		operation := &ops.DeviceManagementSession{ObjectMeta: metav1.ObjectMeta{Name: allocation + "-custom", Namespace: "default"}, Spec: ops.DeviceManagementSessionSpec{
			OperationEnvelope: envelope(device, providerUser, allocated(allocation)), Sequence: 1, Profile: ops.ProfileObserve, ClientPublicKey: sessionKey, TTL: metav1.Duration{Duration: time.Minute},
		}}
		e.create(operation)
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseFailed, ReasonNameMismatch)
	})

	t.Run("a session waits behind a running power operation", func(t *testing.T) {
		e := e.sub(t)
		allocation := "alloc-session-queue"
		device := e.claimed(next(), allocation)
		e.discoverPower(device, fmt.Sprintf("%064x", n), e.clock.Now(), "On", allActions, nil)
		power := e.providerPower(device, allocation, 1, ops.PowerOn, "")
		e.settle(device.Name)
		e.requirePhase(power, ops.PhaseAdmitted, "")
		session := e.session(device, allocation, 1, ops.ProfilePower, 10*time.Minute)
		e.settle(device.Name)
		e.requirePhase(session, ops.PhasePending, ReasonOperationInProgress)
		if err := e.result(device.Name, ops.PhaseSucceeded, powerEvidence(e.clock.Now(), "On", "On", "")); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		e.requirePhase(session, ops.PhaseAdmitted, "")
	})

	t.Run("a pending session is cancelled when its requester asks to stop, and expires after five minutes", func(t *testing.T) {
		e := e.sub(t)
		allocation := "alloc-session-pending"
		device := e.claimed(next(), allocation)
		e.discoverPower(device, fmt.Sprintf("%064x", n), e.clock.Now(), "On", allActions, nil)
		e.providerPower(device, allocation, 1, ops.PowerOn, "")
		e.settle(device.Name)
		stopped := e.session(device, allocation, 1, ops.ProfileObserve, time.Minute)
		expired := e.session(device, allocation, 2, ops.ProfileObserve, time.Minute)
		e.settle(device.Name)
		e.requirePhase(stopped, ops.PhasePending, ReasonOperationInProgress)
		e.requestStop(stopped)
		e.settle(device.Name)
		e.requirePhase(stopped, ops.PhaseCancelled, ReasonStopped)
		e.requirePhase(expired, ops.PhasePending, ReasonOperationInProgress)
		e.clock.Advance(SessionAdmitWithin + time.Second)
		e.settle(device.Name)
		e.requirePhase(expired, ops.PhaseCancelled, ReasonExpired)
	})

	t.Run("a running session is stopped when its requester asks, a result at the old fence is refused, and the stop's result frees custody", func(t *testing.T) {
		e := e.sub(t)
		allocation := "alloc-session-ask"
		device := e.claimed(next(), allocation)
		session := e.session(device, allocation, 1, ops.ProfilePower, 30*time.Minute)
		e.settle(device.Name)
		admitted := *e.custody(device.Name).Spec.ActiveOperation
		e.clock.Advance(time.Minute)
		e.requestStop(session)
		e.settle(device.Name)
		custody := e.custody(device.Name)
		active := custody.Spec.ActiveOperation
		if active == nil || active.Stop == nil || active.Stop.Reason != ops.StopRequested || active.Stop.Fence != admitted.Fence+1 || custody.Spec.Fence != admitted.Fence+1 {
			t.Fatalf("custody after the stop request = %+v", custody.Spec)
		}
		if active.Fence != admitted.Fence || !active.Deadline.Equal(&admitted.Deadline) || active.InputDigest != admitted.InputDigest || active.CurrentFence() != active.Stop.Fence {
			t.Fatalf("the stop changed the admission: %+v, was %+v", active, admitted)
		}
		status := e.requirePhase(session, ops.PhaseAdmitted, ReasonStopping)
		if status.Fence != admitted.Fence || !strings.Contains(status.Message, "requester asked") {
			t.Fatalf("status = %+v", status)
		}
		// A second reconcile changes nothing: the stop is made once.
		before := custody.Spec
		e.settle(device.Name)
		e.requireCustodyUnchanged(device.Name, before)
		// The stopped worker's result, at the admission fence, is refused.
		if err := e.siteResult(device.Name, session, admitted.Fence, ops.PhaseSucceeded, sessionEvidence(e.clock.Now(), true)); !errors.Is(err, ErrStaleFence) {
			t.Fatalf("a result at the old fence: %v", err)
		}
		e.requireCustodyUnchanged(device.Name, before)
		// The stop's result is accepted.
		if err := e.siteResult(device.Name, session, active.Stop.Fence, ops.PhaseSucceeded, sessionEvidence(e.clock.Now(), true)); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		custody = e.custody(device.Name)
		if custody.Spec.ActiveOperation != nil || custody.Spec.Holder.Type != ops.HolderAllocation || custody.Spec.Fence != active.Stop.Fence {
			t.Fatalf("custody after the stop's result = %+v", custody.Spec)
		}
		status = e.requirePhase(session, ops.PhaseSucceeded, ReasonStopped)
		if status.Evidence == nil || !strings.Contains(string(status.Evidence.Raw), "PowerCycle") {
			t.Fatalf("status = %+v", status)
		}
	})

	t.Run("a stopped session whose command was not proven ends Failed", func(t *testing.T) {
		e := e.sub(t)
		allocation := "alloc-session-unproven"
		device := e.claimed(next(), allocation)
		session := e.session(device, allocation, 1, ops.ProfilePower, 30*time.Minute)
		e.settle(device.Name)
		e.requestStop(session)
		e.settle(device.Name)
		stop := e.custody(device.Name).Spec.ActiveOperation.Stop
		if err := e.siteResult(device.Name, session, stop.Fence, ops.PhaseSucceeded, sessionEvidence(e.clock.Now(), false)); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		e.requirePhase(session, ops.PhaseFailed, ReasonInvalidEvidence)
	})

	t.Run("a session's evidence lists only commands its profile allows", func(t *testing.T) {
		e := e.sub(t)
		allocation := "alloc-session-profile"
		device := e.claimed(next(), allocation)
		session := e.session(device, allocation, 1, ops.ProfileObserve, 30*time.Minute)
		e.settle(device.Name)
		if err := e.siteResult(device.Name, session, e.custody(device.Name).Spec.Fence, ops.PhaseSucceeded, sessionEvidence(e.clock.Now(), true)); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		status := e.requirePhase(session, ops.PhaseFailed, ReasonInvalidEvidence)
		if !strings.Contains(status.Message, "Observe profile does not allow") {
			t.Fatalf("status = %+v", status)
		}
	})

	t.Run("a release stops a running session, and the release wipe waits behind it", func(t *testing.T) {
		e := e.sub(t)
		allocation := "alloc-session-release"
		device := e.claimed(next(), allocation)
		session := e.session(device, allocation, 1, ops.ProfileBoot, 30*time.Minute)
		e.settle(device.Name)
		admitted := *e.custody(device.Name).Spec.ActiveOperation
		if err := e.coord.BeginRelease(e.ctx, device.Name, allocation); err != nil {
			t.Fatal(err)
		}
		wipe := e.wipe(device, allocation, 1)
		e.settle(device.Name)
		custody := e.custody(device.Name)
		active := custody.Spec.ActiveOperation
		if active == nil || active.Name != session.Name || active.Stop == nil || active.Stop.Reason != ops.StopHolderChanged || custody.Spec.Fence != admitted.Fence+1 {
			t.Fatalf("custody after the release began = %+v", custody.Spec)
		}
		status := e.requirePhase(session, ops.PhaseAdmitted, ReasonStopping)
		if !strings.Contains(status.Message, "holder") {
			t.Fatalf("status = %+v", status)
		}
		// The wipe waits while the stopping session holds custody.
		e.requirePhase(wipe, ops.PhasePending, ReasonOperationInProgress)
		if err := e.siteResult(device.Name, session, admitted.Fence, ops.PhaseSucceeded, `{}`); !errors.Is(err, ErrStaleFence) {
			t.Fatalf("a result at the old fence: %v", err)
		}
		e.settle(device.Name)
		e.requirePhase(wipe, ops.PhasePending, ReasonOperationInProgress)
		if err := e.siteResult(device.Name, session, active.Stop.Fence, ops.PhaseSucceeded, `{}`); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		e.requirePhase(session, ops.PhaseSucceeded, ReasonStopped)
		e.requirePhase(wipe, ops.PhaseAdmitted, "")
		if wiping := e.custody(device.Name).Spec; wiping.ActiveOperation == nil || wiping.ActiveOperation.Fence != active.Stop.Fence+1 {
			t.Fatalf("custody after the wipe was admitted = %+v", wiping)
		}
	})

	t.Run("a stopping session whose site never answers ends Failed at its deadline plus the skew margin", func(t *testing.T) {
		e := e.sub(t)
		allocation := "alloc-session-silent"
		device := e.claimed(next(), allocation)
		session := e.session(device, allocation, 1, ops.ProfilePower, 10*time.Minute)
		e.settle(device.Name)
		e.requestStop(session)
		e.settle(device.Name)
		stop := *e.custody(device.Name).Spec.ActiveOperation.Stop
		e.clock.Advance(10*time.Minute + DefaultSkewMargin - time.Second)
		e.settle(device.Name)
		e.requirePhase(session, ops.PhaseAdmitted, ReasonStopping)
		e.clock.Advance(time.Second)
		e.settle(device.Name)
		e.requirePhase(session, ops.PhaseFailed, ReasonDeadlineExceeded)
		custody := e.custody(device.Name)
		if custody.Spec.ActiveOperation != nil || custody.Spec.Fence != stop.Fence+1 || custody.Spec.Holder.Type != ops.HolderAllocation {
			t.Fatalf("custody after the deadline = %+v", custody.Spec)
		}
		// A late result at the stop's fence changes nothing.
		before := custody.Spec
		if err := e.siteResult(device.Name, session, stop.Fence, ops.PhaseSucceeded, `{}`); !errors.Is(err, ErrStaleFence) {
			t.Fatalf("a late result: %v", err)
		}
		e.requireCustodyUnchanged(device.Name, before)
	})

	t.Run("a session deleted while it runs is stopped", func(t *testing.T) {
		e := e.sub(t)
		allocation := "alloc-session-deleted"
		device := e.claimed(next(), allocation)
		session := e.session(device, allocation, 1, ops.ProfilePower, 10*time.Minute)
		e.settle(device.Name)
		e.settle(device.Name)
		if err := e.admin.Delete(e.ctx, session); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		if active := e.custody(device.Name).Spec.ActiveOperation; active == nil || active.Stop == nil || active.Stop.Reason != ops.StopRequested {
			t.Fatalf("active = %+v, want it stopping", active)
		}
	})

	t.Run("the API server keeps a session's spec but for a stop request, and keeps the stop request once set", func(t *testing.T) {
		e := e.sub(t)
		allocation := "alloc-session-cel"
		device := e.claimed(next(), allocation)
		session := e.session(device, allocation, 1, ops.ProfileObserve, time.Minute)
		changed := session.DeepCopyObject().(*ops.DeviceManagementSession)
		changed.Spec.Profile = ops.ProfileBoot
		if err := e.admin.Update(e.ctx, changed); err == nil || !strings.Contains(err.Error(), "immutable") {
			t.Fatalf("a profile change: %v", err)
		}
		e.requestStop(session)
		session.Spec.StopRequested = false
		if err := e.admin.Update(e.ctx, session); err == nil || !strings.Contains(err.Error(), "only from false to true") {
			t.Fatalf("withdrawing a stop request: %v", err)
		}
		long := &ops.DeviceManagementSession{ObjectMeta: metav1.ObjectMeta{Name: SessionName(allocation, 2), Namespace: "default"}, Spec: ops.DeviceManagementSessionSpec{
			OperationEnvelope: envelope(device, providerUser, allocated(allocation)), Sequence: 2, Profile: ops.ProfileObserve, ClientPublicKey: sessionKey, TTL: metav1.Duration{Duration: 2 * time.Hour},
		}}
		if err := e.admin.Create(e.ctx, long); err == nil || !strings.Contains(err.Error(), "at most one hour") {
			t.Fatalf("a two-hour session: %v", err)
		}
		staff := &ops.DeviceManagementSession{ObjectMeta: metav1.ObjectMeta{Name: SessionName(allocation, 3), Namespace: "default"}, Spec: ops.DeviceManagementSessionSpec{
			OperationEnvelope: envelope(device, staffUser, service("look at the BMC")), Sequence: 3, Profile: ops.ProfileObserve, ClientPublicKey: sessionKey, TTL: metav1.Duration{Duration: time.Minute},
		}}
		if err := e.admin.Create(e.ctx, staff); err == nil || !strings.Contains(err.Error(), "authority is its allocation") {
			t.Fatalf("a staff session: %v", err)
		}
	})
}

// TestASessionWhoseCustodyWasLostHoldsItsServer loses custody of a session its
// site serves, later than a session may wait to be admitted. Custody holds the
// server until the session's own deadline, also when a stop was requested or
// the allocation is being released.
func TestASessionWhoseCustodyWasLostHoldsItsServer(t *testing.T) {
	e := startEnv(t)
	n := 1600
	for name, test := range map[string]struct {
		before, after func(*env, *ops.DeviceManagementSession)
		phase         string
		holder        ops.HolderType
	}{
		"lost late":                            {phase: metal.AllocationActive, holder: ops.HolderAllocation},
		"a stop was requested":                 {before: (*env).requestStop, phase: metal.AllocationActive, holder: ops.HolderAllocation},
		"a stop is requested while it is held": {after: (*env).requestStop, phase: metal.AllocationActive, holder: ops.HolderAllocation},
		"its allocation is being released":     {phase: metal.AllocationReleasing, holder: ops.HolderRelease},
		"released, and a stop was requested":   {before: (*env).requestStop, phase: metal.AllocationReleasing, holder: ops.HolderRelease},
	} {
		t.Run(name, func(t *testing.T) {
			e := e.sub(t)
			n++
			name := fmt.Sprintf("alloc-session-lost-%d", n)
			device := e.claimed(n, name)
			allocation := e.allocation(device, name, metal.AllocationActive)
			session := e.session(device, name, 1, ops.ProfileBoot, 45*time.Minute)
			e.settle(device.Name)
			connection := `{"connection":{"route":"route-0123456789abcdef","gatewayPin":"` + strings.Repeat("ab", 32) + `"}}`
			if err := e.siteResult(device.Name, session, e.custody(device.Name).Spec.ActiveOperation.Fence, ops.PhaseDispatched, connection); err != nil {
				t.Fatal(err)
			}
			e.settle(device.Name)
			before := e.requirePhase(session, ops.PhaseDispatched, "")
			e.clock.Advance(SessionAdmitWithin + time.Minute)
			allocation.Status.Phase = test.phase
			if err := e.admin.Status().Update(e.ctx, allocation); err != nil {
				t.Fatal(err)
			}
			if test.before != nil {
				test.before(e, session)
			}
			e.lose(device.Name)
			e.settle(device.Name)
			if test.after != nil {
				test.after(e, session)
				e.settle(device.Name)
			}
			held := func() {
				t.Helper()
				status := e.requirePhase(session, ops.PhaseDispatched, ReasonCustodyLost)
				if status.Evidence != nil || status.Fence != before.Fence {
					t.Fatalf("status = %+v, want the run at fence %d and no connection", status, before.Fence)
				}
				spec := e.custody(device.Name).Spec
				if active := spec.ActiveOperation; spec.Holder.Type != test.holder || active == nil || active.Name != session.Name || active.Stop != nil || active.Fence <= before.Fence || !active.Deadline.Equal(before.Deadline) {
					t.Fatalf("custody = %+v, want holder %s and the session until %v with no stop", spec, test.holder, before.Deadline)
				}
			}
			held()
			e.clock.Advance(before.Deadline.Add(DefaultSkewMargin).Sub(e.clock.Now()) - time.Second)
			e.settle(device.Name)
			held()
			e.clock.Advance(2 * time.Second)
			e.settle(device.Name)
			if after := e.requirePhase(session, ops.PhaseFailed, ReasonDeadlineExceeded); !MayHaveRun(after) {
				t.Fatalf("the end does not show that it may have run: %+v", after)
			}
			if spec := e.custody(device.Name).Spec; spec.ActiveOperation != nil || spec.Holder.Type != test.holder {
				t.Fatalf("custody = %+v, want holder %s and no operation", spec, test.holder)
			}
		})
	}
}

func TestSessionInputs(t *testing.T) {
	for _, key := range []string{"", "ed25519:", "ssh-ed25519 " + strings.Repeat("A", 43) + "=", "ed25519:" + base64.StdEncoding.EncodeToString(make([]byte, 31))} {
		if ValidSessionKey(key) == nil {
			t.Fatalf("key %q was accepted", key)
		}
	}
	if err := ValidSessionKey(sessionKey); err != nil {
		t.Fatal(err)
	}
	if SessionName("alloc-a", 3) != "alloc-a-session-3" {
		t.Fatal(SessionName("alloc-a", 3))
	}
	for profile, allowed := range map[ops.ManagementProfile][]ops.SessionCommand{
		ops.ProfileObserve: nil,
		ops.ProfilePower:   {ops.SessionPowerOn, ops.SessionPowerForceOff, ops.SessionPowerRestart, ops.SessionPowerCycle},
		ops.ProfileBoot:    {ops.SessionPowerOn, ops.SessionPowerForceOff, ops.SessionPowerRestart, ops.SessionPowerCycle, ops.SessionBootOnceNetwork, ops.SessionBootOnceHardDisk},
	} {
		for _, command := range []ops.SessionCommand{ops.SessionPowerOn, ops.SessionPowerForceOff, ops.SessionPowerRestart, ops.SessionPowerCycle, ops.SessionBootOnceNetwork, ops.SessionBootOnceHardDisk, "GracefulShutdown"} {
			want := false
			for _, a := range allowed {
				want = want || a == command
			}
			if profile.Allows(command) != want {
				t.Fatalf("%s allows %s = %t", profile, command, !want)
			}
		}
	}
}
