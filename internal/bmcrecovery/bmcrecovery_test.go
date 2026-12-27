package bmcrecovery

import (
	"context"
	"maps"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/prometheus/client_golang/prometheus/testutil"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

const (
	model    = "EXAMPLE-1U"
	firmware = "1.2.3"
	uuid     = "00000000-0000-4000-8000-0000000000a1"
	endpoint = "https://192.0.2.10:443"
)

type fixture struct {
	t        *testing.T
	client   client.Client
	recovery *Recovery
	device   inventory.Device
	now      time.Time
}

func setup(t *testing.T) *fixture {
	t.Helper()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{inventory.AddToScheme, ops.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	f := &fixture{t: t, now: time.Now().UTC().Truncate(time.Second)}
	f.device = inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server-example-001", Namespace: "default", UID: types.UID("device-uid"), Generation: 1},
		Spec: inventory.DeviceSpec{Identity: inventory.DeviceIdentity{SystemUUID: uuid}, BMC: &inventory.BMC{Endpoint: endpoint}}}
	f.device.Status.Discovery = &inventory.DeviceDiscovery{LastAttemptEndpoint: endpoint, Inventory: &inventory.ObservedInventory{Endpoint: endpoint,
		ObservedAt: metav1.NewTime(f.now.Add(-48 * time.Hour)), Managers: []inventory.ObservedManager{{ID: "M", FirmwareVersion: firmware}}, Systems: []inventory.ObservedSystem{{ID: "A", UUID: uuid, Model: model}}}}
	f.hang(custody.ReasonBMCSystemUnanswered)
	state := &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Name: f.device.Name, Namespace: "default", Labels: map[string]string{ops.LabelDeviceUID: "device-uid"}}, Spec: ops.DeviceCustodySpec{Holder: ops.Holder{Type: ops.HolderNone}}}
	f.client = fake.NewClientBuilder().WithScheme(scheme).WithObjects(state).Build()
	f.recovery = &Recovery{Reader: f.client, Writer: f.client, Creator: ops.Creator{Username: "release"}, Namespace: "default", Now: func() time.Time { return f.now },
		Policies: []Policy{{Model: model, Firmware: []string{firmware}}}}
	return f
}

func (f *fixture) hang(reason string) {
	at := metav1.NewTime(f.now)
	f.device.Status.Discovery.LastAttemptAt = &at
	f.device.Status.Conditions = []metav1.Condition{{Type: inventory.ConditionDiscovered, Status: metav1.ConditionUnknown, Reason: reason, ObservedGeneration: 1}}
}

func (f *fixture) resets() []ops.DeviceBMCReset {
	f.t.Helper()
	var list ops.DeviceBMCResetList
	if err := f.client.List(context.Background(), &list); err != nil {
		f.t.Fatal(err)
	}
	return list.Items
}

func (f *fixture) pass(want int) {
	f.t.Helper()
	f.now = f.now.Add(DefaultInterval)
	if err := f.recovery.Recover(context.Background(), []inventory.Device{f.device}); err != nil {
		f.t.Fatal(err)
	}
	if got := f.resets(); len(got) != want {
		f.t.Fatalf("%d resets, want %d", len(got), want)
	}
}

func (f *fixture) end(phase ops.Phase, reason string) {
	f.t.Helper()
	for _, reset := range f.resets() {
		if reset.Status.Phase.Ended() {
			continue
		}
		finished := metav1.NewTime(f.now)
		reset.CreationTimestamp = finished
		reset.Status = ops.OperationStatus{Phase: phase, Reason: reason, FinishedAt: &finished}
		if err := f.client.Update(context.Background(), &reset); err != nil {
			f.t.Fatal(err)
		}
	}
}

func TestAHungBMCOnAnIdleServerGetsOneReset(t *testing.T) {
	f := setup(t)
	f.pass(1)
	reset := f.resets()[0]
	if reset.GenerateName == "" || !reset.Spec.OnlyIfHung || reset.Spec.ExpectedSystemUUID != uuid || reset.Spec.Authority.ServiceRequest == nil || reset.Spec.Creator.Username != "release" || reset.Labels[ops.LabelDeviceUID] != "device-uid" {
		t.Fatalf("reset = %+v", reset)
	}
	f.pass(1)
}

func TestALimitStopsResetsThatDoNotHelp(t *testing.T) {
	f := setup(t)
	f.pass(1)
	f.end(ops.PhaseFailed, custody.ReasonBMCSystemUnanswered)
	f.pass(1)
	f.hang(custody.ReasonBMCSystemUnanswered)
	f.pass(1)
	f.now = f.now.Add(DefaultSpacing)
	f.hang(custody.ReasonBMCSystemUnanswered)
	f.pass(2)
	f.end(ops.PhaseFailed, custody.ReasonBMCSystemUnanswered)
	f.now = f.now.Add(2 * DefaultSpacing)
	f.hang(custody.ReasonBMCSystemUnanswered)
	f.recovery = &Recovery{Reader: f.client, Writer: f.client, Namespace: "default", Now: f.recovery.Now, Policies: f.recovery.Policies}
	f.pass(2)
	if testutil.ToFloat64(exhausted) != 1 {
		t.Fatal("a BMC past its limit is not counted")
	}
	f.now = f.now.Add(DefaultWindow)
	f.hang(custody.ReasonBMCSystemUnanswered)
	f.pass(3)
	if testutil.ToFloat64(exhausted) != 0 {
		t.Fatal("a BMC inside its limit is counted")
	}
}

func TestAResetThatWasNotNeededDoesNotUseTheLimit(t *testing.T) {
	f := setup(t)
	for index, reason := range []string{custody.ReasonBMCAnswered, custody.ReasonBMCNotHung, custody.ReasonExpired, custody.ReasonExpired, custody.ReasonExpired} {
		phase := ops.PhaseFailed
		if reason == custody.ReasonExpired {
			phase = ops.PhaseCancelled
		}
		f.hang(custody.ReasonBMCSystemUnanswered)
		f.pass(index + 1)
		f.end(phase, reason)
		f.now = f.now.Add(2 * DefaultSpacing)
	}
}

func TestNoResetIsOrdered(t *testing.T) {
	for name, change := range map[string]func(*fixture){
		"no policy":                 func(f *fixture) { f.recovery.Policies = nil },
		"another model":             func(f *fixture) { f.recovery.Policies = []Policy{{Model: "EXAMPLE-2U", Firmware: []string{firmware}}} },
		"another firmware":          func(f *fixture) { f.recovery.Policies = []Policy{{Model: model, Firmware: []string{"1.2.4"}}} },
		"the firmware is not known": func(f *fixture) { f.device.Status.Discovery.Inventory.Managers = nil },
		"Redfish refuses everyone":  func(f *fixture) { f.hang(custody.ReasonBMCRedfishStuck) },
		"the BMC is unreachable":    func(f *fixture) { f.hang("Unreachable") },
		"discovery has stopped":     func(f *fixture) { f.now = f.now.Add(2 * maxReadAge) },
		"the Device changed since":  func(f *fixture) { f.device.Generation = 2 },
		"a retired Device":          func(f *fixture) { f.device.Spec.Lifecycle = inventory.DeviceRetired },
		"the BMC moved":             func(f *fixture) { f.device.Spec.BMC = &inventory.BMC{Endpoint: "https://192.0.2.11:443"} },
		"an operation is running": func(f *fixture) {
			state := &ops.DeviceCustody{}
			if err := f.client.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: f.device.Name}, state); err != nil {
				f.t.Fatal(err)
			}
			state.Spec.ActiveOperation = &ops.ActiveOperation{OperationReference: ops.OperationReference{Kind: "DeviceInstallation", Name: "install"}}
			if err := f.client.Update(context.Background(), state); err != nil {
				f.t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			change(f)
			f.pass(0)
		})
	}
}

func TestAServerOfAnotherSiteIsLeftAlone(t *testing.T) {
	f := setup(t)
	serves := false
	f.recovery.Serves = func(device *inventory.Device) bool { return serves && device.Name == f.device.Name }
	f.pass(0)
	serves = true
	f.pass(1)
}

func TestHungBMCsAreCountedWithNoPolicy(t *testing.T) {
	f := setup(t)
	f.recovery.Policies = nil
	f.pass(0)
	if testutil.ToFloat64(bmcs.WithLabelValues(model, stateHung)) != 1 {
		t.Fatal("the hung BMC is not counted")
	}
}

func TestIPMIIsUsedOnlyWhereThePolicyAllowsIt(t *testing.T) {
	for name, c := range map[string]struct {
		ipmi   bool
		fault  string
		failed string
		want   []ops.BMCResetMethod
	}{
		"a hang":                                {true, custody.ReasonBMCSystemUnanswered, "", []ops.BMCResetMethod{""}},
		"a hang, no IPMI":                       {false, custody.ReasonBMCSystemUnanswered, "", []ops.BMCResetMethod{ops.BMCResetRedfish}},
		"a hang Redfish did not clear":          {true, custody.ReasonBMCSystemUnanswered, custody.ReasonBMCSystemUnanswered, []ops.BMCResetMethod{"", ops.BMCResetIPMI}},
		"a hang Redfish did not clear, no IPMI": {false, custody.ReasonBMCSystemUnanswered, custody.ReasonBMCSystemUnanswered, []ops.BMCResetMethod{ops.BMCResetRedfish, ops.BMCResetRedfish}},
		"Redfish refuses everyone":              {true, custody.ReasonBMCRedfishStuck, "", []ops.BMCResetMethod{ops.BMCResetIPMI}},
		"Redfish refuses everyone, no IPMI":     {false, custody.ReasonBMCRedfishStuck, "", nil},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			f.recovery.Policies[0].IPMI = c.ipmi
			f.hang(c.fault)
			f.pass(min(len(c.want), 1))
			if c.failed != "" {
				f.end(ops.PhaseFailed, c.failed)
				f.now = f.now.Add(2 * DefaultSpacing)
				f.hang(c.fault)
				f.pass(2)
			}
			got := map[ops.BMCResetMethod]int{}
			for _, reset := range f.resets() {
				got[reset.Spec.Method]++
			}
			want := map[ops.BMCResetMethod]int{}
			for _, method := range c.want {
				want[method]++
			}
			if !maps.Equal(got, want) {
				t.Fatalf("methods = %v, want %v", got, want)
			}
		})
	}
}

func TestAFailedIPMIResetEndsAutomaticResets(t *testing.T) {
	for name, c := range map[string]struct {
		reason, evidence string
		gaveUp           bool
	}{
		"it did not help":            {custody.ReasonBMCSystemUnanswered, `{"method":"IPMI"}`, true},
		"the login failed":           {custody.ReasonIPMIResetNotSent, "", true},
		"the site does not allow it": {custody.ReasonIPMINotAllowed, "", true},
		"the BMC was busy":           {custody.ReasonBMCBusy, "", false},
		"a Redfish reset":            {custody.ReasonBMCSystemUnanswered, `{"method":"Redfish"}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			f.recovery.Policies[0].IPMI = true
			f.hang(custody.ReasonBMCRedfishStuck)
			f.pass(1)
			f.end(ops.PhaseFailed, c.reason)
			reset := f.resets()[0]
			if c.evidence != "" {
				reset.Status.Evidence = &runtime.RawExtension{Raw: []byte(c.evidence)}
				if err := f.client.Update(context.Background(), &reset); err != nil {
					t.Fatal(err)
				}
			}
			f.now = f.now.Add(2 * DefaultWindow)
			f.hang(custody.ReasonBMCRedfishStuck)
			if !c.gaveUp {
				f.pass(2)
				return
			}
			f.pass(1)
			if got := testutil.ToFloat64(exhausted); got != 1 {
				t.Fatalf("exhausted = %v", got)
			}
			f.device.Status.Discovery.Inventory.ObservedAt = metav1.NewTime(f.now)
			f.pass(2)
		})
	}
}

func TestPolicies(t *testing.T) {
	for name, c := range map[string]struct {
		policies []Policy
		valid    bool
	}{
		"none":            {nil, true},
		"one":             {[]Policy{{Model: model, Firmware: []string{firmware}}}, true},
		"no firmware":     {[]Policy{{Model: model}}, false},
		"empty firmware":  {[]Policy{{Model: model, Firmware: []string{""}}}, false},
		"no model":        {[]Policy{{Firmware: []string{firmware}}}, false},
		"the model twice": {[]Policy{{Model: model, Firmware: []string{"1"}}, {Model: model, Firmware: []string{"2"}}}, false},
	} {
		if err := Validate(c.policies); (err == nil) != c.valid {
			t.Errorf("%s: %v", name, err)
		}
	}
}

func (f *fixture) wipe(change func(*ops.DeviceWipe)) {
	f.t.Helper()
	finished := metav1.NewTime(f.now)
	wipe := &ops.DeviceWipe{ObjectMeta: metav1.ObjectMeta{Name: "wipe-example", Namespace: "default", Labels: map[string]string{ops.LabelDeviceUID: "device-uid"}},
		Spec: ops.DeviceWipeSpec{Drives: []ops.PlannedDrive{{ManifestDrive: ops.ManifestDrive{Name: "disk-0", SerialNumber: "EXAMPLE-RAID-A", CapacityBytes: 8 << 40},
			Methods: []ops.CleaningMethod{ops.MethodBMCSecureErase}, Verify: &ops.VerifySpec{Mode: ops.VerifyBMCTask}, TimePerTiB: &metav1.Duration{Duration: time.Hour}, Attachment: ops.AttachmentRAIDController}}},
		Status: ops.OperationStatus{Admission: &ops.OperationAdmission{Fence: 1}, Fence: 1, Phase: ops.PhaseFailed, Reason: custody.ReasonStepFailed, FinishedAt: &finished}}
	if change != nil {
		change(wipe)
	}
	if err := f.client.Create(context.Background(), wipe); err != nil {
		f.t.Fatal(err)
	}
}

func TestNoResetIsOrderedWhileAnEraseMayRun(t *testing.T) {
	for _, fault := range []string{custody.ReasonBMCSystemUnanswered, custody.ReasonBMCRedfishStuck} {
		f := setup(t)
		f.recovery.Policies[0].IPMI = true
		f.wipe(nil)
		var lines []string
		ctx := log.IntoContext(t.Context(), funcr.New(func(_, args string) { lines = append(lines, args) }, funcr.Options{}))
		f.hang(fault)
		for range 3 {
			f.now = f.now.Add(DefaultInterval)
			if err := f.recovery.Recover(ctx, []inventory.Device{f.device}); err != nil {
				t.Fatal(err)
			}
		}
		if len(f.resets()) != 0 || testutil.ToFloat64(heldBack) != 1 || len(lines) != 1 || !strings.Contains(lines[0], "wipe-example") {
			t.Fatalf("%d resets, %v held back, logged %q", len(f.resets()), testutil.ToFloat64(heldBack), lines)
		}
		f.now = f.now.Add(8*time.Hour - 5*DefaultInterval)
		f.hang(fault)
		f.pass(0)
		f.now = f.now.Add(3 * DefaultInterval)
		f.hang(fault)
		f.pass(1)
		if testutil.ToFloat64(heldBack) != 0 {
			t.Fatal("an ordered reset is counted as held back")
		}
	}
}

func TestARedfishResetIsNotHeldBackForAnErase(t *testing.T) {
	f := setup(t)
	f.wipe(nil)
	f.pass(1)
	if reset := f.resets()[0]; reset.Spec.Method != ops.BMCResetRedfish {
		t.Fatalf("method = %q", reset.Spec.Method)
	}
}

func TestABusyBMCDoesNotUseTheLimitAndIsCounted(t *testing.T) {
	f := setup(t)
	for count := 1; count <= DefaultAttempts+1; count++ {
		f.hang(custody.ReasonBMCSystemUnanswered)
		f.pass(count)
		f.end(ops.PhaseFailed, custody.ReasonBMCBusy)
		f.pass(count)
		if testutil.ToFloat64(heldBack) != 1 || testutil.ToFloat64(exhausted) != 0 {
			t.Fatalf("after %d refusals: %v held back, %v exhausted", count, testutil.ToFloat64(heldBack), testutil.ToFloat64(exhausted))
		}
		f.now = f.now.Add(2 * DefaultSpacing)
	}
}

func TestAWipeThatStartedNoBMCEraseDelaysNoReset(t *testing.T) {
	for name, change := range map[string]func(*ops.DeviceWipe){
		"the BMC did not answer the wipe": func(w *ops.DeviceWipe) { w.Status.Reason = custody.ReasonBMCSystemUnanswered },
		"it was never admitted":           func(w *ops.DeviceWipe) { w.Status = ops.OperationStatus{Phase: ops.PhasePending} },
		"it plans no BMC erase": func(w *ops.DeviceWipe) {
			w.Spec.Drives[0].Attachment, w.Spec.Drives[0].Verify = "", &ops.VerifySpec{Mode: ops.VerifyFull}
		},
		"it is another server's": func(w *ops.DeviceWipe) { w.Labels[ops.LabelDeviceUID] = "other-uid" },
	} {
		t.Run(name, func(t *testing.T) {
			f := setup(t)
			f.recovery.Policies[0].IPMI = true
			f.wipe(change)
			f.pass(1)
		})
	}
}
