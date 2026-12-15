package staging

import (
	"strings"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/cleaning"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/manager"
)

// TestAnInstallationAskedForBeforeAnAdoptedBindNeverRuns creates a Machine
// and an Installation that names it, in that order, and only then lets the
// Machine bind an adopted server whose install target staff declared. The
// Installation was asked for without knowing the server would be one that
// runs a workload, so Fleet refuses it for good and creates no operation. An
// Installation created after the bind installs on the declared disk.
func TestAnInstallationAskedForBeforeAnAdoptedBindNeverRuns(t *testing.T) {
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
	source := &fleetv1.MachineImage{ObjectMeta: metav1.ObjectMeta{Name: imageName, Namespace: providerNamespace}, Spec: fleetv1.MachineImageSpec{
		Availability: fleetv1.ImageAvailable,
		Definition: &fleetv1.ImageDefinition{Family: "example-linux", Version: "1.2", Architecture: "amd64", FirmwareModes: []string{fleetv1.FirmwareUEFI}, Digest: imageDigest,
			HTTPSInstall: &fleetv1.HTTPSInstallArtifacts{OSReference: "https://images.example/os.raw@sha256:" + strings.Repeat("b", 64)}},
	}}
	i.create(source)
	if err := i.handler.Images.Publish(i.ctx, i.admin, manager.ProjectConsumer(consumerProject, i.public), "default", imageName); err != nil {
		t.Fatal(err)
	}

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
	// The refusal is final: another event changes nothing.
	i.reconcile(early)
	if created := i.operations(); len(created) != 0 {
		t.Fatalf("created %d operations", len(created))
	}

	// A new Installation, created after the bind, installs on the declared disk.
	late := i.ask(machine, imageName, "")
	i.reconcile(late)
	assertInstallation(t, i.current(late), InstallationInstalling, "InstallationAdmitted", "AwaitingAdmission", metav1.ConditionTrue)
	if created := i.operations(); len(created) != 1 || len(created[0].Spec.TargetDisks) != 1 {
		t.Fatalf("operations = %+v", created)
	}
}
