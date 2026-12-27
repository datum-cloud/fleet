package staging

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"testing"

	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/cleaning"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/manager"
)

// adoptedInstaller adopts one server whose install target staff declared,
// for the default consumer project, and publishes an HTTPS image to it.
func adoptedInstaller(t *testing.T) (*stack, *installer) {
	t.Helper()
	s := startStack(t)
	s.dedicatedOffering()
	device := s.server(1)
	storage := cleaning.StorageOf(device)
	storage.Drives[0].CapacityBytes = httpsboot.DefaultMinDiskBytes
	if err := s.admin.Status().Update(s.ctx, device); err != nil {
		t.Fatal(err)
	}
	capacity := s.capacity(device.Name)
	capacity.Spec.HTTPSInstall = &fleetv1.HTTPSInstallTarget{BootInterface: device.Spec.Interfaces[0].Name, TargetDiskSerial: storage.Drives[0].SerialNumber}
	if err := s.admin.Update(s.ctx, capacity); err != nil {
		t.Fatal(err)
	}
	s.adopt(device.Name, consumerProject.RouteName)
	s.allocator.PhysicalHTTPS = true
	i := s.installer()
	i.publishHTTPSImage(imageName)
	return s, i
}

// TestAnInstallationAskedForBeforeAnAdoptedBindNeverRuns creates a Machine
// and an Installation that names it, in that order, and only then lets the
// Machine bind an adopted server whose install target staff declared. The
// Installation was asked for without knowing the server would be one that
// runs a workload, so Fleet refuses it for good and creates no operation. An
// Installation created after the bind installs on the declared disk.
func TestAnInstallationAskedForBeforeAnAdoptedBindNeverRuns(t *testing.T) {
	s, i := adoptedInstaller(t)
	machine := dedicatedClaim("adopted")
	s.createIn(i.public, machine)
	early := i.ask(machine, imageName, "")
	i.reconcile(early)
	assertInstallation(t, i.current(early), InstallationPending, "MachineNotBound", "MachineNotBound", metav1.ConditionUnknown)

	drive(t, s.ctx, i.handlerFor(i.public, consumerProject), consumerProject, machine, 2)
	i.reconcile(early)
	assertInstallation(t, i.current(early), InstallationFailed, "CreatedBeforeAdoption", "CreatedBeforeAdoption", metav1.ConditionFalse)
	if created := i.operations(); len(created) != 0 {
		t.Fatalf("an Installation asked for before the bind created %d operations", len(created))
	}
	i.says(early, "whose expectedPredecessor type is ExistingWorkload")
	// The refusal is final: another event changes nothing.
	i.reconcile(early)
	if created := i.operations(); len(created) != 0 {
		t.Fatalf("created %d operations", len(created))
	}

	// A new Installation, created after the bind, installs on the declared disk.
	late := i.askOverWorkload(machine)
	i.reconcile(late)
	assertInstallation(t, i.current(late), InstallationInstalling, "InstallationAdmitted", "AwaitingAdmission", metav1.ConditionTrue)
	if created := i.operations(); len(created) != 1 || len(created[0].Spec.TargetDisks) != 1 {
		t.Fatalf("operations = %+v", created)
	}
}

// askOverWorkload creates an Installation that says it may erase a workload
// Fleet did not install.
func (i *installer) askOverWorkload(machine *fleetv1.Machine) *fleetv1.Installation {
	i.t.Helper()
	i.n++
	installation := &fleetv1.Installation{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: fmt.Sprintf("install-%d", i.n)}, Spec: fleetv1.InstallationSpec{
		MachineRef: fleetv1.MachineReference{Name: machine.Name}, ImageRef: fleetv1.LocalReference{Name: imageName}, ExpectedPredecessor: fleetv1.InstallationPredecessor{Type: fleetv1.PredecessorExistingWorkload}}}
	if err := i.public.Create(i.ctx, installation); err != nil {
		i.t.Fatal(err)
	}
	return installation
}

// TestAnInstallationOverAWorkloadSaysSo asks for installs on an adopted
// Machine. One that does not mention the workload is refused with no operation
// and the disk unchanged. One that does installs. When it fails after it may
// have written the disk, no message tells the customer to ask with None.
func TestAnInstallationOverAWorkloadSaysSo(t *testing.T) {
	s, i := adoptedInstaller(t)
	machine := dedicatedClaim("adopted")
	s.createIn(i.public, machine)
	drive(t, s.ctx, i.handlerFor(i.public, consumerProject), consumerProject, machine, 2)

	silent := i.ask(machine, imageName, "")
	i.refusedFor(silent, ReasonWorkloadNotAcknowledged)
	if ready := apiMeta.FindStatusCondition(i.current(silent).Status.Conditions, "Ready"); ready.Message != "This Machine's server already ran a workload that Fleet did not install, and an install would erase what is on its install disk. This Installation does not say that is intended, so nothing was installed. To replace the workload, create a new Installation, with a new name, whose expectedPredecessor type is ExistingWorkload. With datumctl metal, update it to its latest version, then run install with --replace-workload." {
		t.Fatalf("message = %q", ready.Message)
	}
	if disk := i.current(silent).Status.Disk; disk != fleetv1.DiskUnchanged {
		t.Fatalf("disk = %q", disk)
	}
	if created := i.operations(); len(created) != 0 {
		t.Fatalf("a refused Installation created %d operations", len(created))
	}

	over := i.askOverWorkload(machine)
	i.reconcile(over)
	assertInstallation(t, i.current(over), InstallationInstalling, "InstallationAdmitted", "AwaitingAdmission", metav1.ConditionTrue)

	// One that names an installation the Machine does not have.
	wrong := i.ask(machine, imageName, "absent")
	i.refusedFor(wrong, "PredecessorMismatch")
	i.says(wrong, "whose expectedPredecessor type is ExistingWorkload")

	// Two that waited for the first, which then failed at an unknown point.
	waiting := i.askOverWorkload(machine)
	i.waitsFor(waiting, "InstallationInProgress")
	operation := i.operationFor(machine, over)
	finished := metav1.Now()
	operation.Status = ops.OperationStatus{Phase: ops.PhaseFailed, Reason: custody.ReasonDeadlineExceeded, AdmittedAt: &finished, FinishedAt: &finished}
	if err := i.admin.Status().Update(i.ctx, operation); err != nil {
		t.Fatal(err)
	}
	i.refusedFor(waiting, custody.ReasonPredecessorUnknown)
	i.says(waiting, "whose expectedPredecessor type is ExistingWorkload")
}

// TestAnInstallNotAdmittedYetEndsOnceItsDeviceLeavesService is how staff stop
// an install that has a DeviceInstallation and that custody has not admitted:
// they move the Device to Decommissioning. It ends without having run, and
// stays ended when the Device is Active again.
func TestAnInstallNotAdmittedYetEndsOnceItsDeviceLeavesService(t *testing.T) {
	s, i := adoptedInstaller(t)
	machine := dedicatedClaim("adopted")
	s.createIn(i.public, machine)
	drive(t, s.ctx, i.handlerFor(i.public, consumerProject), consumerProject, machine, 2)
	over := i.askOverWorkload(machine)
	i.reconcile(over)
	assertInstallation(t, i.current(over), InstallationInstalling, "InstallationAdmitted", "AwaitingAdmission", metav1.ConditionTrue)

	move := func(lifecycle inventory.DeviceLifecycle) {
		device := &inventory.Device{}
		if err := i.admin.Get(i.ctx, client.ObjectKey{Namespace: i.allocator.Namespace, Name: i.allocationOf(machine).Spec.DeviceRef.Name}, device); err != nil {
			t.Fatal(err)
		}
		device.Spec.Lifecycle = lifecycle
		if err := i.admin.Update(i.ctx, device); err != nil {
			t.Fatal(err)
		}
	}
	move(inventory.DeviceDecommissioning)
	i.finish(over, InstallationFailed)
	if operation := i.operationFor(machine, over); operation.Status.Reason != custody.ReasonDeviceNotActive || operation.Status.Admission != nil {
		t.Fatalf("operation = %+v", operation.Status)
	}
	if disk := i.current(over).Status.Disk; disk != fleetv1.DiskUnchanged {
		t.Fatalf("disk = %q", disk)
	}
	move(inventory.DeviceActive)
	for range 3 {
		if err := s.loop.Pass(s.ctx); err != nil {
			t.Logf("pass: %v", err)
		}
	}
	if operation := i.operationFor(machine, over); operation.Status.Phase != ops.PhaseFailed || operation.Status.Admission != nil {
		t.Fatalf("operation = %+v", operation.Status)
	}
}

// racingProvider is the allocator's provider client. Just before it creates
// a MachineAllocation, it runs during once, as an Installation created
// between the handler's list and the allocation's create would. While lose
// is set, every status patch of a MachineAllocation fails, as a write lost
// with a manager that stopped would.
type racingProvider struct {
	client.Client
	during func()
	lose   *bool
}

var errLostWrite = errors.New("the status write was lost")

func (c *racingProvider) Create(ctx context.Context, object client.Object, opts ...client.CreateOption) error {
	if _, ok := object.(*fleetv1.MachineAllocation); ok && c.during != nil {
		during := c.during
		c.during = nil
		during()
	}
	return c.Client.Create(ctx, object, opts...)
}

func (c *racingProvider) Status() client.SubResourceWriter {
	return racingStatus{SubResourceWriter: c.Client.Status(), lose: c.lose}
}

type racingStatus struct {
	client.SubResourceWriter
	lose *bool
}

func (w racingStatus) Patch(ctx context.Context, object client.Object, patch client.Patch, opts ...client.SubResourcePatchOption) error {
	if _, ok := object.(*fleetv1.MachineAllocation); ok && *w.lose {
		return errLostWrite
	}
	return w.SubResourceWriter.Patch(ctx, object, patch, opts...)
}

// allocationOf reads the Machine's allocation.
func (i *installer) allocationOf(machine *fleetv1.Machine) *fleetv1.MachineAllocation {
	i.t.Helper()
	held, err := i.allocator.Get(i.ctx, machineIdentity(consumerProject, i.getIn(i.public, machine)))
	if err != nil || held == nil {
		i.t.Fatalf("the Machine's allocation = %v, %v", held, err)
	}
	return held
}

// TestAnInstallationCreatedAsAnAdoptedMachineBindsNeverRuns creates an
// Installation after the Machine's handler listed the Machine's
// Installations for the bind and before it created the allocation, so the
// allocation's spec does not name it. The handler lists them again once the
// allocation exists, and the Installation is refused with no operation. An
// Installation created after that list installs.
func TestAnInstallationCreatedAsAnAdoptedMachineBindsNeverRuns(t *testing.T) {
	s, i := adoptedInstaller(t)
	machine := dedicatedClaim("adopted")
	s.createIn(i.public, machine)
	var racer *fleetv1.Installation
	lose := false
	s.allocator.Provider = &racingProvider{Client: s.admin, lose: &lose, during: func() { racer = i.ask(machine, imageName, "") }}

	drive(t, s.ctx, i.handlerFor(i.public, consumerProject), consumerProject, machine, 2)
	if racer == nil {
		t.Fatal("no allocation was created")
	}
	held := i.allocationOf(machine)
	if at := held.Spec.InstallationsAtBind; at == nil || slices.Contains(*at, racer.Name) {
		t.Fatalf("the Installation did not race the bind: the spec records %v", at)
	}
	if seen := held.Status.InstallationsSeenAfterBind; seen == nil || !slices.Equal(*seen, []string{racer.Name}) {
		t.Fatalf("the Installations seen after the bind = %v", seen)
	}
	i.reconcile(racer)
	assertInstallation(t, i.current(racer), InstallationFailed, "CreatedBeforeAdoption", "CreatedBeforeAdoption", metav1.ConditionFalse)
	if created := i.operations(); len(created) != 0 {
		t.Fatalf("an Installation created as the Machine was bound created %d operations", len(created))
	}

	late := i.askOverWorkload(machine)
	i.reconcile(late)
	assertInstallation(t, i.current(late), InstallationInstalling, "InstallationAdmitted", "AwaitingAdmission", metav1.ConditionTrue)
	if created := i.operations(); len(created) != 1 {
		t.Fatalf("operations = %+v", created)
	}
}

// TestAnAdoptedMachineWhoseRecordWasLostWaits creates an Installation in the
// same window, and then loses the status write of the list taken after the
// bind, as a manager that stopped there would. The allocation exists and is
// Active, but records no list taken after it. The Installation waits, with
// no operation, while the write keeps failing; once a write succeeds, the
// list names it and it is refused.
func TestAnAdoptedMachineWhoseRecordWasLostWaits(t *testing.T) {
	s, i := adoptedInstaller(t)
	machine := dedicatedClaim("adopted")
	s.createIn(i.public, machine)
	var racer *fleetv1.Installation
	lose := true
	s.allocator.Provider = &racingProvider{Client: s.admin, lose: &lose, during: func() { racer = i.ask(machine, imageName, "") }}

	handler := i.handlerFor(i.public, consumerProject)
	for range 2 {
		out := handler.ReconcileEvent(s.ctx, projectRequest(consumerProject, machine))
		if out.RetryError != nil && !errors.Is(out.RetryError, errLostWrite) {
			t.Fatal(out.RetryError)
		}
	}
	if racer == nil {
		t.Fatal("no allocation was created")
	}
	held := i.allocationOf(machine)
	if held.Status.Phase != fleetv1.AllocationActive || held.Status.InstallationsSeenAfterBind != nil {
		t.Fatalf("the allocation = %s, seen after the bind %v", held.Status.Phase, held.Status.InstallationsSeenAfterBind)
	}

	// The manager restarted: the Installation's event comes first.
	request := manager.ProjectRequest{AuthorityID: consumerProject.AuthorityID, ProjectUID: consumerProject.UID, Namespace: racer.Namespace, Name: racer.Name, UID: racer.UID}
	for range 2 {
		if out := i.handler.ReconcileEvent(i.ctx, request); !errors.Is(out.RetryError, errLostWrite) {
			t.Fatalf("an Installation with no record = %v, want %v", out.RetryError, errLostWrite)
		}
	}
	if created := i.operations(); len(created) != 0 {
		t.Fatalf("an Installation with no record created %d operations", len(created))
	}
	if phase := i.current(racer).Status.Phase; phase == InstallationInstalling || phase == InstallationReady {
		t.Fatalf("an Installation with no record is %s", phase)
	}

	lose = false
	i.reconcile(racer)
	assertInstallation(t, i.current(racer), InstallationFailed, "CreatedBeforeAdoption", "CreatedBeforeAdoption", metav1.ConditionFalse)
	if created := i.operations(); len(created) != 0 {
		t.Fatalf("created %d operations", len(created))
	}
}
