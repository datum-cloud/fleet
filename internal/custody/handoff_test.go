package custody

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/cleaning"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// handoffWipe stores a wipe as the coordinator leaves one that succeeded at
// the fence, under the allocation's pinned policy and drive manifest, and
// returns the proof that names it. mutate changes the wipe before it is
// stored, to make one that proves nothing.
func (e *env) handoffWipe(device *inventory.Device, target *metal.MachineAllocationSpec, name string, fence int64, mutate func(*ops.DeviceWipe)) *metal.CleanHandoff {
	e.t.Helper()
	plan, err := cleaning.Plan(target.CleaningPolicy.Spec, target.Drives, cleaning.StorageOf(device), nil)
	if err != nil {
		e.t.Fatal(err)
	}
	var disks []string
	var erased []ops.DriveWipeEvidence
	for _, drive := range plan {
		disks = append(disks, drive.Name)
		erased = append(erased, erasedDrive(drive))
	}
	finished := metav1.NewTime(e.clock.Now())
	evidence := ops.WipeEvidence{Steps: []ops.StepEvidence{{Name: "overwrite", CompletedAt: finished}}, WipedDisks: disks, PolicyDigest: target.CleaningPolicy.Digest, Drives: erased}
	wipe := &ops.DeviceWipe{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: device.Namespace, Labels: map[string]string{ops.LabelDeviceUID: string(device.UID)}},
		Spec: ops.DeviceWipeSpec{OperationEnvelope: envelope(device, releaseUser, allocated("released-before-"+name)), Step: 1,
			Policy: target.CleaningPolicy.CleaningPolicyReference, Assurance: target.CleaningPolicy.Spec.Assurance, BootInterface: "primary", Drives: plan},
		Status: ops.OperationStatus{Admission: admitted(fence), Fence: fence, Phase: ops.PhaseSucceeded, FinishedAt: &finished,
			Evidence: &runtime.RawExtension{Raw: []byte(encode(e.t, evidence))}}}
	if mutate != nil {
		mutate(wipe)
	}
	if wipe.Status.InputDigest == "" {
		if wipe.Status.InputDigest, err = SpecDigest(wipe.Spec); err != nil {
			e.t.Fatal(err)
		}
	}
	status := wipe.Status
	e.create(wipe)
	wipe.Status = status
	if err := e.admin.Status().Update(e.ctx, wipe); err != nil {
		e.t.Fatal(err)
	}
	return &metal.CleanHandoff{Wipe: name, Fence: fence}
}

func erasedDrive(drive ops.PlannedDrive) ops.DriveWipeEvidence {
	return ops.DriveWipeEvidence{Name: drive.Name, SerialNumber: drive.SerialNumber, CapacityBytes: drive.CapacityBytes, Method: ops.MethodOverwrite, Verify: ops.VerifyFull,
		OverwrittenBytes: drive.CapacityBytes, VerifiedBytes: drive.CapacityBytes}
}

// unreadableWipes fails every list of wipes.
type unreadableWipes struct{ client.Reader }

func (r unreadableWipes) List(ctx context.Context, list client.ObjectList, options ...client.ListOption) error {
	if _, ok := list.(*ops.DeviceWipeList); ok {
		return errors.New("the API server is unavailable")
	}
	return r.Reader.List(ctx, list, options...)
}

// Custody reads the wipe a clean handoff names before it admits or
// dispatches an installation. A proof is admitted only when that wipe
// exists, succeeded for this Device incarnation at the named fence under
// the allocation's policy and drives, and no later wipe of the Device was
// admitted. The setting that admits an allocation with no proof changes
// none of this.
func TestCleanHandoffIsProvenByTheNamedWipe(t *testing.T) {
	e := startEnv(t)
	n := 3500
	fresh := func() *inventory.Device {
		n++
		return e.verified(fmt.Sprintf("server-example-%04d", n), uid(n), fmt.Sprintf("%064x", n))
	}
	const fence = 4
	for _, tt := range []struct {
		name string
		// proof returns the proof the allocation records.
		proof func(env *env, device *inventory.Device, target *metal.MachineAllocationSpec) *metal.CleanHandoff
		// want is part of the refusal, or empty for a proof that is
		// admitted.
		want string
	}{
		{"a succeeded wipe of this Device", func(env *env, device *inventory.Device, target *metal.MachineAllocationSpec) *metal.CleanHandoff {
			return env.handoffWipe(device, target, "wipe-proven", fence, nil)
		}, ""},
		{"an earlier wipe of this Device does not supersede it", func(env *env, device *inventory.Device, target *metal.MachineAllocationSpec) *metal.CleanHandoff {
			env.handoffWipe(device, target, "wipe-earlier", fence-1, nil)
			return env.handoffWipe(device, target, "wipe-latest", fence, nil)
		}, ""},
		{"a later wipe of another Device does not supersede it", func(env *env, device *inventory.Device, target *metal.MachineAllocationSpec) *metal.CleanHandoff {
			env.handoffWipe(fresh(), target, "wipe-of-a-neighbour", fence+1, nil)
			return env.handoffWipe(device, target, "wipe-of-this-device", fence, nil)
		}, ""},
		{"a wipe that does not exist", func(*env, *inventory.Device, *metal.MachineAllocationSpec) *metal.CleanHandoff {
			return &metal.CleanHandoff{Wipe: "wipe-forged", Fence: fence}
		}, "does not exist"},
		{"a wipe that failed", func(env *env, device *inventory.Device, target *metal.MachineAllocationSpec) *metal.CleanHandoff {
			return env.handoffWipe(device, target, "wipe-failed", fence, func(wipe *ops.DeviceWipe) { wipe.Status.Phase = ops.PhaseFailed })
		}, "did not succeed"},
		{"a wipe that is still running", func(env *env, device *inventory.Device, target *metal.MachineAllocationSpec) *metal.CleanHandoff {
			return env.handoffWipe(device, target, "wipe-running", fence, func(wipe *ops.DeviceWipe) {
				wipe.Status.Phase, wipe.Status.FinishedAt, wipe.Status.Evidence = ops.PhaseDispatched, nil, nil
			})
		}, "did not succeed"},
		{"a wipe that was never admitted", func(env *env, device *inventory.Device, target *metal.MachineAllocationSpec) *metal.CleanHandoff {
			return env.handoffWipe(device, target, "wipe-pending", fence, func(wipe *ops.DeviceWipe) { wipe.Status.Admission = nil })
		}, "not admitted at the fence"},
		{"a wipe of another Device", func(env *env, _ *inventory.Device, target *metal.MachineAllocationSpec) *metal.CleanHandoff {
			return env.handoffWipe(fresh(), target, "wipe-elsewhere", fence, nil)
		}, "another Device incarnation"},
		{"a wipe of an earlier incarnation of this Device", func(env *env, device *inventory.Device, target *metal.MachineAllocationSpec) *metal.CleanHandoff {
			return env.handoffWipe(device, target, "wipe-old-incarnation", fence, func(wipe *ops.DeviceWipe) { wipe.Labels[ops.LabelDeviceUID] = uid(9999) })
		}, "another Device incarnation"},
		{"a fence the wipe was not admitted at", func(env *env, device *inventory.Device, target *metal.MachineAllocationSpec) *metal.CleanHandoff {
			proof := env.handoffWipe(device, target, "wipe-other-fence", fence, nil)
			proof.Fence--
			return proof
		}, "not admitted at the fence"},
		{"a wipe changed after it was admitted", func(env *env, device *inventory.Device, target *metal.MachineAllocationSpec) *metal.CleanHandoff {
			return env.handoffWipe(device, target, "wipe-changed", fence, func(wipe *ops.DeviceWipe) { wipe.Status.InputDigest = imageDigest })
		}, "changed after it was admitted"},
		{"a wipe under another cleaning policy", func(env *env, device *inventory.Device, target *metal.MachineAllocationSpec) *metal.CleanHandoff {
			return env.handoffWipe(device, target, "wipe-other-policy", fence, func(wipe *ops.DeviceWipe) { wipe.Spec.Policy.Digest = imageDigest })
		}, "another cleaning policy"},
		{"a wipe whose plan skips a required check", func(env *env, device *inventory.Device, target *metal.MachineAllocationSpec) *metal.CleanHandoff {
			return env.handoffWipe(device, target, "wipe-other-plan", fence, func(wipe *ops.DeviceWipe) { wipe.Spec.Drives[0].Verify = nil })
		}, "does not cover the current drives"},
		{"a wipe with no evidence", func(env *env, device *inventory.Device, target *metal.MachineAllocationSpec) *metal.CleanHandoff {
			return env.handoffWipe(device, target, "wipe-no-evidence", fence, func(wipe *ops.DeviceWipe) { wipe.Status.Evidence = nil })
		}, "evidence is missing"},
		{"a wipe whose evidence leaves a drive out", func(env *env, device *inventory.Device, target *metal.MachineAllocationSpec) *metal.CleanHandoff {
			return env.handoffWipe(device, target, "wipe-short-evidence", fence, func(wipe *ops.DeviceWipe) {
				wipe.Status.Evidence = &runtime.RawExtension{Raw: []byte(encode(t, ops.WipeEvidence{Steps: []ops.StepEvidence{{Name: "overwrite", CompletedAt: metav1.Now()}}, PolicyDigest: target.CleaningPolicy.Digest}))}
			})
		}, "does not account for every drive"},
		{"a wipe whose evidence only repeats the plan's drive names", func(env *env, device *inventory.Device, target *metal.MachineAllocationSpec) *metal.CleanHandoff {
			return env.handoffWipe(device, target, "wipe-echoed-evidence", fence, func(wipe *ops.DeviceWipe) {
				var evidence ops.WipeEvidence
				if err := json.Unmarshal(wipe.Status.Evidence.Raw, &evidence); err != nil {
					t.Fatal(err)
				}
				evidence.Drives = nil
				wipe.Status.Evidence.Raw = []byte(encode(t, evidence))
			})
		}, "does not name every planned drive by its serial number"},
		{"a wipe a later wipe of this Device superseded", func(env *env, device *inventory.Device, target *metal.MachineAllocationSpec) *metal.CleanHandoff {
			proof := env.handoffWipe(device, target, "wipe-superseded", fence, nil)
			env.handoffWipe(device, target, "wipe-of-a-later-release", fence+2, nil)
			return proof
		}, "was admitted after it"},
		{"a wipe a later failed wipe of this Device superseded", func(env *env, device *inventory.Device, target *metal.MachineAllocationSpec) *metal.CleanHandoff {
			proof := env.handoffWipe(device, target, "wipe-before-a-failure", fence, nil)
			env.handoffWipe(device, target, "wipe-that-failed-later", fence+1, func(wipe *ops.DeviceWipe) { wipe.Status.Phase = ops.PhaseFailed })
			return proof
		}, "was admitted after it"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			env := e.sub(t)
			device := fresh()
			name := fmt.Sprintf("alloc-handoff-%d", n)
			spec := serviceInstallSpec(device)
			spec.OperationEnvelope = envelope(device, providerUser, allocated(name))
			spec.HTTPSInstall = &ops.HTTPSInstallInput{BootMACAddress: device.Spec.Interfaces[0].MACAddress}
			env.allocation(device, name, metal.AllocationActive, func(target *metal.MachineAllocationSpec) {
				target.HTTPSInstall, target.TargetDisks = spec.HTTPSInstall, spec.TargetDisks
				target.CleanHandoff = tt.proof(env, device, target)
			})
			operation := &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Name: InstallationName(name, uid(n)), Namespace: device.Namespace, Labels: map[string]string{ops.LabelInstallationUID: uid(n), ops.LabelDeviceUID: string(device.UID)}}, Spec: spec}
			// The setting is on for the dispatch gate and off for
			// admission: a recorded proof is checked either way.
			env.coord.Config.UnverifiedHandoff = true
			for gate, refusal := range map[string]*Refusal{
				"admission": checkAllocationHTTPSInstall(env.ctx, &Admission{Device: device, Reader: env.admin, Operation: operation}),
				"dispatch":  env.coord.CheckHTTPSInstallDispatch(env.ctx, device, operation),
			} {
				switch {
				case tt.want == "" && refusal != nil:
					t.Errorf("%s refused a proven handoff: %v", gate, refusal)
				case tt.want != "" && (refusal == nil || refusal.Reason != ReasonTargetDisks || refusal.Retry || !strings.Contains(refusal.Message, tt.want)):
					t.Errorf("%s refusal = %+v, want %s naming %q", gate, refusal, ReasonTargetDisks, tt.want)
				}
			}
		})
	}

	t.Run("wipes that cannot be read decide nothing", func(t *testing.T) {
		env := e.sub(t)
		device := fresh()
		name := "alloc-handoff-unread"
		spec := serviceInstallSpec(device)
		spec.OperationEnvelope = envelope(device, providerUser, allocated(name))
		spec.HTTPSInstall = &ops.HTTPSInstallInput{BootMACAddress: device.Spec.Interfaces[0].MACAddress}
		env.allocation(device, name, metal.AllocationActive, func(target *metal.MachineAllocationSpec) {
			target.HTTPSInstall, target.TargetDisks = spec.HTTPSInstall, spec.TargetDisks
			target.CleanHandoff = env.handoffWipe(device, target, "wipe-unread", fence, nil)
		})
		operation := &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Name: InstallationName(name, uid(n)), Namespace: device.Namespace, Labels: map[string]string{ops.LabelInstallationUID: uid(n), ops.LabelDeviceUID: string(device.UID)}}, Spec: spec}
		refusal := checkAllocationHTTPSInstall(env.ctx, &Admission{Device: device, Reader: unreadableWipes{env.admin}, Operation: operation})
		if refusal == nil || !refusal.Retry || refusal.Reason != ReasonTargetDisks {
			t.Fatalf("refusal = %+v, want an undecided check", refusal)
		}
	})
}

// TestAWipeProofEndsWhenAnotherHeldServerHadTheDrive binds a server on a
// wipe, and then discovery reads its drive in a server another allocation
// holds. No gate admits an installation on that proof, also once the drive is
// back.
func TestAWipeProofEndsWhenAnotherHeldServerHadTheDrive(t *testing.T) {
	e := startEnv(t)
	const fence = 4
	n := 3700
	for _, test := range []struct {
		name         string
		read         time.Duration
		held, back   bool
		serial, want string
	}{
		{"read there after the wipe", time.Minute, true, false, "", "was read in server"},
		{"read there after the wipe, and back since", time.Minute, true, true, "", "was read in server"},
		{"read there before the wipe", -time.Minute, true, false, "", ""},
		{"in a server nobody holds", time.Minute, false, false, "", ""},
		{"another drive", time.Minute, true, false, "EXAMPLE-ANOTHER", ""},
	} {
		t.Run(test.name, func(t *testing.T) {
			env := e.sub(t)
			n += 2
			device := env.verified(fmt.Sprintf("server-example-%04d", n), uid(n), fmt.Sprintf("%064x", n))
			other := env.verified(fmt.Sprintf("server-example-%04d", n+1), uid(n+1), fmt.Sprintf("%064x", n+1))
			name := fmt.Sprintf("alloc-moved-%d", n)
			spec := serviceInstallSpec(device)
			spec.OperationEnvelope = envelope(device, providerUser, allocated(name))
			spec.HTTPSInstall = &ops.HTTPSInstallInput{BootMACAddress: device.Spec.Interfaces[0].MACAddress}
			proof := &metal.CleanHandoff{}
			env.allocation(device, name, metal.AllocationActive, func(target *metal.MachineAllocationSpec) {
				target.HTTPSInstall, target.TargetDisks = spec.HTTPSInstall, spec.TargetDisks
				proof = env.handoffWipe(device, target, "wipe-"+name, fence, nil)
				target.CleanHandoff = proof
			})
			wipe := &ops.DeviceWipe{}
			if err := env.admin.Get(env.ctx, client.ObjectKey{Namespace: device.Namespace, Name: proof.Wipe}, wipe); err != nil {
				t.Fatal(err)
			}
			state := env.custody(device.Name)
			state.Spec.Fence = fence
			state.Spec.LastResult = &ops.OperationResult{OperationReference: ops.OperationReference{Kind: "DeviceWipe", Name: wipe.Name}, Fence: fence, Phase: ops.PhaseSucceeded, FinishedAt: *wipe.Status.FinishedAt, Evidence: wipe.Status.Evidence}
			if err := env.admin.Update(env.ctx, state); err != nil {
				t.Fatal(err)
			}
			if test.held {
				if err := env.coord.Claim(env.ctx, other.Name, other.UID, "alloc-other-"+name); err != nil {
					t.Fatal(err)
				}
			}
			read := func(serial string, at time.Time) {
				t.Helper()
				if err := env.admin.Get(env.ctx, client.ObjectKeyFromObject(other), other); err != nil {
					t.Fatal(err)
				}
				other.Status.Discovery.Inventory.Systems[0].Storage.Drives[0].SerialNumber = serial
				other.Status.Discovery.Inventory.ObservedAt = metav1.NewTime(at)
				if err := env.admin.Status().Update(env.ctx, other); err != nil {
					t.Fatal(err)
				}
			}
			serial := test.serial
			if serial == "" {
				serial = strings.ToUpper(cleaning.StorageOf(device).Drives[0].SerialNumber)
			}
			seen := wipe.Status.FinishedAt.Add(test.read)
			read(serial, seen)
			if test.back {
				var devices inventory.DeviceList
				var custodies ops.DeviceCustodyList
				if err := errors.Join(env.admin.List(env.ctx, &devices, client.InNamespace(device.Namespace)), env.admin.List(env.ctx, &custodies, client.InNamespace(device.Namespace))); err != nil {
					t.Fatal(err)
				}
				if err := env.coord.VoidMovedProofs(env.ctx, devices.Items, custodies.Items); err != nil {
					t.Fatal(err)
				}
				read("EXAMPLE-ITS-OWN", seen.Add(time.Hour))
				env.settle(device.Name)
			}
			operation := &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Name: InstallationName(name, uid(n)), Namespace: device.Namespace, Labels: map[string]string{ops.LabelInstallationUID: uid(n), ops.LabelDeviceUID: string(device.UID)}}, Spec: spec}
			for gate, refusal := range map[string]*Refusal{
				"admission": checkAllocationHTTPSInstall(env.ctx, &Admission{Device: device, Reader: env.admin, Operation: operation}),
				"dispatch":  env.coord.CheckHTTPSInstallDispatch(env.ctx, device, operation),
			} {
				if (refusal == nil) != (test.want == "") || (refusal != nil && (refusal.Retry || !strings.Contains(refusal.Message, test.want))) {
					t.Errorf("%s refusal = %+v, want %q", gate, refusal, test.want)
				}
			}
			err := env.coord.ClaimAfterWipe(env.ctx, device.Name, device.UID, name, proof.Wipe, fence)
			if test.want == "" && err != nil || test.want != "" && !errors.Is(err, ErrUnavailable) {
				t.Errorf("claim on the proof = %v", err)
			}
		})
	}
}
