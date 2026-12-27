package capacity

import (
	"context"
	"errors"
	"testing"
	"time"

	"go.datum.net/fleet/internal/custody"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

// TestWhoNeedsAWipe: only capacity with an install target, where the manager
// serves physical customers, is given to nobody but customers who install. Any
// other used server can still be bound, so it must not read unavailable. An
// allocation that has not ended always counts, and one that is over does not.
func TestWhoNeedsAWipe(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{inventory.AddToScheme, ops.AddToScheme, metal.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server", Namespace: "default", UID: "device-one"}}
	device.Spec.Identity = inventory.DeviceIdentity{Model: "example", Serial: "SERIAL-1", SystemUUID: "00000000-0000-4000-8000-000000000001"}
	allocation := func(name, phase string) *metal.MachineAllocation {
		a := &metal.MachineAllocation{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", Labels: map[string]string{metal.LabelDeviceUID: string(device.UID)}}}
		a.Spec.DeviceRef.Name, a.Status.Phase = device.Name, phase
		return a
	}
	for name, test := range map[string]struct {
		physical, target, want bool
	}{
		"physical, with a target":         {true, true, true},
		"physical, bound allocation-only": {true, false, false},
		"synthetic":                       {false, true, false},
	} {
		capacity := &metal.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Name: "capacity", Namespace: "default"}}
		capacity.Spec.DeviceClaimRef.Name, capacity.Spec.DeviceRef = "slot", &metal.LocalReference{Name: device.Name}
		if test.target {
			capacity.Spec.HTTPSInstall = &metal.HTTPSInstallTarget{BootInterface: "boot", TargetDiskSerial: "DRIVE-1"}
		}
		reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(device, allocation("alloc-active", metal.AllocationActive), allocation("alloc-a-released", metal.AllocationReleased)).Build()
		in, err := (&Projector{Reader: reader, Namespace: "default", PhysicalHTTPS: test.physical}).inputs(context.Background(), capacity)
		if err != nil || in.InstallsNeedWipe != test.want || in.Occupant != "alloc-active" {
			t.Errorf("%s: needs a wipe %v, occupant %q, %v", name, in.InstallsNeedWipe, in.Occupant, err)
		}
	}
}

// wipes serves every Device from one site that reports what it erases:
// NVMe drives when runs is set, nothing otherwise.
type wipes struct {
	custody.Sites
	runs bool
	err  error
}

func (w wipes) Serving(*inventory.Device) []string { return []string{"site-a"} }
func (w wipes) ReleaseWipe(context.Context, string, *inventory.Device) (custody.WipeCapability, error) {
	if !w.runs {
		return custody.WipeCapability{}, w.err
	}
	return custody.WipeCapability{Protocols: []ops.DriveProtocol{ops.ProtocolNVMe}, Methods: []ops.CleaningMethod{ops.MethodOverwrite}, MaxDrives: 16}, w.err
}

// TestWhoseReleaseNeedsAWipeTheSiteRuns: capacity whose release wipes the
// server reads unavailable while its site does not run release wipes. An
// allocation-only server's release wipes nothing, and an adopted one's
// always does.
func TestWhoseReleaseNeedsAWipeTheSiteRuns(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{inventory.AddToScheme, ops.AddToScheme, metal.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server", Namespace: "default", UID: "device-one"}}
	device.Spec.Identity = inventory.DeviceIdentity{Model: "example", Serial: "SERIAL-1", SystemUUID: "00000000-0000-4000-8000-000000000001"}
	for name, test := range map[string]struct {
		physical, target, adopted, listed, runs, want bool
	}{
		"physical, with a target, at a site that wipes":         {physical: true, target: true, runs: true},
		"physical, with a target, at a site that does not wipe": {physical: true, target: true, want: true},
		"physical, bound allocation-only":                       {physical: true},
		"physical, adopted without a target":                    {physical: true, adopted: true, want: true},
		"synthetic, enrolled":                                   {want: true},
		"synthetic, listed allocation-only":                     {listed: true},
	} {
		capacity := &metal.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Name: "capacity", Namespace: "default"}}
		capacity.Spec.DeviceClaimRef.Name, capacity.Spec.DeviceRef = "slot", &metal.LocalReference{Name: device.Name}
		if test.target {
			capacity.Spec.HTTPSInstall = &metal.HTTPSInstallTarget{BootInterface: "boot", TargetDiskSerial: "DRIVE-1"}
		}
		if test.adopted {
			capacity.Spec.Adoption = &metal.MachineAdoption{}
		}
		reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(device).Build()
		projector := &Projector{Reader: reader, Namespace: "default", PhysicalHTTPS: test.physical, Sites: wipes{runs: test.runs},
			AllocationOnly: func(string) bool { return test.listed }}
		in, err := projector.inputs(context.Background(), capacity)
		if err != nil || in.NoReleaseWipe != test.want {
			t.Errorf("%s: no release wipe %v, %v", name, in.NoReleaseWipe, err)
		}
	}
	// A site that cannot be asked leaves the answer unknown, not an error
	// that keeps the last status. One that has not reported does not wipe.
	reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(device).Build()
	capacity := &metal.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Name: "capacity", Namespace: "default"}}
	capacity.Spec.DeviceClaimRef.Name, capacity.Spec.DeviceRef = "slot", &metal.LocalReference{Name: device.Name}
	in, err := (&Projector{Reader: reader, Namespace: "default", Sites: wipes{err: errors.New("unreachable")}}).inputs(context.Background(), capacity)
	if err != nil || !in.ReleaseWipeUnknown || in.NoReleaseWipe {
		t.Fatalf("an unreadable site: unknown %v, no release wipe %v, %v", in.ReleaseWipeUnknown, in.NoReleaseWipe, err)
	}
	in, err = (&Projector{Reader: reader, Namespace: "default", Sites: wipes{err: custody.ErrReleaseWipeNotReported}}).inputs(context.Background(), capacity)
	if err != nil || in.ReleaseWipeUnknown || !in.NoReleaseWipe {
		t.Fatalf("a site that has not reported: unknown %v, no release wipe %v, %v", in.ReleaseWipeUnknown, in.NoReleaseWipe, err)
	}
}

// TestAServerWhoseDrivesItsSiteCannotEraseIsUnavailable: a site that erases
// only NVMe drives leaves a server with a SATA drive unavailable, naming the
// drive, and one with only NVMe drives available.
func TestAServerWhoseDrivesItsSiteCannotEraseIsUnavailable(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{inventory.AddToScheme, ops.AddToScheme, metal.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	rule := func(name string, protocol ops.DriveProtocol) ops.CleaningRule {
		return ops.CleaningRule{Name: name, Match: ops.DriveMatch{Protocol: protocol, MediaType: ops.MediaSSD}, Methods: []ops.CleaningMethod{ops.MethodOverwrite},
			Verify: ops.VerifySpec{Mode: ops.VerifyFull}, TimePerTiB: metav1.Duration{Duration: time.Hour}}
	}
	policy := &ops.CleaningPolicy{ObjectMeta: metav1.ObjectMeta{Name: "example-cleaning", Namespace: "default"},
		Spec: ops.CleaningPolicySpec{Assurance: ops.AssuranceClear, Rules: []ops.CleaningRule{rule("nvme", ops.ProtocolNVMe), rule("sata", ops.ProtocolSATA)}}}
	drive := func(serial, protocol string) inventory.ObservedDrive {
		return inventory.ObservedDrive{ID: serial, SerialNumber: serial, Model: "example", Firmware: "1", Protocol: protocol, MediaType: "SSD", CapacityBytes: 1 << 30}
	}
	for name, test := range map[string]struct {
		drives []inventory.ObservedDrive
		want   string
	}{
		"only NVMe drives": {[]inventory.ObservedDrive{drive("NVME-0", "NVMe")}, ""},
		"a SATA drive":     {[]inventory.ObservedDrive{drive("NVME-0", "NVMe"), drive("SATA-0", "SATA")}, "drive disk-1 (serial SATA-0) is SATA, and the site erases only NVMe drives"},
		"no storage read":  {nil, ""},
	} {
		device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server", Namespace: "default", UID: "device-one"}}
		device.Spec.Identity = inventory.DeviceIdentity{Model: "example", Serial: "SERIAL-1", SystemUUID: "00000000-0000-4000-8000-000000000001"}
		if test.drives != nil {
			device.Status.Discovery = &inventory.DeviceDiscovery{Inventory: &inventory.ObservedInventory{Systems: []inventory.ObservedSystem{{
				UUID: device.Spec.Identity.SystemUUID, Storage: &inventory.ObservedStorage{Drives: test.drives}}}}}
		}
		capacity := &metal.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Name: "capacity", Namespace: "default"}}
		capacity.Spec.DeviceClaimRef.Name, capacity.Spec.DeviceRef = "slot", &metal.LocalReference{Name: device.Name}
		capacity.Spec.CleaningPolicyRef.Name = policy.Name
		reader := fake.NewClientBuilder().WithScheme(scheme).WithObjects(device, policy).Build()
		in, err := (&Projector{Reader: reader, Namespace: "default", Sites: wipes{runs: true}}).inputs(context.Background(), capacity)
		if err != nil || in.DrivesNotErasable != test.want || in.NoReleaseWipe || in.ReleaseWipeUnknown {
			t.Errorf("%s: %q, no release wipe %v, unknown %v, %v", name, in.DrivesNotErasable, in.NoReleaseWipe, in.ReleaseWipeUnknown, err)
		}
	}
}
