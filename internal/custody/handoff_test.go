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
// returns the proof that names it. Custody records the wipe, as a claim on it
// leaves it. mutate changes the wipe before it is stored, to make one that
// proves nothing.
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
	custody := e.custody(device.Name)
	custody.Spec.WipeProof = wipeProof(name, fence, wipe.Status.Evidence, finished)
	if err := e.admin.Update(e.ctx, custody); err != nil {
		e.t.Fatal(err)
	}
	return &metal.CleanHandoff{Wipe: name, Fence: fence}
}

func erasedDrive(drive ops.PlannedDrive) ops.DriveWipeEvidence {
	return ops.DriveWipeEvidence{Name: drive.Name, SerialNumber: drive.SerialNumber, CapacityBytes: drive.CapacityBytes, Method: ops.MethodOverwrite, Verify: ops.VerifyFull,
		OverwrittenBytes: drive.CapacityBytes, VerifiedBytes: drive.CapacityBytes}
}

// unreadableWipes fails every list of wipes.
type unreadableWipes struct {
	client.Reader
	cause string
}

func (r unreadableWipes) List(ctx context.Context, list client.ObjectList, options ...client.ListOption) error {
	if _, ok := list.(*ops.DeviceWipeList); ok {
		return errors.New("the API server is unavailable" + r.cause)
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
		{"a succeeded wipe that says what it did with boot entries", func(env *env, device *inventory.Device, target *metal.MachineAllocationSpec) *metal.CleanHandoff {
			return env.handoffWipe(device, target, "wipe-boot-entries", fence, func(wipe *ops.DeviceWipe) {
				var evidence ops.WipeEvidence
				if err := json.Unmarshal(wipe.Status.Evidence.Raw, &evidence); err != nil {
					env.t.Fatal(err)
				}
				evidence.BootEntries = &ops.BootEntriesEvidence{Outcome: "Incomplete", Left: []ops.BootEntryEvidence{{Number: "0004", Label: "Fleet Talos"}}}
				wipe.Status.Evidence.Raw = []byte(encode(env.t, evidence))
			})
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
				case tt.want != "" && (refusal == nil || refusal.Reason != ReasonTargetDisks || refusal.Retry || !strings.Contains(refusal.Detail, tt.want)):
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
		refusal := checkAllocationHTTPSInstall(env.ctx, &Admission{Device: device, Reader: unreadableWipes{Reader: env.admin}, Operation: operation})
		if refusal == nil || !refusal.Retry || refusal.Reason != ReasonTargetDisks {
			t.Fatalf("refusal = %+v, want an undecided check", refusal)
		}

		// The same answer is logged once, and again when it changed or the
		// check decided in between.
		logged := env.logs()
		kind := DeviceInstallationKind()
		check := func(cause string, times, want int) {
			t.Helper()
			for range times {
				admission := &Admission{Device: device, Reader: unreadableWipes{env.admin, cause}, Operation: operation, Custody: &ops.DeviceCustody{}, Registry: env.coord.Registry}
				if d := env.coord.check(env.ctx, &kind, admission); !d.retry || d.reason != ReasonTargetDisks {
					t.Fatalf("decision = %+v, want an undecided check", d)
				}
			}
			if got := strings.Count(logged.String(), "the operation is not admitted"); got != want {
				t.Fatalf("logged %d times, want %d: %s", got, want, logged)
			}
		}
		check("", 3, 1)
		check(": it is restarting", 3, 2)
		check("", 1, 3)
		env.coord.check(env.ctx, &kind, &Admission{Device: device, Reader: env.admin, Operation: operation, Custody: &ops.DeviceCustody{}, Registry: env.coord.Registry})
		check("", 2, 4)

		unnamed := operation.DeepCopyObject().(*ops.DeviceInstallation)
		unnamed.Spec.Authority.AllocationRef.Name, unnamed.Name = "alloc-gone", InstallationName("alloc-gone", uid(n))
		refusal = checkAllocationHTTPSInstall(env.ctx, &Admission{Device: device, Reader: env.admin, Operation: unnamed})
		if refusal == nil || refusal.Reason != ReasonHolderMismatch || strings.Contains(refusal.Message, "alloc-gone") || !strings.Contains(refusal.Detail, "alloc-gone") {
			t.Fatalf("refusal = %+v, want the allocation named only in the detail", refusal)
		}

		// A decision, and a Device that is gone, end the entry.
		kept := func() bool { _, ok := env.coord.undecided.Load(device.Name); return ok }
		if !kept() {
			t.Fatal("the undecided check left no entry")
		}
		if d := env.coord.check(env.ctx, &kind, &Admission{Device: device, Reader: env.admin, Operation: unnamed, Custody: &ops.DeviceCustody{}, Registry: env.coord.Registry}); d.phase != ops.PhaseFailed || kept() {
			t.Fatalf("decision = %+v, entry kept = %t, want a refusal that ends the entry", d, kept())
		}
		env.coord.undecided.Store("server-example-gone", "seeded")
		if _, err := env.coord.Reconcile(env.ctx, "server-example-gone"); err != nil {
			t.Fatal(err)
		}
		if _, ok := env.coord.undecided.Load("server-example-gone"); ok {
			t.Fatal("the entry of a Device that is gone was kept")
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
				if (refusal == nil) != (test.want == "") || (refusal != nil && (refusal.Retry || !strings.Contains(refusal.Detail, test.want))) {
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

// TestAnEndedProofOutlivesLaterOperations claims a server on a wipe and then
// moves its drive into another held server and back, with an operation that
// replaces custody's last result before the move, while the drive is away, and
// once it is back.
func TestAnEndedProofOutlivesLaterOperations(t *testing.T) {
	e := startEnv(t)
	const fence = 4
	for index, when := range []string{"never", "before the move", "while it is away", "once it is back"} {
		t.Run("an operation "+when, func(t *testing.T) {
			env, n := e.sub(t), 3800+2*index
			device := env.verified(fmt.Sprintf("server-example-%04d", n), uid(n), fmt.Sprintf("%064x", n))
			other := env.verified(fmt.Sprintf("server-example-%04d", n+1), uid(n+1), fmt.Sprintf("%064x", n+1))
			if err := env.coord.Claim(env.ctx, other.Name, other.UID, fmt.Sprintf("alloc-other-%d", n)); err != nil {
				t.Fatal(err)
			}
			name := fmt.Sprintf("alloc-ended-%d", n)
			spec := serviceInstallSpec(device)
			spec.OperationEnvelope = envelope(device, providerUser, allocated(name))
			spec.HTTPSInstall = &ops.HTTPSInstallInput{BootMACAddress: device.Spec.Interfaces[0].MACAddress}
			var proof *metal.CleanHandoff
			env.allocation(device, name, metal.AllocationActive, func(target *metal.MachineAllocationSpec) {
				target.HTTPSInstall, target.TargetDisks = spec.HTTPSInstall, spec.TargetDisks
				proof = env.handoffWipe(device, target, "wipe-"+name, fence, nil)
				target.CleanHandoff = proof
			})
			wipe := &ops.DeviceWipe{}
			if err := env.admin.Get(env.ctx, client.ObjectKey{Namespace: device.Namespace, Name: proof.Wipe}, wipe); err != nil {
				t.Fatal(err)
			}
			change := func(apply func(*ops.DeviceCustodySpec)) {
				t.Helper()
				state := env.custody(device.Name)
				apply(&state.Spec)
				if err := env.admin.Update(env.ctx, state); err != nil {
					t.Fatal(err)
				}
			}
			change(func(spec *ops.DeviceCustodySpec) {
				spec.Fence, spec.WipeProof = fence, nil
				spec.LastResult = &ops.OperationResult{OperationReference: ops.OperationReference{Kind: "DeviceWipe", Name: wipe.Name}, Fence: fence, Phase: ops.PhaseSucceeded, FinishedAt: *wipe.Status.FinishedAt, Evidence: wipe.Status.Evidence}
			})
			operation := &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Name: InstallationName(name, uid(n)), Namespace: device.Namespace, Labels: map[string]string{ops.LabelInstallationUID: uid(n), ops.LabelDeviceUID: string(device.UID)}}, Spec: spec}
			gates := func() map[string]*Refusal {
				return map[string]*Refusal{
					"admission": checkAllocationHTTPSInstall(env.ctx, &Admission{Device: device, Reader: env.admin, Operation: operation}),
					"dispatch":  env.coord.CheckHTTPSInstallDispatch(env.ctx, device, operation),
				}
			}
			for gate, refusal := range gates() {
				if refusal == nil || !strings.Contains(refusal.Detail, "custody does not record") {
					t.Fatalf("%s with no claim recorded = %+v", gate, refusal)
				}
			}
			if err := env.coord.ClaimAfterWipe(env.ctx, device.Name, device.UID, name, proof.Wipe, fence); err != nil {
				t.Fatal(err)
			}
			for gate, refusal := range gates() {
				if refusal != nil {
					t.Fatalf("%s before the move = %v", gate, refusal)
				}
			}
			operate := func(at string) {
				if at == when {
					change(func(spec *ops.DeviceCustodySpec) {
						spec.Fence++
						spec.LastResult = &ops.OperationResult{OperationReference: ops.OperationReference{Kind: "DevicePowerOperation", Name: "power-example"}, Fence: spec.Fence, Phase: ops.PhaseSucceeded, FinishedAt: metav1.NewTime(env.clock.Now())}
					})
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
				if err := env.voidMovedProofs(env.coord); err != nil {
					t.Fatal(err)
				}
			}
			operate("before the move")
			read(cleaning.StorageOf(device).Drives[0].SerialNumber, wipe.Status.FinishedAt.Add(time.Minute))
			operate("while it is away")
			read("EXAMPLE-ITS-OWN", wipe.Status.FinishedAt.Add(time.Hour))
			operate("once it is back")
			for gate, refusal := range gates() {
				if refusal == nil || refusal.Retry || refusal.Reason != ReasonTargetDisks || refusal.Message != UncleanDrive || !strings.Contains(refusal.Detail, "was read in server "+other.Name) {
					t.Errorf("%s = %+v", gate, refusal)
				}
			}
		})
	}
}

func (e *env) voidMovedProofs(coord *Coordinator) error {
	e.t.Helper()
	var devices inventory.DeviceList
	var custodies ops.DeviceCustodyList
	if err := errors.Join(e.admin.List(e.ctx, &devices, client.InNamespace("default")), e.admin.List(e.ctx, &custodies, client.InNamespace("default"))); err != nil {
		e.t.Fatal(err)
	}
	return coord.VoidMovedProofs(e.ctx, devices.Items, custodies.Items)
}

// TestAnOlderDefinitionThatDropsAWipesProofIsReported claims a server on a
// wipe, and ends a wipe's proof, while the API server drops the record.
func TestAnOlderDefinitionThatDropsAWipesProofIsReported(t *testing.T) {
	e := startEnv(t)
	device, other := e.verified("server-example-3901", uid(3901), testKeyA), e.verified("server-example-3902", uid(3902), fmt.Sprintf("%064x", 3902))
	evidence := &runtime.RawExtension{Raw: []byte(encode(t, ops.WipeEvidence{Drives: []ops.DriveWipeEvidence{{Name: "disk-0", SerialNumber: "EXAMPLE-MOVED"}}}))}
	state := e.custody(device.Name)
	state.Spec.Fence = 1
	state.Spec.LastResult = &ops.OperationResult{OperationReference: ops.OperationReference{Kind: "DeviceWipe", Name: "wipe-example"}, Fence: 1, Phase: ops.PhaseSucceeded, FinishedAt: metav1.NewTime(e.clock.Now().Add(-time.Hour)), Evidence: evidence}
	if err := e.admin.Update(e.ctx, state); err != nil {
		t.Fatal(err)
	}
	for name, older := range map[string]pruning{"neither field": {Client: e.admin}, "only the mark": {Client: e.admin, keepsHeld: true}} {
		if err := e.coordinator(older).ClaimAfterWipe(e.ctx, device.Name, device.UID, "alloc-3901", "wipe-example", 1); !errors.Is(err, ErrHeldMarkDropped) {
			t.Fatalf("a claim on a wipe while the definition knows %s = %v", name, err)
		}
	}
	if holder := e.custody(device.Name).Spec.Holder; holder.Type != ops.HolderNone {
		t.Fatalf("the refused claim took the server: %+v", holder)
	}
	if err := e.coord.Claim(e.ctx, other.Name, other.UID, "alloc-3902"); err != nil {
		t.Fatal(err)
	}
	if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(other), other); err != nil {
		t.Fatal(err)
	}
	other.Status.Discovery.Inventory.Systems[0].Storage.Drives[0].SerialNumber = "EXAMPLE-MOVED"
	if err := e.admin.Status().Update(e.ctx, other); err != nil {
		t.Fatal(err)
	}
	if err := e.voidMovedProofs(e.coordinator(pruning{Client: e.admin})); !errors.Is(err, ErrHeldMarkDropped) {
		t.Fatalf("an ended proof that was dropped = %v", err)
	}
}

// TestEndingProofsTakesOnePassOverTheServers would take more than 20 seconds
// with a search over every server for every proof.
func TestEndingProofsTakesOnePassOverTheServers(t *testing.T) {
	const servers, within = 4000, 5 * time.Second
	var devices []inventory.Device
	var custodies []ops.DeviceCustody
	for n := range servers {
		device := inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: fmt.Sprintf("server-example-%04d", n)}, Spec: inventory.DeviceSpec{Identity: inventory.DeviceIdentity{SystemUUID: uid(n)}}}
		storage := &inventory.ObservedStorage{}
		var serials []string
		for drive := range 4 {
			serial := fmt.Sprintf("example-%04d-%d", n, drive)
			storage.Drives, serials = append(storage.Drives, inventory.ObservedDrive{SerialNumber: serial, CapacityBytes: 1 << 40}), append(serials, serial)
		}
		device.Status.Discovery = &inventory.DeviceDiscovery{Inventory: &inventory.ObservedInventory{ObservedAt: metav1.Now(), Systems: []inventory.ObservedSystem{{UUID: uid(n), Storage: storage}}}}
		devices = append(devices, device)
		custodies = append(custodies, ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Name: device.Name}, Spec: ops.DeviceCustodySpec{
			Holder: ops.Holder{Type: ops.HolderAllocation, AllocationRef: &ops.LocalReference{Name: "alloc-" + device.Name}}, WipeProof: &ops.WipeProof{Wipe: "wipe", Fence: 1, DriveSerials: serials}}})
	}
	began := time.Now()
	if err := (&Coordinator{}).VoidMovedProofs(context.Background(), devices, custodies); err != nil {
		t.Fatal(err)
	}
	if took := time.Since(began); took > within {
		t.Fatalf("a pass over %d servers took %s", servers, took)
	}
}

func TestAServerWhoseProofEndedIsNotOffered(t *testing.T) {
	wiped := func(fence int64, phase ops.Phase) *ops.OperationResult {
		return &ops.OperationResult{OperationReference: ops.OperationReference{Kind: "DeviceWipe", Name: "wipe"}, Fence: fence, Phase: phase}
	}
	for name, test := range map[string]struct {
		ended string
		last  *ops.OperationResult
		want  string
	}{
		"ended":                      {"a drive moved", wiped(4, ops.PhaseFailed), "a drive moved"},
		"ended, then a power action": {"a drive moved", &ops.OperationResult{OperationReference: ops.OperationReference{Kind: "DevicePowerOperation", Name: "power"}, Fence: 5, Phase: ops.PhaseSucceeded}, "a drive moved"},
		"wiped again since":          {"a drive moved", wiped(5, ops.PhaseSucceeded), ""},
		"not ended":                  {"", wiped(4, ops.PhaseSucceeded), ""},
	} {
		if got := unproven(&ops.DeviceCustodySpec{WipeProof: &ops.WipeProof{Wipe: "wipe", Fence: 4, Ended: test.ended}, LastResult: test.last}); got != test.want {
			t.Errorf("%s = %q, want %q", name, got, test.want)
		}
	}
}
