package bmcdiscovery

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	"go.datum.net/fleet/internal/redfish"
)

const resendDevice = "example-device-01"

func (h *harness) restart() {
	h.r = &Reconciler{Devices: h.r.Devices, Secrets: h.r.Secrets, Namespace: h.r.Namespace, Project: h.r.Project, BMC: h.r.BMC, Requests: h.r.Requests,
		Interval: h.r.Interval, RetryBase: h.r.RetryBase, MinContact: h.r.MinContact, Now: h.r.Now}
}

func (h *harness) logins() int {
	_, n := h.bmc.calls()
	return n
}

func (h *harness) changeSecret(t *testing.T) {
	t.Helper()
	secrets := h.r.Secrets.(client.Client)
	var s corev1.Secret
	if err := secrets.Get(context.Background(), types.NamespacedName{Namespace: credNS, Name: "bmc-" + resendDevice}, &s); err != nil {
		t.Fatal(err)
	}
	s.Data[PasswordKey] = []byte("synthetic-secret-2")
	if err := secrets.Update(context.Background(), &s); err != nil {
		t.Fatal(err)
	}
}

func rejectingHarness(t *testing.T) *harness {
	t.Helper()
	h := newHarness(t, device(resendDevice, "https://192.0.2.10:443"), secret(resendDevice, pinA))
	h.bmc.invErr = redfish.Status{Code: http.StatusUnauthorized}
	return h
}

func TestARestartDoesNotResendARejectedCredential(t *testing.T) {
	h := rejectingHarness(t)
	h.reconcile(t, resendDevice)
	if got := condition(t, h.get(t, resendDevice).Status, inventory.ConditionAuthenticated); got.Reason != ReasonInventoryAccessDenied && got.Reason != ReasonCredentialRejected {
		t.Fatalf("Authenticated = %+v", got)
	}
	h.restart()
	h.now = t0.Add(10 * time.Minute)
	if res := h.reconcile(t, resendDevice); res.RequeueAfter != 50*time.Minute {
		t.Fatalf("requeue after a restart = %v, want the rest of the interval", res.RequeueAfter)
	}
	if n := h.logins(); n != 1 {
		t.Fatalf("logins = %d after a restart, want the rejected credential held for the interval", n)
	}
	h.now = t0.Add(time.Hour)
	h.reconcile(t, resendDevice)
	if n := h.logins(); n != 2 {
		t.Fatalf("logins = %d once the interval passed, want one more", n)
	}
}

func TestARestartStillSendsAChangedCredential(t *testing.T) {
	h := rejectingHarness(t)
	h.reconcile(t, resendDevice)
	h.changeSecret(t)
	h.restart()
	h.now = t0.Add(10 * time.Minute)
	h.reconcile(t, resendDevice)
	if n := h.logins(); n != 2 {
		t.Fatalf("logins = %d, want a changed Secret sent at once after a restart", n)
	}
}

func TestAFailedStatusWriteKeepsTheRejection(t *testing.T) {
	h := rejectingHarness(t)
	h.statusErr = apierrors.NewConflict(schema.GroupResource{Group: inventory.GroupVersion.Group, Resource: "devices"}, resendDevice, nil)
	request := reconcile.Request{NamespacedName: types.NamespacedName{Namespace: deviceNS, Name: resendDevice}}
	for i := range 10 {
		h.now = t0.Add(time.Duration(i) * 2 * time.Minute)
		if _, err := h.r.Reconcile(context.Background(), request); err == nil {
			t.Fatal("a failed status write must return its error")
		}
	}
	if n := h.logins(); n != 1 {
		t.Fatalf("logins = %d while the status write fails, want the rejection kept", n)
	}
	h.statusErr = nil
	h.now = t0.Add(30 * time.Minute)
	h.reconcile(t, resendDevice)
	got := h.get(t, resendDevice).Status
	if c := condition(t, got, inventory.ConditionAuthenticated); c.Status == "True" {
		t.Fatalf("Authenticated = %+v, want the retained rejection written", c)
	}
	if got.Discovery == nil || got.Discovery.LastAttemptAt == nil || !got.Discovery.LastAttemptAt.Time.Equal(t0) {
		t.Fatalf("discovery = %+v, want the attempt made at %v", got.Discovery, t0)
	}
	h.restart()
	h.now = t0.Add(40 * time.Minute)
	h.reconcile(t, resendDevice)
	if n := h.logins(); n != 1 {
		t.Fatalf("logins = %d after a restart, want the written rejection honored", n)
	}
}

func TestAnInstallationRequestDoesNotResendARejectedCredential(t *testing.T) {
	h, uid := requestedHarness(t)
	h.bmc.invErr = redfish.Status{Code: http.StatusForbidden}
	h.reconcile(t, requestedDevice)
	h.request(t, waitingInstallation("install-a", uid, t0.Add(5*time.Minute), waitingForDiscovery))
	h.now = t0.Add(10 * time.Minute)
	if res := h.reconcile(t, requestedDevice); res.RequeueAfter != 50*time.Minute {
		t.Fatalf("requeue = %v, want the rest of the interval", res.RequeueAfter)
	}
	if n := h.logins(); n != 1 {
		t.Fatalf("logins = %d, want a waiting installation not to resend a rejected credential", n)
	}
}

type loginBMC struct {
	mu     sync.Mutex
	fail   func(http.ResponseWriter)
	stuck  bool
	logins int
	server *httptest.Server
}

func newLoginBMC(t *testing.T) *loginBMC {
	t.Helper()
	b := &loginBMC{}
	docs := map[string]string{
		"/redfish/v1/":             `{"RedfishVersion":"1.15.0","Managers":{"@odata.id":"/redfish/v1/Managers"}}`,
		"/redfish/v1/Managers":     `{"Members":[{"@odata.id":"/redfish/v1/Managers/BMC"}]}`,
		"/redfish/v1/Managers/BMC": `{"Id":"BMC","Model":"Example BMC","FirmwareVersion":"1.2.3"}`,
	}
	b.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _, authed := r.BasicAuth()
		b.mu.Lock()
		fail, stuck := b.fail, b.stuck
		if authed && r.URL.Path == "/redfish/v1/" {
			b.logins++
		}
		b.mu.Unlock()
		if (authed || stuck) && fail != nil {
			fail(w)
			return
		}
		doc, ok := docs[r.URL.Path]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.Write([]byte(doc))
	}))
	t.Cleanup(b.server.Close)
	return b
}

func (b *loginBMC) set(fail func(http.ResponseWriter)) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.fail = fail
}

func (b *loginBMC) count() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.logins
}

func status(code int) func(http.ResponseWriter) {
	return func(w http.ResponseWriter) { w.WriteHeader(code) }
}

func dropConnection(w http.ResponseWriter) {
	conn, _, err := w.(http.Hijacker).Hijack()
	if err == nil {
		conn.Close()
	}
}

func loginHarness(t *testing.T, b *loginBMC) *harness {
	t.Helper()
	d := device(resendDevice, b.server.URL)
	d.UID = "device-requested"
	h := newHarness(t, d, secret(resendDevice, redfish.PublicKeySHA256(b.server.Certificate())))
	h.r.BMC = RedfishBMC{Timeout: 5 * time.Second}
	return h
}

func (h *harness) runFor(t *testing.T, d time.Duration) {
	t.Helper()
	until := h.now.Add(d)
	for h.now.Before(until) {
		res := h.reconcile(t, resendDevice)
		h.now = h.now.Add(min(max(res.RequeueAfter, time.Second), until.Sub(h.now)))
	}
}

var loginFailures = map[string]func(http.ResponseWriter){
	"401":                status(http.StatusUnauthorized),
	"403":                status(http.StatusForbidden),
	"423 locked":         status(http.StatusLocked),
	"429":                status(http.StatusTooManyRequests),
	"500":                status(http.StatusInternalServerError),
	"503":                status(http.StatusServiceUnavailable),
	"dropped connection": dropConnection,
}

func TestALoginTheBMCDidNotAcceptIsNotRetriedBeforeTheInterval(t *testing.T) {
	for name, fail := range loginFailures {
		t.Run(name, func(t *testing.T) {
			b := newLoginBMC(t)
			b.set(fail)
			h := loginHarness(t, b)
			h.runFor(t, 10*time.Minute)
			h.restart()
			h.runFor(t, 49*time.Minute)
			if n := b.count(); n != 1 {
				t.Fatalf("logins within the interval, across a restart = %d, want 1", n)
			}
			h.now = t0.Add(time.Hour)
			h.reconcile(t, resendDevice)
			if n := b.count(); n != 2 {
				t.Fatalf("logins once the interval passed = %d, want 2", n)
			}
		})
	}
}

func TestATransientFailureAfterAnAcceptedLoginBacksOff(t *testing.T) {
	for _, restart := range []bool{false, true} {
		b := newLoginBMC(t)
		h := loginHarness(t, b)
		h.reconcile(t, resendDevice)
		if c := condition(t, h.get(t, resendDevice).Status, inventory.ConditionAuthenticated); c.Reason != ReasonCredentialAccepted {
			t.Fatalf("Authenticated = %+v", c)
		}
		if restart {
			h.restart()
		}
		b.set(status(http.StatusServiceUnavailable))
		h.now = t0.Add(time.Hour)
		if res := h.reconcile(t, resendDevice); res.RequeueAfter != 30*time.Second {
			t.Fatalf("restart %v: retry after %v, want the first backoff step for a credential the BMC accepted", restart, res.RequeueAfter)
		}
	}
}

func acceptedThenFailing(t *testing.T, fail func(http.ResponseWriter)) (*harness, *loginBMC, int) {
	t.Helper()
	b := newLoginBMC(t)
	h := loginHarness(t, b)
	h.reconcile(t, resendDevice)
	if c := condition(t, h.get(t, resendDevice).Status, inventory.ConditionAuthenticated); c.Reason != ReasonCredentialAccepted {
		t.Fatalf("Authenticated = %+v", c)
	}
	b.set(fail)
	h.now = t0.Add(time.Hour)
	return h, b, b.count()
}

func TestALockedAccountAfterAnAcceptedLoginIsHeld(t *testing.T) {
	h, b, before := acceptedThenFailing(t, status(http.StatusLocked))
	h.runFor(t, 59*time.Minute)
	if n := b.count() - before; n != 1 {
		t.Fatalf("logins in the hour after the first 423 = %d, want 1", n)
	}
	if last := h.get(t, resendDevice).Status.Discovery.LastCredential; last == nil || last.Accepted {
		t.Fatalf("lastCredential = %+v, want it no longer accepted", last)
	}
}

func TestRepeatedServerErrorsAfterAnAcceptedLoginAreHeld(t *testing.T) {
	for name, fail := range map[string]func(http.ResponseWriter){"503": status(http.StatusServiceUnavailable), "dropped connection": dropConnection} {
		t.Run(name, func(t *testing.T) {
			h, b, before := acceptedThenFailing(t, fail)
			h.runFor(t, 59*time.Minute)
			if n := b.count() - before; n != 1+acceptedRetries {
				t.Fatalf("logins in the hour after the first failure = %d, want %d", n, 1+acceptedRetries)
			}
			if last := h.get(t, resendDevice).Status.Discovery.LastCredential; last == nil || last.Accepted {
				t.Fatalf("lastCredential = %+v, want it no longer accepted", last)
			}
		})
	}
}

func TestAWaitingInstallationRespectsTheHoldAfterAnAcceptedLogin(t *testing.T) {
	for name, tc := range map[string]struct {
		fail     func(http.ResponseWriter)
		failures int
	}{
		"423":              {status(http.StatusLocked), 1},
		"503 past retries": {status(http.StatusServiceUnavailable), 1 + acceptedRetries},
	} {
		t.Run(name, func(t *testing.T) {
			h, b, before := acceptedThenFailing(t, tc.fail)
			var last time.Time
			for b.count() < before+tc.failures {
				last = h.now
				h.now = h.now.Add(h.reconcile(t, resendDevice).RequeueAfter)
			}
			logins := b.count()
			h.request(t, waitingInstallation("install-a", "device-requested", last.Add(time.Minute), waitingForDiscovery))
			h.now = last.Add(2 * time.Minute)
			h.reconcile(t, resendDevice)
			if n := b.count(); n != logins {
				t.Fatalf("logins = %d, want a waiting installation held like the schedule (%d)", n, logins)
			}
		})
	}
}

func TestAStuckRedfishServiceIsNotACredentialRefusal(t *testing.T) {
	h, b, _ := acceptedThenFailing(t, status(http.StatusUnauthorized))
	b.mu.Lock()
	b.stuck = true
	b.mu.Unlock()
	if res := h.reconcile(t, resendDevice); res.RequeueAfter != time.Hour {
		t.Fatalf("requeue = %v, want the interval", res.RequeueAfter)
	}
	got := h.get(t, resendDevice).Status
	if c := condition(t, got, inventory.ConditionAuthenticated); c.Reason != ReasonRedfishStuck {
		t.Fatalf("Authenticated = %+v", c)
	}
	if last := got.Discovery.LastCredential; last == nil || !last.Accepted || !last.SentAt.Time.Equal(h.now) {
		t.Fatalf("lastCredential = %+v, want the credential still accepted", last)
	}
}
