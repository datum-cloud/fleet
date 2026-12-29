package allocation

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
)

var eraseBase = time.Date(2026, 12, 28, 15, 0, 0, 0, time.UTC)

func eraseAt(minutes int) *metav1.Time {
	at := metav1.NewTime(eraseBase.Add(time.Duration(minutes) * time.Minute))
	return &at
}

// eraseWipe is a release wipe of three planned drives at fence 2, running the
// given step with the given drive progress.
func eraseWipe(step string, drives ...ops.DriveProgress) *ops.DeviceWipe {
	wipe := &ops.DeviceWipe{Spec: ops.DeviceWipeSpec{Drives: []ops.PlannedDrive{
		{ManifestDrive: ops.ManifestDrive{Name: "disk-0", SerialNumber: "SYNTH-SERIAL-0"}},
		{ManifestDrive: ops.ManifestDrive{Name: "disk-1", SerialNumber: "SYNTH-SERIAL-1"}},
		{ManifestDrive: ops.ManifestDrive{Name: "disk-2", SerialNumber: "SYNTH-SERIAL-2"}},
	}}}
	wipe.Name = "alloc-example-wipe-1"
	wipe.Status.Phase, wipe.Status.Fence = ops.PhaseDispatched, 2
	if step != "" {
		wipe.Status.Progress = &ops.OperationProgress{Step: step, StepStartedAt: *eraseAt(10), Drives: drives}
	}
	return wipe
}

func activeAt(fence int64) *ops.ActiveOperation {
	return &ops.ActiveOperation{OperationReference: ops.OperationReference{Kind: "DeviceWipe", Name: "alloc-example-wipe-1"}, Fence: fence}
}

func TestEraseStepFollowsTheStepTable(t *testing.T) {
	for step, want := range map[string]string{
		ops.StepPoweringOff: "Preparing", ops.StepArmingBoot: "Preparing", ops.StepPoweringOn: "Preparing",
		ops.StepAwaitingInstaller: "StartingEraser", ops.StepInstallerRunning: "StartingEraser",
		ops.StepBMCErasing: "Erasing", ops.StepErasing: "Erasing",
		ops.StepVerifying: "Verifying", ops.StepCheckingEvidence: "Verifying",
		// A run resumed before any other step.
		ops.StepResuming: "Preparing",
		// Not a wipe step.
		ops.StepWritingImage: "",
	} {
		if got := EraseOf(eraseWipe(step), activeAt(2), false, false).Step; got != want {
			t.Errorf("%s: step = %q, want %q", step, got, want)
		}
	}
}

// A resumed run stays in its customer step, and an undo shows under the step
// that failed, whatever came before it.
func TestEraseStepOfAResumeOrAnUndoIsTheStepBefore(t *testing.T) {
	record := []ops.OperationStep{
		{Step: ops.StepPoweringOn, StartedAt: *eraseAt(1)},
		{Step: ops.StepErasing, StartedAt: *eraseAt(5)},
		{Step: ops.StepResuming, StartedAt: *eraseAt(7)},
		// A later step from a record that outlived a fence is ignored.
		{Step: ops.StepVerifying, StartedAt: *eraseAt(30)},
	}
	for _, step := range []string{ops.StepResuming, ops.StepUndoing} {
		wipe := eraseWipe(step)
		wipe.Status.Steps = record
		if got := EraseOf(wipe, activeAt(2), false, false).Step; got != "Erasing" {
			t.Errorf("%s: step = %q, want Erasing", step, got)
		}
	}
}

func TestEraseDrivesFollowTheDriveTable(t *testing.T) {
	wipe := eraseWipe(ops.StepErasing,
		ops.DriveProgress{Name: "disk-0", State: ops.DriveComplete, ErasedPercent: 100, VerifiedPercent: 100, StartedAt: eraseAt(2), CompletedAt: eraseAt(14)},
		ops.DriveProgress{Name: "disk-1", State: ops.DriveErasing, ErasedPercent: 42, StartedAt: eraseAt(2)},
		// Not planned: the coordinator drops it, and so does the Machine.
		ops.DriveProgress{Name: "disk-9", State: ops.DriveErasing, ErasedPercent: 5},
	)
	got := EraseOf(wipe, activeAt(2), false, false)
	forty := int32(42)
	want := map[string]fleetv1.DriveErase{
		"disk-0": {State: fleetv1.DriveErased, StartedAt: eraseAt(2), ErasedAt: eraseAt(14)},
		"disk-1": {State: fleetv1.DriveErasing, Percent: &forty, StartedAt: eraseAt(2)},
		// Not reported at this fence yet.
		"disk-2": {State: fleetv1.DriveErasePending},
	}
	if got.Keep || got.Step != "Erasing" || !equality.Semantic.DeepEqual(got.Drives, want) {
		t.Fatalf("erase = %+v, want drives %+v", got, want)
	}

	for name, test := range map[string]struct {
		drive ops.DriveProgress
		want  fleetv1.DriveErase
	}{
		"waiting":                      {ops.DriveProgress{State: ops.DriveWaiting}, fleetv1.DriveErase{State: fleetv1.DriveErasePending}},
		"erasing with no percentage":   {ops.DriveProgress{State: ops.DriveErasing, StartedAt: eraseAt(2)}, fleetv1.DriveErase{State: fleetv1.DriveErasing, StartedAt: eraseAt(2)}},
		"verifying shows no percent":   {ops.DriveProgress{State: ops.DriveVerifying, ErasedPercent: 100, VerifiedPercent: 40, StartedAt: eraseAt(2)}, fleetv1.DriveErase{State: fleetv1.DriveErasing, StartedAt: eraseAt(2)}},
		"an unknown state is pending":  {ops.DriveProgress{State: "Sideways", ErasedPercent: 10}, fleetv1.DriveErase{State: fleetv1.DriveErasePending}},
		"a complete drive is progress": {ops.DriveProgress{State: ops.DriveComplete, StartedAt: eraseAt(2), CompletedAt: eraseAt(3)}, fleetv1.DriveErase{State: fleetv1.DriveErased, StartedAt: eraseAt(2), ErasedAt: eraseAt(3)}},
	} {
		test.drive.Name = "disk-2"
		if got := EraseOf(eraseWipe(ops.StepErasing, test.drive), activeAt(2), false, false).Drives["disk-2"]; !equality.Semantic.DeepEqual(got, test.want) {
			t.Errorf("%s: erase = %+v, want %+v", name, got, test.want)
		}
	}
}

// Only the fence custody names counts: a new fence shows every drive Pending
// until its first report, and a fence custody ended keeps what was shown.
func TestEraseReadsOnlyTheFenceCustodyNames(t *testing.T) {
	wipe := eraseWipe(ops.StepErasing, ops.DriveProgress{Name: "disk-0", State: ops.DriveErasing, ErasedPercent: 42})
	pending := map[string]fleetv1.DriveErase{"disk-0": {State: "Pending"}, "disk-1": {State: "Pending"}, "disk-2": {State: "Pending"}}
	if got := EraseOf(wipe, activeAt(3), false, false); got.Keep || got.Step != "" || !equality.Semantic.DeepEqual(got.Drives, pending) {
		t.Fatalf("new fence: erase = %+v", got)
	}
	if got := EraseOf(wipe, nil, false, false); !got.Keep {
		t.Fatalf("an ended fence: erase = %+v, want it kept", got)
	}
	// Not admitted yet, or admitted with no report.
	unadmitted := eraseWipe("")
	unadmitted.Status.Phase, unadmitted.Status.Fence = ops.PhasePending, 0
	if got := EraseOf(unadmitted, nil, false, false); got.Keep || got.Step != "" || !equality.Semantic.DeepEqual(got.Drives, pending) {
		t.Fatalf("pending: erase = %+v", got)
	}
	if got := EraseOf(eraseWipe(""), activeAt(2), false, false); got.Keep || got.Step != "" || !equality.Semantic.DeepEqual(got.Drives, pending) {
		t.Fatalf("no report: erase = %+v", got)
	}
}

func TestEraseOfAnEndedWipe(t *testing.T) {
	ended := func(phase ops.Phase) *ops.DeviceWipe {
		wipe := eraseWipe("")
		wipe.Status.Phase, wipe.Status.FinishedAt = phase, eraseAt(40)
		return wipe
	}
	for _, phase := range []ops.Phase{ops.PhaseFailed, ops.PhaseCancelled} {
		if got := EraseOf(ended(phase), nil, false, false); got.Keep || got.Step != "" || len(got.Drives) != 0 || got.Erased {
			t.Errorf("%s: erase = %+v, want none", phase, got)
		}
	}
	if got := EraseOf(ended(ops.PhaseSucceeded), nil, false, false); !got.Keep {
		t.Errorf("succeeded, not yet checked: erase = %+v, want it kept", got)
	}
	if got := EraseOf(ended(ops.PhaseSucceeded), nil, false, true); got.Keep || got.Erased || len(got.Drives) != 0 {
		t.Errorf("succeeded, evidence refused: erase = %+v, want none", got)
	}
	if got := EraseOf(ended(ops.PhaseSucceeded), nil, true, false); !got.Erased || len(got.Planned) != 3 || !got.FinishedAt.Equal(eraseAt(40)) {
		t.Errorf("succeeded and checked: erase = %+v", got)
	}
}

func eraseStatus() *fleetv1.MachineStatus {
	return &fleetv1.MachineStatus{Storage: &fleetv1.MachineStorage{Drives: []fleetv1.MachineDrive{
		{Name: "disk-1", SizeBytes: 1 << 40, Type: fleetv1.DriveNVMe},
		{Name: "disk-0", SizeBytes: 1 << 40, Type: fleetv1.DriveNVMe, Boot: true},
		{Name: "disk-2", SizeBytes: 1 << 40, Type: fleetv1.DriveNVMe},
		// Listed on the Machine and not planned.
		{Name: "disk-3", SizeBytes: 1 << 40, Type: fleetv1.DriveNVMe},
	}}}
}

func TestApplyEraseWritesOnlyAChange(t *testing.T) {
	status := eraseStatus()
	running := EraseOf(eraseWipe(ops.StepErasing,
		ops.DriveProgress{Name: "disk-0", State: ops.DriveComplete, StartedAt: eraseAt(2), CompletedAt: eraseAt(14)},
		ops.DriveProgress{Name: "disk-1", State: ops.DriveErasing, ErasedPercent: 42, StartedAt: eraseAt(2)}), activeAt(2), false, false)
	if !running.Apply(status) {
		t.Fatal("the first erase changed nothing")
	}
	if status.Release == nil || status.Release.Erase == nil || status.Release.Erase.Step != "Erasing" {
		t.Fatalf("release = %+v", status.Release)
	}
	drives := status.Storage.Drives
	if drives[0].Erase.State != "Erasing" || *drives[0].Erase.Percent != 42 || drives[1].Erase.State != "Erased" || drives[2].Erase.State != "Pending" || drives[3].Erase != nil {
		t.Fatalf("drives = %+v", drives)
	}
	// The drive summary's own fields are untouched.
	if drives[1].Name != "disk-0" || !drives[1].Boot || drives[0].SizeBytes != 1<<40 || drives[0].Type != fleetv1.DriveNVMe {
		t.Fatalf("drives = %+v", drives)
	}
	// No serial number crosses to the Machine.
	if data, _ := json.Marshal(status); strings.Contains(string(data), "SYNTH-SERIAL") {
		t.Fatalf("status = %s", data)
	}
	// A restarted reconciler reads the same and writes nothing.
	if again := EraseOf(eraseWipe(ops.StepErasing,
		ops.DriveProgress{Name: "disk-0", State: ops.DriveComplete, StartedAt: eraseAt(2), CompletedAt: eraseAt(14)},
		ops.DriveProgress{Name: "disk-1", State: ops.DriveErasing, ErasedPercent: 42, StartedAt: eraseAt(2)}), activeAt(2), false, false); again.Apply(status) {
		t.Fatal("the same erase changed the status")
	}
	if (ReleaseErase{Keep: true}).Apply(status) || status.Release == nil || status.Storage.Drives[0].Erase == nil {
		t.Fatalf("a kept erase changed the status: %+v", status)
	}

	// The checked result marks every planned drive erased and keeps the
	// times the Machine showed; a drive that never read Erased takes the
	// wipe's finish.
	succeeded := eraseWipe("")
	succeeded.Status.Phase, succeeded.Status.FinishedAt = ops.PhaseSucceeded, eraseAt(40)
	if !EraseOf(succeeded, nil, true, false).Apply(status) {
		t.Fatal("the checked result changed nothing")
	}
	drives = status.Storage.Drives
	if status.Release != nil {
		t.Fatalf("release = %+v after the erase ended", status.Release)
	}
	for index, want := range []fleetv1.DriveErase{
		{State: "Erased", StartedAt: eraseAt(2), ErasedAt: eraseAt(40)},
		{State: "Erased", StartedAt: eraseAt(2), ErasedAt: eraseAt(14)},
		{State: "Erased", ErasedAt: eraseAt(40)},
	} {
		if !equality.Semantic.DeepEqual(*drives[index].Erase, want) {
			t.Errorf("%s: erase = %+v, want %+v", drives[index].Name, *drives[index].Erase, want)
		}
	}
	if drives[3].Erase != nil {
		t.Fatalf("an unplanned drive shows %+v", drives[3].Erase)
	}

	// A failed wipe removes every drive's erase.
	failed := eraseWipe("")
	failed.Status.Phase = ops.PhaseFailed
	if !EraseOf(failed, nil, false, true).Apply(status) {
		t.Fatal("a failed wipe changed nothing")
	}
	for _, drive := range status.Storage.Drives {
		if drive.Erase != nil {
			t.Fatalf("%s keeps %+v after a failed wipe", drive.Name, drive.Erase)
		}
	}

	// A Machine with no drive summary shows only the step.
	bare := &fleetv1.MachineStatus{}
	if !running.Apply(bare) || bare.Release == nil || bare.Storage != nil {
		t.Fatalf("status = %+v", bare)
	}
}

// A succeeded wipe reads Erased only when custody shows the Cleaning gate
// closed. Missing custody shows nothing, so the Machine keeps what it said.
func TestReleaseEraseNeedsCustodyToMarkTheDrivesErased(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{fleetv1.AddToScheme, ops.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	const namespace = "fleet-provider"
	wipe := eraseWipe("")
	wipe.Namespace, wipe.Status.Phase, wipe.Status.FinishedAt = namespace, ops.PhaseSucceeded, eraseAt(40)
	record := &fleetv1.MachineAllocation{ObjectMeta: metav1.ObjectMeta{Name: "alloc-example", Namespace: namespace},
		Spec:   fleetv1.MachineAllocationSpec{DeviceRef: fleetv1.AllocatedDeviceReference{Name: "server-example"}},
		Status: fleetv1.MachineAllocationStatus{Phase: fleetv1.AllocationReleasing, Wipe: &fleetv1.WipeReference{Name: wipe.Name, Step: 1}}}
	custody := &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Name: "server-example", Namespace: namespace},
		Spec: ops.DeviceCustodySpec{Holder: ops.Holder{Type: ops.HolderRelease, AllocationRef: &ops.LocalReference{Name: record.Name}, OpenGates: []ops.ReleaseGate{ops.GateQuota}}}}
	for name, test := range map[string]struct {
		objects []client.Object
		erased  bool
	}{
		"no custody":          {[]client.Object{wipe}, false},
		"the gate closed":     {[]client.Object{wipe, custody}, true},
		"custody returned it": {[]client.Object{wipe, &ops.DeviceCustody{ObjectMeta: custody.ObjectMeta, Spec: ops.DeviceCustodySpec{Holder: ops.Holder{Type: ops.HolderNone}}}}, true},
	} {
		api := fake.NewClientBuilder().WithScheme(scheme).WithObjects(test.objects...).Build()
		allocator := &Allocator{Provider: api, Releaser: api, Namespace: namespace}
		got, err := allocator.ReleaseErase(context.Background(), record)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got.Erased != test.erased || got.Keep == test.erased {
			t.Errorf("%s: erase = %+v, want erased %v", name, got, test.erased)
		}
	}
}
