package serverstatus

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"github.com/prometheus/client_golang/prometheus/testutil"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/cleaning"
	"go.datum.net/fleet/internal/custody"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// TestTheGaugeCountsEachReasonAsItsOwnState counts one server for one reason
// at a time. Every reason a release stops for has a state.
func TestTheGaugeCountsEachReasonAsItsOwnState(t *testing.T) {
	want := map[string]string{"WipeFailed": "wipe_failed", "WipeUnproven": "wipe_unproven", "NoWipeMethod": "no_wipe_method", "DriveMissing": "drive_missing", "DriveUncovered": "drive_uncovered",
		"NoDriveToWipe": "no_drive_to_wipe", "CustodyLost": "custody_lost", "DeviceRecreated": "device_recreated", "ReleaseUnproven": "release_unproven", "HolderEnded": "holder_ended", "NotACustomer": "not_a_customer",
		"WipeProofEnded": "wipe_proof_ended", "WipeRequired": "wipe_required", "NoReleaseWipe": "no_release_wipe", "DrivesNotErasable": "drives_not_erasable",
		"Recovering": "recovering", "RecoveryFailed": "recovery_failed"}
	for reason := range stops {
		if want[reason] == "" {
			t.Errorf("%s has no state", reason)
		}
	}
	for reason, state := range want {
		count(map[string]int{reason: 1, "Releasing": 1}, now)
		for _, other := range want {
			if got := testutil.ToFloat64(stranded.WithLabelValues(other)); got != map[bool]float64{true: 1}[other == state] {
				t.Errorf("%s: %s = %v", reason, other, got)
			}
		}
	}
	if testutil.CollectAndCount(stranded) != len(want) || testutil.ToFloat64(lastPass) != float64(now.Unix()) {
		t.Errorf("%d states, last pass %v", testutil.CollectAndCount(stranded), testutil.ToFloat64(lastPass))
	}
}

// TestAHolderIsReadAgainBeforeItCountsAsOver hides from the list an allocation
// that custody names, as one created between the two lists is.
func TestAHolderIsReadAgainBeforeItCountsAsOver(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{inventory.AddToScheme, ops.AddToScheme, metal.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	held := func(allocation string) *ops.DeviceCustody {
		state := &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Name: deviceName, Namespace: namespace, Labels: map[string]string{ops.LabelDeviceUID: "example-uid-1"}}}
		if state.Spec.Holder = (ops.Holder{Type: ops.HolderNone}); allocation != "" {
			state.Spec.Holder = ops.Holder{Type: ops.HolderAllocation, AllocationRef: &ops.LocalReference{Name: allocation}}
		}
		return state
	}
	live, over, next := newAllocation(metal.AllocationActive), newAllocation(metal.AllocationReleased), newAllocation(metal.AllocationActive)
	next.Name = "example-allocation-2"
	capacity := newCapacity(preparedTrue, healthyTrue, cond(custody.ConditionAvailable, metav1.ConditionFalse, "Held", "the holder is Allocation"))
	for name, test := range map[string]struct {
		allocations []client.Object
		now         *ops.DeviceCustody
		reason      string
	}{
		"created meanwhile":   {[]client.Object{&live}, held("example-allocation"), "InUse"},
		"deleted":             {nil, held("example-allocation"), reasonHolderEnded},
		"Released":            {[]client.Object{&over}, held("example-allocation"), reasonHolderEnded},
		"freed meanwhile":     {nil, held(""), "OperationRunning"},
		"next one holds it":   {[]client.Object{&next}, held("example-allocation-2"), "InUse"},
		"custody is replaced": {nil, nil, "InUse"},
	} {
		objects := append([]client.Object{newDevice(), capacity.DeepCopyObject().(client.Object)}, test.allocations...)
		if test.now != nil {
			objects = append(objects, test.now)
		}
		reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
			List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, options ...client.ListOption) error {
				switch list := list.(type) {
				case *metal.MachineAllocationList:
					return nil
				case *ops.DeviceCustodyList:
					list.Items = []ops.DeviceCustody{*held("example-allocation")}
					return nil
				}
				return c.List(ctx, list, options...)
			}}).Build()
		inputs, err := (&Projector{Reader: reader, Namespace: namespace}).Inputs(context.Background())
		if err != nil || len(inputs) != 1 {
			t.Fatalf("%s: %d servers, %v", name, len(inputs), err)
		}
		inputs[0].Now = now
		if got := Derive(inputs[0]); got.Reasons[0].Reason != test.reason {
			t.Errorf("%s: reasons = %+v, want %s", name, got.Reasons, test.reason)
		}
	}
}

// TestAProjectIsGoneOnlyAfterTwoGoodReads never accuses a project that became
// a customer while the customers could not be read, or that one read left out.
func TestAProjectIsGoneOnlyAfterTwoGoodReads(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{inventory.AddToScheme, ops.AddToScheme, metal.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	capacity := newCapacity(preparedTrue, healthyTrue, cond(custody.ConditionAvailable, metav1.ConditionFalse, "Held", "the holder is Allocation"))
	const project, active = "example-project", metal.AllocationActive
	type pass struct {
		customers string // "-" is a failed read
		after     time.Duration
		held      string
		gone      bool
	}
	for name, passes := range map[string][]pass{
		"gone":                            {{project, 0, active, false}, {"other", 0, active, false}, {"other", 0, active, true}, {"other", 0, active, true}, {project, 0, active, false}},
		"left out of one read":            {{project, 0, active, false}, {"other", 0, active, false}, {project, 0, active, false}, {"other", 0, active, false}},
		"became a customer in an outage":  {{"other", 0, "", false}, {"other", 0, "", false}, {"-", time.Minute, active, false}, {"-", time.Minute, active, false}, {project, 0, active, false}},
		"left out of the read before one": {{"other", 0, active, false}, {"-", time.Minute, active, false}, {"-", time.Minute, active, false}, {"other", 0, active, true}},
		"gone before an outage":           {{"other", 0, active, false}, {"other", 0, active, true}, {"-", customersKept - time.Second, active, true}, {"-", time.Second, active, false}, {"other", 0, active, false}, {"other", 0, active, true}},
		"came back in an outage":          {{"other", 0, metal.AllocationReleased, false}, {"other", 0, metal.AllocationReleased, false}, {"-", time.Minute, active, false}, {project, 0, active, false}},
		"never read":                      {{"-", 0, active, false}, {"-", time.Hour, active, false}},
	} {
		clock := now
		var served pass
		projector := &Projector{Namespace: namespace, Now: func() time.Time { return clock }, Customers: func(context.Context) (map[string]bool, error) {
			if served.customers == "-" {
				return nil, errors.New("not read")
			}
			return map[string]bool{served.customers: true}, nil
		}}
		for step, next := range passes {
			served, clock = next, clock.Add(next.after)
			objects := []client.Object{newDevice(), capacity.DeepCopyObject().(client.Object)}
			if next.held != "" {
				allocation := newAllocation(next.held)
				objects = append(objects, &allocation)
			}
			projector.Reader = fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build()
			inputs, err := projector.Inputs(context.Background())
			if err != nil || len(inputs) != 1 {
				t.Fatalf("%s: %d servers, %v", name, len(inputs), err)
			}
			inputs[0].Custody = nil
			got := Derive(inputs[0])
			if gone := slices.ContainsFunc(got.Reasons, func(r ops.ServerHealthReason) bool { return r.Reason == reasonNotACustomer }); gone != next.gone {
				t.Errorf("%s, pass %d: gone = %v, want %v", name, step+1, gone, next.gone)
			}
		}
	}
}

// TestCustodyThatCannotBeUsedIsNotNoCustody reads custody that is stored under
// the Device's name. Only custody of this incarnation that stays is used.
func TestCustodyThatCannotBeUsedIsNotNoCustody(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{inventory.AddToScheme, ops.AddToScheme, metal.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	stored := func(uid string, ending bool) *ops.DeviceCustody {
		state := &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Name: deviceName, Namespace: namespace, Labels: map[string]string{ops.LabelDeviceUID: uid}}}
		state.Spec.Holder = ops.Holder{Type: ops.HolderNone}
		if ending {
			at := metav1.NewTime(now)
			state.DeletionTimestamp, state.Finalizers = &at, []string{"example.com/finalizer"}
		}
		return state
	}
	for name, test := range map[string]struct {
		state            *ops.DeviceCustody
		noDevice         bool
		usable, unusable bool
	}{
		"none":                {},
		"usable":              {state: stored("example-uid-1", false), usable: true},
		"ending":              {state: stored("example-uid-1", true), unusable: true},
		"another incarnation": {state: stored("example-uid-0", false), unusable: true},
		"no Device":           {state: stored("example-uid-1", false), noDevice: true, unusable: true},
	} {
		capacity := ready()
		objects := []client.Object{&capacity}
		if !test.noDevice {
			objects = append(objects, newDevice())
		}
		if test.state != nil {
			objects = append(objects, test.state)
		}
		inputs, err := (&Projector{Reader: fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).Build(), Namespace: namespace}).Inputs(context.Background())
		if err != nil || len(inputs) != 1 {
			t.Fatalf("%s: %d servers, %v", name, len(inputs), err)
		}
		if in := inputs[0]; (in.Custody != nil) != test.usable || (in.UnusableCustody != nil) != test.unusable {
			t.Errorf("%s: custody %v, unusable %v", name, in.Custody, in.UnusableCustody)
		}
	}
}

// TestAStoppedReleaseAsksForARecoveryOnceItsCapacityPolicyQualifies stops a
// release whose pinned policy has no rule for a drive behind a RAID controller.
// The step is plainly to create a recovery only while a recovery would use the
// policy that the capacity names now. Until then, and while that policy cannot be
// read, the step names it as a condition.
func TestAStoppedReleaseAsksForARecoveryOnceItsCapacityPolicyQualifies(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{inventory.AddToScheme, ops.AddToScheme, metal.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	const model = "example-drive"
	pinned := ops.CleaningPolicySpec{Assurance: ops.AssuranceClear, Rules: []ops.CleaningRule{{Name: "nvme-ssd", Match: ops.DriveMatch{Protocol: ops.ProtocolNVMe, MediaType: ops.MediaSSD},
		Methods: []ops.CleaningMethod{ops.MethodOverwrite}, Verify: ops.VerifySpec{Mode: ops.VerifyFull}, TimePerTiB: metav1.Duration{Duration: time.Hour}}}}
	covers := pinned
	behind := pinned.Rules[0]
	behind.Name, behind.Match.Attachment = "nvme-behind-raid", ops.AttachmentRAIDController
	behind.Methods, behind.Verify = []ops.CleaningMethod{ops.MethodBMCSecureErase}, ops.VerifySpec{Mode: ops.VerifyBMCTask}
	covers.Rules = []ops.CleaningRule{pinned.Rules[0], behind}
	covers.Qualified = []ops.QualifiedModel{{Model: model, Firmware: []string{"example"}, Methods: []ops.CleaningMethod{ops.MethodBMCSecureErase}}}
	differs := covers
	differs.Rules = slices.Clone(covers.Rules)
	differs.Rules[0].Methods = []ops.CleaningMethod{ops.MethodFormat, ops.MethodOverwrite}
	for name, spec := range map[string]ops.CleaningPolicySpec{"pinned": pinned, "covers": covers, "differs": differs} {
		if err := cleaning.Validate(spec); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}

	device := newDevice()
	device.Status.Discovery.Inventory.Systems[0].Storage = &inventory.ObservedStorage{Drives: []inventory.ObservedDrive{
		{ID: "disk-0", SerialNumber: "SN-EXAMPLE-0", Model: model, Firmware: "example", Protocol: "NVMe", MediaType: "SSD", CapacityBytes: 1 << 30, BehindRAIDController: true},
		{ID: "disk-1", SerialNumber: "SN-EXAMPLE-1", Model: model, Firmware: "example", Protocol: "NVMe", MediaType: "SSD", CapacityBytes: 1 << 30}}}
	allocation := newAllocation(metal.AllocationReleasing, metav1.Condition{Type: custody.ConditionCleaning, Status: metav1.ConditionFalse, Reason: custody.ReasonWipeFailed, LastTransitionTime: metav1.NewTime(now.Add(-time.Hour))})
	allocation.Spec.CleaningPolicy = ops.PinnedCleaningPolicy{CleaningPolicyReference: ops.CleaningPolicyReference{Name: "example-pinned"}, Spec: pinned}
	state := &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Name: deviceName, Namespace: namespace, Labels: map[string]string{ops.LabelDeviceUID: string(device.UID)}},
		Spec: ops.DeviceCustodySpec{Holder: ops.Holder{Type: ops.HolderRelease, AllocationRef: &ops.LocalReference{Name: allocation.Name}, OpenGates: []ops.ReleaseGate{ops.GateCleaning}}}}
	capacity := newCapacity(preparedTrue, healthyTrue, held(ops.HolderRelease))

	for name, test := range map[string]struct {
		policy *ops.CleaningPolicySpec
		unread bool
		next   string
	}{
		"adds only the missing rule":     {policy: &covers, next: "Create a DeviceReleaseRecovery to wipe and release it, which Fleet refuses if the server's site cannot erase every drive"},
		"has no rule either":             {policy: &pinned, next: moveDriveRecoverNext},
		"changes how a drive is cleaned": {policy: &differs, next: moveDriveRecoverNext},
		"does not exist":                 {next: moveDriveRecoverNext},
		"qualifies, but cannot be read":  {policy: &covers, unread: true, next: moveDriveRecoverNext},
	} {
		objects := []client.Object{device.DeepCopyObject().(client.Object), allocation.DeepCopyObject().(client.Object), state.DeepCopyObject().(client.Object), capacity.DeepCopyObject().(client.Object)}
		if test.policy != nil {
			objects = append(objects, &ops.CleaningPolicy{ObjectMeta: metav1.ObjectMeta{Name: capacity.Spec.CleaningPolicyRef.Name, Namespace: namespace}, Spec: *test.policy})
		}
		reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(objects...).WithInterceptorFuncs(interceptor.Funcs{
			Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
				if _, policy := object.(*ops.CleaningPolicy); policy && test.unread {
					return errors.New("synthetic: not readable")
				}
				return c.Get(ctx, key, object, options...)
			}}).Build()
		logged := 0
		ctx := log.IntoContext(context.Background(), funcr.New(func(string, string) { logged++ }, funcr.Options{Verbosity: 1}))
		inputs, err := (&Projector{Reader: reader, Namespace: namespace, Now: func() time.Time { return now }}).Inputs(ctx)
		if err != nil || len(inputs) != 1 {
			t.Fatalf("%s: %d servers, %v", name, len(inputs), err)
		}
		if got := Derive(inputs[0]); got.Next != test.next || got.Reasons[0].Reason != custody.ReasonWipeFailed {
			t.Errorf("the capacity's policy %s: next %q for %+v, want %q", name, got.Next, got.Reasons, test.next)
		}
		if (logged != 0) != test.unread {
			t.Errorf("the capacity's policy %s: %d lines logged, want some only for a read that failed", name, logged)
		}
	}
}

// TestNoRecoveryIsAskedForWhereItWouldBeRefused stops the release of a server
// whose project is gone for each reason. The step offers a recovery only where
// the release controller would not refuse one for that reason. One that takes
// over from a failed recovery is not refused for it.
func TestNoRecoveryIsAskedForWhereItWouldBeRefused(t *testing.T) {
	const back = "Make the project a customer again"
	refused := map[string]bool{custody.ReasonNoWipeMethod: true, custody.ReasonDriveMissing: true, custody.ReasonDriveUncovered: true, custody.ReasonNoDriveToWipe: true, custody.ReasonDeviceRecreated: true}
	for reason := range stops {
		if reason == custody.ReasonReleaseUnproven {
			continue // An allocation-only server, which no wipe cleans.
		}
		allocation := newAllocation(metal.AllocationReleasing, cond(custody.ConditionCleaning, metav1.ConditionFalse, reason, ""))
		in := inputs(newDevice(), newCapacity(preparedTrue, healthyTrue, held(ops.HolderRelease)))
		in.Custody, in.Allocations, in.Gone = holding(ops.HolderRelease), []metal.MachineAllocation{allocation}, map[string]bool{"example-project": true}
		in.Custody.Holder.AllocationRef = &ops.LocalReference{Name: allocation.Name}
		step := func() string {
			v := withoutCustomer(verdict{findings: []finding{{reason: "Releasing"}}}, binding{allocation: &allocation, phase: metal.AllocationReleasing}, &in.Capacities[0], in)
			return v.primary().next
		}
		offer := back + ", or create a DeviceReleaseRecovery to wipe and release the server"
		if want := map[bool]string{true: back, false: offer}[refused[reason]]; step() != want {
			t.Errorf("%s: next %q, want %q", reason, step(), want)
		}
		in.Custody.Holder.Recovery = &ops.LocalReference{Name: "example-recovery"}
		if step() != offer {
			t.Errorf("%s, and a recovery holds the server: next %q, want %q", reason, step(), offer)
		}
	}
}

// TestARecoveryUnderTheCapacityPolicySaysTheSiteCanRefuse reads a server in use by
// a project that is gone, with a drive that only the capacity's policy covers.
func TestARecoveryUnderTheCapacityPolicySaysTheSiteCanRefuse(t *testing.T) {
	allocation := newAllocation(metal.AllocationActive)
	allocation.Spec.CleaningPolicy.Spec = ops.CleaningPolicySpec{Assurance: ops.AssuranceClear, Rules: []ops.CleaningRule{{Name: "nvme-ssd", Match: ops.DriveMatch{Protocol: ops.ProtocolNVMe, MediaType: ops.MediaSSD}, Methods: []ops.CleaningMethod{ops.MethodOverwrite}}}}
	device := newDevice()
	device.Status.Discovery.Inventory.Systems[0].Storage = &inventory.ObservedStorage{Drives: []inventory.ObservedDrive{{ID: "disk-0", SerialNumber: "SN-EXAMPLE", Protocol: "NVMe", MediaType: "SSD", CapacityBytes: 1 << 30, BehindRAIDController: true}}}
	in := inputs(device, newCapacity(preparedTrue, healthyTrue, held(ops.HolderAllocation)))
	in.Custody, in.Allocations, in.Gone = holding(ops.HolderAllocation), []metal.MachineAllocation{allocation}, map[string]bool{"example-project": true}
	for replaceable, want := range map[bool]string{
		false: "Make the project a customer again",
		true:  "Make the project a customer again, or create a DeviceReleaseRecovery to wipe and release the server, which Fleet refuses if the server's site cannot erase every drive",
	} {
		in.Replaceable = map[string]bool{allocation.Name: replaceable}
		if got := Derive(in); got.Next != want {
			t.Errorf("replaceable %v: next %q, want %q", replaceable, got.Next, want)
		}
	}
}
