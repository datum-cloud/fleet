package staging

import (
	"context"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrlcluster "sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

// TestADeletedDeviceWakesItsWipeRequest deletes the Device of a request whose
// wipe was not admitted. No coordinator pass runs, so custody does not change
// and only the Device's own event can end the request.
func TestADeletedDeviceWakesItsWipeRequest(t *testing.T) {
	s := startStack(t)
	device := s.server(1)
	mgr, err := ctrl.NewManager(s.config, ctrl.Options{Scheme: stackScheme(t), Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
		Controller: config.Controller{SkipNameValidation: ptr.To(true)}})
	if err != nil {
		t.Fatal(err)
	}
	release, err := ctrlcluster.New(s.config, func(options *ctrlcluster.Options) { options.Scheme = stackScheme(t) })
	if err != nil {
		t.Fatal(err)
	}
	if err := mgr.Add(release); err != nil {
		t.Fatal(err)
	}
	if err := SetupWipeRequests(s.ctx, mgr, mgr, release, s.allocator); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(s.ctx)
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			t.Errorf("wipe requester manager: %v", err)
		}
	})
	request := &ops.DeviceWipeRequest{
		ObjectMeta: metav1.ObjectMeta{Name: "wipe-deleted", Namespace: device.Namespace, Labels: map[string]string{ops.LabelDeviceUID: string(device.UID)}},
		Spec: ops.DeviceWipeRequestSpec{
			OperationEnvelope: ops.OperationEnvelope{Creator: ops.Creator{Username: "operator@example.com"}, DeviceRef: ops.DeviceReference{Name: device.Name},
				Authority: ops.Authority{ServiceRequest: &ops.ServiceRequest{Reason: "synthetic wipe of a free server"}}},
			ExpectedSystemUUID: device.Spec.Identity.SystemUUID,
		},
	}
	if err := s.admin.Create(s.ctx, request); err != nil {
		t.Fatal(err)
	}
	s.eventually("the request makes its wipe", func() bool {
		if err := s.admin.Get(s.ctx, client.ObjectKeyFromObject(request), request); err != nil {
			t.Fatal(err)
		}
		if request.Status.Phase.Ended() {
			t.Fatalf("request = %+v", request.Status)
		}
		return s.admin.Get(s.ctx, client.ObjectKey{Namespace: device.Namespace, Name: custody.WipeName(request.Name, 1)}, &ops.DeviceWipe{}) == nil
	})
	// The events of the wipe's own creation must pass first.
	time.Sleep(time.Second)
	if err := s.admin.Delete(s.ctx, device); err != nil {
		t.Fatal(err)
	}
	s.eventually("the request ends", func() bool {
		if err := s.admin.Get(s.ctx, client.ObjectKeyFromObject(request), request); err != nil {
			t.Fatal(err)
		}
		return request.Status.Phase.Ended()
	})
	if request.Status.Phase != ops.WipeRequestFailed || request.Status.Reason != custody.ReasonDeviceIdentityMismatch {
		t.Fatalf("request = %+v", request.Status)
	}
}
