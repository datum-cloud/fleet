package allocation

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/cleaning"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
)

// gatedSite counts the deliveries it is asked for. While it is down each one
// fails. Otherwise it takes each one, and hands it to the site only with pass.
type gatedSite struct {
	*sweepingSite
	mu         sync.Mutex
	down, pass bool
	asked      int
	taken      []site.Assignment
}

func (s *gatedSite) Deliver(ctx context.Context, assignment site.Assignment, payload *site.Payload) error {
	s.mu.Lock()
	down, pass := s.down, s.pass
	s.asked++
	if !down {
		s.taken = append(s.taken, assignment)
	}
	s.mu.Unlock()
	switch {
	case down:
		return errors.New("the site is unreachable")
	case pass:
		return s.sweepingSite.Deliver(ctx, assignment, payload)
	}
	return nil
}

func (s *gatedSite) set(down, pass bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.down, s.pass, s.asked, s.taken = down, pass, 0, nil
}

func (s *gatedSite) seen() (asked, taken int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.asked, len(s.taken)
}

func (e *env) gate() *gatedSite {
	gated := &gatedSite{sweepingSite: e.site}
	e.loop.Courier.Sites.Sites[siteName] = gated
	return gated
}

func staffEnvelope(device *inventory.Device) ops.OperationEnvelope {
	return ops.OperationEnvelope{Creator: staffCreator, DeviceRef: ops.DeviceReference{Name: device.Name}, Authority: ops.Authority{ServiceRequest: &ops.ServiceRequest{Reason: "synthetic staff operation"}}}
}

// staffMeta names a staff operation for the Device.
func staffMeta(device *inventory.Device, kind string) metav1.ObjectMeta {
	return metav1.ObjectMeta{GenerateName: device.Name + "-" + kind + "-", Namespace: namespace, Labels: map[string]string{ops.LabelDeviceUID: string(device.UID)}}
}

// customerOf is the number of the customer that held gives the server to.
func customerOf(device *inventory.Device) int {
	var n int
	if _, err := fmt.Sscanf(device.Name, "server-example-%d", &n); err != nil {
		panic(err)
	}
	return n + 1
}

// held allocates the server, the only one offered.
func (e *env) held(device *inventory.Device) *fleetv1.MachineAllocation {
	e.t.Helper()
	held, err := e.allocator.Allocate(e.ctx, e.request(customerOf(device)))
	if err != nil {
		e.t.Fatal(err)
	}
	if held.Spec.DeviceRef.Name != device.Name {
		e.t.Fatalf("allocated %s, want %s", held.Spec.DeviceRef.Name, device.Name)
	}
	return held
}

// deliveredKinds starts one operation of each kind that changes a server.
var deliveredKinds = map[string]struct {
	kind string
	// used starts from a server that a release wiped.
	used  bool
	start func(e *env, device *inventory.Device)
}{
	"free server wipe": {kind: "DeviceWipe", used: true, start: func(e *env, device *inventory.Device) {
		e.unwipe(device.Name)
		request := newWipeRequest("wipe-example", device)
		e.create(request)
		e.wipeFree(request.Name, 2)
	}},
	"release wipe": {kind: "DeviceWipe", start: func(e *env, device *inventory.Device) {
		held := e.held(device)
		e.until("the release's wipe is active", func() bool {
			if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(held), held); err != nil {
				e.t.Fatal(err)
			}
			if _, err := e.allocator.Release(e.ctx, held, machine(customerOf(device))); err != nil {
				e.t.Logf("release: %v", err)
			}
			return e.custody(held.Spec.DeviceRef.Name).Spec.ActiveOperation != nil
		})
	}},
	"disk wipe": {kind: "DeviceDiskWipe", start: func(e *env, device *inventory.Device) {
		e.addDrive(device.Name, "disk-1")
		device = e.device(device.Name)
		drives := cleaning.StorageOf(device).Drives
		e.create(&ops.DeviceDiskWipe{ObjectMeta: staffMeta(device, "diskwipe"), Spec: ops.DeviceDiskWipeSpec{OperationEnvelope: staffEnvelope(device),
			ExpectedSystemUUID: device.Spec.Identity.SystemUUID, InstallTarget: drives[0].SerialNumber, Disks: []string{drives[1].SerialNumber}}})
	}},
	"staff installation": {kind: "DeviceInstallation", start: func(e *env, device *inventory.Device) {
		e.create(&ops.DeviceInstallation{ObjectMeta: staffMeta(device, "install"), Spec: ops.DeviceInstallationSpec{OperationEnvelope: staffEnvelope(device),
			Image: ops.ImageInput{Name: imageName, Digest: imageDigest, FirmwareModes: []string{fleetv1.FirmwareUEFI},
				Downloads: []ops.DownloadInput{{Name: "os", Reference: "https://images.example/os.raw@sha256:" + strings.Repeat("b", 64)}}},
			BootInterface: "primary", TargetDisks: []string{"serial:" + cleaning.StorageOf(device).Drives[0].SerialNumber}, Delivery: ops.DeliveryInput{Method: ops.DeliveryNetworkBoot}}})
	}},
	"customer installation": {kind: "DeviceInstallation", start: func(e *env, device *inventory.Device) {
		if _, err := e.allocator.Install(e.ctx, e.held(device), Installation{Installation: e.installation(customerOf(device), "install-example", ""), Image: image()}); err != nil {
			e.t.Fatal(err)
		}
	}},
	"customer HTTPS installation": {kind: "DeviceInstallation", used: true, start: func(e *env, device *inventory.Device) {
		request := Installation{Installation: e.installation(customerOf(device), "install-example", ""), Image: image()}
		request.Image.Definition.HTTPSInstall = &fleetv1.HTTPSInstallArtifacts{OSReference: "https://images.example/os.raw@sha256:" + strings.Repeat("b", 64)}
		if _, err := e.allocator.Install(e.ctx, e.held(device), request); err != nil {
			e.t.Fatal(err)
		}
	}},
	"commissioning": {kind: "DeviceCommissioning", start: func(e *env, device *inventory.Device) {
		operation, err := custody.NewCommissioning(device, e.plan, staffCreator, "synthetic commissioning")
		if err != nil {
			e.t.Fatal(err)
		}
		e.create(operation)
	}},
	"power": {kind: "DevicePowerOperation", start: func(e *env, device *inventory.Device) {
		system := &device.Status.Discovery.Inventory.Systems[0]
		system.PowerState, system.ResetTypes, system.ResetTypesObserved = "On", []string{"On", "ForceOff"}, true
		if err := e.admin.Status().Update(e.ctx, device); err != nil {
			e.t.Fatal(err)
		}
		e.create(&ops.DevicePowerOperation{ObjectMeta: staffMeta(device, "power"), Spec: ops.DevicePowerOperationSpec{OperationEnvelope: staffEnvelope(device), Action: "ForceOff", ExpectedSystemUUID: device.Spec.Identity.SystemUUID}})
	}},
	"BMC reset": {kind: "DeviceBMCReset", start: func(e *env, device *inventory.Device) {
		e.create(&ops.DeviceBMCReset{ObjectMeta: staffMeta(device, "bmcreset"), Spec: ops.DeviceBMCResetSpec{OperationEnvelope: staffEnvelope(device), ExpectedSystemUUID: device.Spec.Identity.SystemUUID}})
	}},
}

// TestAnOperationIsNotDeliveredForAnotherDevice admits each kind at a site
// that cannot be reached for several passes. The Device is then deleted and
// recorded again with the same identity. The site takes nothing for the new
// Device once it is back, the server stays unusable, and the operation ends as
// one that may have run, never as one that did not.
func TestAnOperationIsNotDeliveredForAnotherDevice(t *testing.T) {
	for name, test := range deliveredKinds {
		t.Run(name, func(t *testing.T) {
			e, device := (*env)(nil), (*inventory.Device)(nil)
			if test.used {
				e, device = usedServer(t)
			} else {
				e = startEnv(t)
				device = e.server(1)
			}
			gated := e.gate()
			gated.set(true, false)
			test.start(e, device)
			gated.set(true, false)
			for range 3 {
				if err := e.loop.Pass(e.ctx); err == nil {
					t.Fatal("a pass with an unreachable site reported no error")
				}
			}
			state := e.custody(device.Name)
			active := state.Spec.ActiveOperation
			if active == nil || active.Kind != test.kind {
				t.Fatalf("active = %+v, want a %s", active, test.kind)
			}
			// The Device is unchanged so far, so each pass tried to deliver.
			if asked, _ := gated.seen(); asked != 3 {
				t.Fatalf("%d deliveries in 3 passes for an unchanged Device", asked)
			}
			old := e.device(device.Name)
			if err := e.admin.Delete(e.ctx, old); err != nil {
				t.Fatal(err)
			}
			again := e.recreate(old)
			gated.set(false, false)
			for range 3 {
				if err := e.loop.Pass(e.ctx); err != nil {
					t.Errorf("pass: %v", err)
				}
			}
			if asked, _ := gated.seen(); asked != 0 {
				t.Fatalf("a %s admitted for Device %s was delivered %d times for Device %s", test.kind, old.UID, asked, again.UID)
			}
			state = e.custody(device.Name)
			if state.Spec.ActiveOperation == nil || state.Labels[ops.LabelDeviceUID] != string(old.UID) {
				t.Fatalf("custody = %+v, want the operation active for the earlier Device", state.Spec)
			}
			operation := e.loop.Courier.Registry.Kind(active.Kind).New()
			key := client.ObjectKey{Namespace: namespace, Name: active.Name}
			if err := e.admin.Get(e.ctx, key, operation); err != nil {
				t.Fatal(err)
			}
			if status := operation.OperationStatus(); status.Phase != ops.PhaseAdmitted || status.Reason != custody.ReasonDeviceIdentityMismatch || status.Message == "" {
				t.Errorf("status = %+v, want it to say why it is not delivered", status)
			}
			if err := e.loop.Coordinator.Claim(e.ctx, device.Name, again.UID, "alloc-other"); !errors.Is(err, custody.ErrUnavailable) {
				t.Errorf("claim for the new Device = %v, want it refused", err)
			}
			e.loop.Coordinator.Now = func() time.Time { return time.Now().Add(1000 * time.Hour) }
			_ = e.loop.Pass(e.ctx)
			if err := e.admin.Get(e.ctx, key, operation); err != nil {
				t.Fatal(err)
			}
			if status := operation.OperationStatus(); status.Phase != ops.PhaseFailed || !custody.Unproven(*status) || !custody.MayHaveRun(*status) {
				t.Errorf("status at the deadline = %+v, want one that may have run", status)
			}
			if asked, _ := gated.seen(); asked != 0 {
				t.Errorf("%d deliveries after the operation ended", asked)
			}
		})
	}
}

// slowWipe is a wipe that waits for open before it runs.
type slowWipe struct {
	provenWipe
	began chan struct{}
	open  chan struct{}
}

func (w slowWipe) Run(ctx context.Context, work *site.Work) (any, error) {
	close(w.began)
	select {
	case <-w.open:
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	return w.provenWipe.Run(ctx, work)
}

// TestAResultForAnEarlierDeviceIsStillTaken records the Device again while the
// site runs its wipe. The run is not delivered again, its result ends the
// operation, and the new Device's capacity is not offered on it.
func TestAResultForAnEarlierDeviceIsStillTaken(t *testing.T) {
	e, device := usedServer(t)
	e.unwipe(device.Name)
	slow := slowWipe{began: make(chan struct{}), open: make(chan struct{})}
	e.runner.Kinds["DeviceWipe"] = slow
	gated := e.gate()
	gated.set(false, true)
	request := newWipeRequest("wipe-example", device)
	e.create(request)
	e.wipeFree(request.Name, 2)
	if err := e.loop.Pass(e.ctx); err != nil {
		t.Fatal(err)
	}
	<-slow.began
	old := e.device(device.Name)
	if err := e.admin.Delete(e.ctx, old); err != nil {
		t.Fatal(err)
	}
	again := e.recreate(old)
	gated.set(false, true)
	for range 3 {
		if err := e.loop.Pass(e.ctx); err != nil {
			t.Fatal(err)
		}
	}
	if asked, _ := gated.seen(); asked != 0 || e.custody(device.Name).Spec.ActiveOperation == nil {
		t.Fatalf("%d deliveries, custody %+v; want none, and the wipe still active", asked, e.custody(device.Name).Spec)
	}
	close(slow.open)
	e.until("the wipe's result is taken", func() bool { return e.custody(device.Name).Spec.ActiveOperation == nil })
	if err := e.loop.Pass(e.ctx); err != nil {
		t.Fatal(err)
	}
	state := e.custody(device.Name)
	if last := state.Spec.LastResult; last == nil || last.Phase != ops.PhaseSucceeded || state.Labels[ops.LabelDeviceUID] != string(again.UID) {
		t.Fatalf("custody = %+v, want the site's result and the new Device", state)
	}
	if available := e.available(device.Name); available == nil || available.Status != metav1.ConditionFalse {
		t.Fatalf("the new Device's capacity = %+v, want it not offered", available)
	}
	if got := e.wipeFree(request.Name, 2); got.Status.Phase != ops.WipeRequestFailed {
		t.Fatalf("request = %+v, want it Failed: its wipe is no proof for the new Device", got.Status)
	}
}
