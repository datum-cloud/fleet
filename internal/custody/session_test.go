package custody

import (
	"encoding/base64"
	"fmt"
	"strings"
	"testing"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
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
		if active == nil || active.Kind != sessionKind || !active.Deadline.Time.Equal(e.clock.Now().Add(15*time.Minute)) {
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

	t.Run("a pending session expires after five minutes", func(t *testing.T) {
		e := e.sub(t)
		allocation := "alloc-session-pending"
		device := e.claimed(next(), allocation)
		e.discoverPower(device, fmt.Sprintf("%064x", n), e.clock.Now(), "On", allActions, nil)
		e.providerPower(device, allocation, 1, ops.PowerOn, "")
		e.settle(device.Name)
		expired := e.session(device, allocation, 1, ops.ProfileObserve, time.Minute)
		e.settle(device.Name)
		e.requirePhase(expired, ops.PhasePending, ReasonOperationInProgress)
		e.clock.Advance(SessionAdmitWithin + time.Second)
		e.settle(device.Name)
		e.requirePhase(expired, ops.PhaseCancelled, ReasonExpired)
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
