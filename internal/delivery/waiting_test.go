package delivery

import (
	"context"
	"errors"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
)

// failingSite refuses every delivery until it is told to take them.
type failingSite struct {
	idleSite
	fail bool
}

func (s *failingSite) Deliver(context.Context, site.Assignment, *site.Payload) error {
	if s.fail {
		return errors.New("the site could not be reached")
	}
	return nil
}

// TestADeliveryThatKeepsFailingReadsSiteUnavailable checks the waiting
// reason the courier records for an admitted run its site has not started:
// one failed pass changes nothing, a minute of failures reads
// SiteUnavailable from the first failure, and a delivery that succeeds again
// reads WaitingForSite.
func TestADeliveryThatKeepsFailingReadsSiteUnavailable(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{inventory.AddToScheme, ops.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	admitted := time.Date(2026, 12, 24, 14, 24, 12, 0, time.UTC)
	device := placedDevice("server-1", "slot-1")
	labels := map[string]string{ops.LabelDeviceUID: string(device.UID)}
	active := &ops.ActiveOperation{OperationReference: runningWipe, Fence: 3, Phase: ops.PhaseAdmitted, Site: "cell-a", AdmittedAt: metav1.NewTime(admitted), Deadline: metav1.NewTime(admitted.Add(time.Hour))}
	state := &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "server-1", Labels: labels}, Spec: ops.DeviceCustodySpec{Fence: 3, ActiveOperation: active}}
	wipe := &ops.DeviceWipe{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: runningWipe.Name, Labels: labels}, Status: ops.OperationStatus{Fence: 3, Phase: ops.PhaseAdmitted,
		Admission: &ops.OperationAdmission{Fence: 3}, Waiting: &ops.OperationWaiting{Reason: ops.WaitingForSite, Since: metav1.NewTime(admitted)}}}
	api := fake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(&ops.DeviceWipe{}).WithObjects(&device, state, wipe).Build()
	remote := &failingSite{fail: true}
	sites := NewSites()
	if err := sites.AttachDefault("cell-a", remote); err != nil {
		t.Fatal(err)
	}
	registry, err := custody.DefaultRegistry()
	if err != nil {
		t.Fatal(err)
	}
	now := admitted.Add(time.Minute)
	courier := &Courier{Client: api, Registry: registry, Sites: sites, Namespace: "default", Now: func() time.Time { return now },
		Coordinator: &custody.Coordinator{Client: api, Registry: registry, Sites: sites, Config: custody.Config{Namespace: "default"}}}
	waiting := func() *ops.OperationWaiting {
		t.Helper()
		read := &ops.DeviceWipe{}
		if err := api.Get(context.Background(), client.ObjectKeyFromObject(wipe), read); err != nil {
			t.Fatal(err)
		}
		return read.Status.Waiting
	}
	deliver := func() {
		t.Helper()
		_ = courier.Deliver(context.Background(), "server-1")
	}
	firstFailure := now
	deliver()
	if got := waiting(); got.Reason != ops.WaitingForSite {
		t.Fatalf("one failed pass reads %s", got.Reason)
	}
	now = now.Add(30 * time.Second)
	deliver()
	if got := waiting(); got.Reason != ops.WaitingForSite {
		t.Fatalf("30 seconds of failures read %s", got.Reason)
	}
	now = firstFailure.Add(time.Minute)
	deliver()
	if got := waiting(); got.Reason != ops.WaitingSiteUnavailable || !got.Since.Time.Equal(firstFailure) {
		t.Fatalf("a minute of failures reads %+v, want SiteUnavailable since the first", got)
	}
	remote.fail = false
	now = now.Add(time.Second)
	deliver()
	if got := waiting(); got.Reason != ops.WaitingForSite || !got.Since.Time.Equal(now) {
		t.Fatalf("a delivery that succeeds reads %+v, want WaitingForSite from now", got)
	}
	// A new courier, as after a restart, starts again: its first failure
	// changes nothing.
	remote.fail = true
	courier.failing = nil
	deliver()
	if got := waiting(); got.Reason != ops.WaitingForSite {
		t.Fatalf("a restarted courier's first failure reads %s", got.Reason)
	}
}
