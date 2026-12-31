package custody

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/cleaning"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

const osDigestHex = "1111111111111111111111111111111111111111111111111111111111111111"

func osReference() string {
	return "https://cloud.debian.org/images/cloud/bookworm/20260101-0000/debian-12-generic-amd64-20260101-0000.raw@sha256:" + osDigestHex
}

// serviceInstallSpec is the one shape a staff installation takes, for the
// Device's harness drive.
func serviceInstallSpec(device *inventory.Device) ops.DeviceInstallationSpec {
	return ops.DeviceInstallationSpec{
		OperationEnvelope: envelope(device, staffUser, service("install the first OS")),
		Image: ops.ImageInput{Name: "example-os", Digest: imageDigest, FirmwareModes: []string{"UEFI"},
			Downloads: []ops.DownloadInput{{Name: "os", Reference: osReference()}}},
		BootInterface: "primary",
		TargetDisks:   []string{"serial:EXAMPLE-SN-" + device.Name},
		Delivery:      ops.DeliveryInput{Method: ops.DeliveryNetworkBoot},
	}
}

func (e *env) serviceInstallation(device *inventory.Device, mutate func(*ops.DeviceInstallationSpec)) *ops.DeviceInstallation {
	e.t.Helper()
	spec := serviceInstallSpec(device)
	if mutate != nil {
		mutate(&spec)
	}
	operation := &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{GenerateName: device.Name + "-install-", Namespace: "default"}, Spec: spec}
	e.create(operation)
	return operation
}

// firstBoot is the evidence the worker returns for a report that matches
// the admission.
func firstBoot(status ops.OperationStatus, device *inventory.Device) ops.InstallationEvidence {
	at := metav1.NewTime(time.Now().UTC().Truncate(time.Second))
	return ops.InstallationEvidence{
		Steps: []ops.StepEvidence{{Name: "install-window", CompletedAt: at}, {Name: "install-report-verified", CompletedAt: at}},
		FirstBoot: &ops.FirstBootEvidence{SystemUUID: strings.ToLower(status.Snapshot.SystemUUID), RootDiskSerial: "EXAMPLE-SN-" + device.Name,
			ImageDigest: "sha256:" + osDigestHex, BootMode: "UEFI", ReportedAt: at, From: "192.0.2.22"},
	}
}

func encode(t *testing.T, value any) string {
	t.Helper()
	data, err := json.Marshal(value)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func TestServiceInstallation(t *testing.T) {
	e := startEnv(t)
	n := 3000
	fresh := func() *inventory.Device {
		n++
		return e.verified(fmt.Sprintf("server-example-%04d", n), uid(n), fmt.Sprintf("%064x", n))
	}
	t.Run("allocation clean handoff covers non-target drives", func(t *testing.T) {
		env := e.sub(t)
		device := fresh()
		storage := cleaning.StorageOf(device)
		other := storage.Drives[0]
		other.ID, other.SerialNumber = "Drive-2", "SECOND"
		storage.Drives = append(storage.Drives, other)
		name := "alloc-manifest"
		spec := serviceInstallSpec(device)
		spec.OperationEnvelope = envelope(device, providerUser, allocated(name))
		spec.HTTPSInstall = &ops.HTTPSInstallInput{BootMACAddress: device.Spec.Interfaces[0].MACAddress}
		env.allocation(device, name, metal.AllocationActive, func(target *metal.MachineAllocationSpec) {
			target.HTTPSInstall, target.TargetDisks = spec.HTTPSInstall, spec.TargetDisks
			var err error
			target.Drives, err = cleaning.Manifest(target.CleaningPolicy.Spec, storage)
			if err != nil {
				t.Fatal(err)
			}
			target.CleanHandoff = env.handoffWipe(device, target, "prior-"+name, 1, nil)
		})
		operation := &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Name: InstallationName(name, uid(n)), Namespace: device.Namespace, Labels: map[string]string{ops.LabelInstallationUID: uid(n), ops.LabelDeviceUID: string(device.UID)}}, Spec: spec}
		for scenario, change := range map[string]func(*inventory.ObservedStorage){
			"unchanged": func(s *inventory.ObservedStorage) { slices.Reverse(s.Drives) },
			"added": func(s *inventory.ObservedStorage) {
				extra := other
				extra.SerialNumber = "THIRD"
				s.Drives = append(s.Drives, extra)
			},
			"replaced":         func(s *inventory.ObservedStorage) { s.Drives[1].SerialNumber = "REPLACEMENT" },
			"missing":          func(s *inventory.ObservedStorage) { s.Drives = s.Drives[:1] },
			"unknown":          func(s *inventory.ObservedStorage) { s.Drives[1].SerialNumber = "" },
			"firmware changed": func(s *inventory.ObservedStorage) { s.Drives[1].Firmware = "EX2" },
		} {
			t.Run(scenario, func(t *testing.T) {
				current := device.DeepCopyObject().(*inventory.Device)
				change(cleaning.StorageOf(current))
				for gate, refusal := range map[string]*Refusal{
					"admission": checkAllocationHTTPSInstall(env.ctx, &Admission{Device: current, Reader: env.admin, Operation: operation}),
					"dispatch":  env.coord.CheckHTTPSInstallDispatch(env.ctx, current, operation),
				} {
					if scenario == "unchanged" && refusal != nil || scenario != "unchanged" && (refusal == nil || refusal.Reason != ReasonTargetDisks) {
						t.Errorf("%s refusal: %v", gate, refusal)
					}
				}
			})
		}
		for state, change := range map[string]func(*inventory.Device){
			"Decommissioning": func(d *inventory.Device) { d.Spec.Lifecycle = inventory.DeviceDecommissioning },
			// A finalizer holds the Device, and the deletion changes its
			// generation, so discovery is no longer current for it.
			"being deleted": func(d *inventory.Device) {
				if err := env.admin.Get(env.ctx, client.ObjectKeyFromObject(device), d); err != nil {
					t.Fatal(err)
				}
				generation := d.Generation
				d.Finalizers = append(d.Finalizers, "example.com/hold")
				if err := env.admin.Update(env.ctx, d); err != nil {
					t.Fatal(err)
				}
				if err := env.admin.Delete(env.ctx, d); err != nil {
					t.Fatal(err)
				}
				if err := env.admin.Get(env.ctx, client.ObjectKeyFromObject(device), d); err != nil {
					t.Fatal(err)
				}
				if d.DeletionTimestamp.IsZero() || d.Generation == generation {
					t.Fatalf("device = %+v, want one being deleted at a new generation", d.ObjectMeta)
				}
			},
		} {
			t.Run("the Device is "+state, func(t *testing.T) {
				current := device.DeepCopyObject().(*inventory.Device)
				change(current)
				for gate, refusal := range map[string]*Refusal{
					"admission": checkAllocationHTTPSInstall(env.ctx, &Admission{Device: current, Reader: env.admin, Operation: operation}),
					"dispatch":  env.coord.CheckHTTPSInstallDispatch(env.ctx, current, operation),
				} {
					if refusal == nil || refusal.Reason != ReasonDeviceNotActive || refusal.Retry || !strings.Contains(refusal.Message, state) {
						t.Errorf("%s refusal = %+v, want %s that says the Device is %s", gate, refusal, ReasonDeviceNotActive, state)
					}
				}
			})
		}
		for scenario, waits := range map[string]bool{"a drive could not be read": true, "the server reports no storage": false} {
			t.Run(scenario, func(t *testing.T) {
				current := device.DeepCopyObject().(*inventory.Device)
				current.Status.Discovery.Inventory.Systems[0].Storage = nil
				if waits {
					current.Status.Conditions = append(current.Status.Conditions, storageLeftOut)
				}
				for gate, refusal := range map[string]*Refusal{
					"admission": checkAllocationHTTPSInstall(env.ctx, &Admission{Device: current, Reader: env.admin, Operation: operation}),
					"dispatch":  env.coord.CheckHTTPSInstallDispatch(env.ctx, current, operation),
				} {
					if refusal == nil || refusal.Reason != ReasonTargetDisks || refusal.Retry != waits {
						t.Errorf("%s refusal = %+v, want waits %t", gate, refusal, waits)
					}
				}
			})
		}
	})
	for _, scenario := range []string{"admitted", "wrong-disk", "wrong-mac", "inventory-drift", "no-first-boot", "wrong-first-boot"} {
		t.Run("allocation-https/"+scenario, func(t *testing.T) {
			env := e.sub(t)
			device := fresh()
			spec := serviceInstallSpec(device)
			name := "alloc-" + scenario
			spec.OperationEnvelope = envelope(device, providerUser, allocated(name))
			spec.HTTPSInstall = &ops.HTTPSInstallInput{BootMACAddress: device.Spec.Interfaces[0].MACAddress}
			if scenario == "inventory-drift" {
				spec.HTTPSInstall.BootMACAddress = "02:00:00:00:ee:ee"
			}
			env.allocation(device, name, metal.AllocationActive, func(target *metal.MachineAllocationSpec) {
				target.CleanHandoff = env.handoffWipe(device, target, "prior-"+name, 1, nil)
				target.HTTPSInstall = spec.HTTPSInstall
				target.TargetDisks = spec.TargetDisks
			})
			if err := env.coord.Claim(env.ctx, device.Name, device.UID, name); err != nil {
				t.Fatal(err)
			}
			wantReason := ""
			switch scenario {
			case "wrong-disk":
				spec.TargetDisks = []string{"serial:OTHER"}
				wantReason = ReasonTargetDisks
			case "wrong-mac":
				spec.HTTPSInstall.BootMACAddress = "02:00:00:00:ee:ee"
				wantReason = ReasonDeviceIdentityMismatch
			case "inventory-drift":
				wantReason = ReasonDeviceIdentityMismatch
			}
			request := uid(n)
			operation := &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Name: InstallationName(name, request), Namespace: device.Namespace, Labels: map[string]string{ops.LabelInstallationUID: request}}, Spec: spec}
			env.create(operation)
			env.settle(device.Name)
			if wantReason != "" {
				env.requirePhase(operation, ops.PhaseFailed, wantReason)
				return
			}
			status := env.requirePhase(operation, ops.PhaseAdmitted, "")
			if status.Snapshot.Extra[SnapshotInstallationUID] != request || status.Snapshot.BootMACAddress != spec.HTTPSInstall.BootMACAddress || env.custody(device.Name).Spec.Holder.Type != ops.HolderAllocation {
				t.Fatalf("wrong authority or admission snapshot: %+v", status)
			}
			evidence := firstBoot(status, device)
			evidence.Steps = append(evidence.Steps, ops.StepEvidence{Name: InstallWindowClosedStep, CompletedAt: evidence.FirstBoot.ReportedAt})
			if scenario == "wrong-first-boot" {
				evidence.FirstBoot.ImageDigest = imageDigest
			} else if scenario == "no-first-boot" {
				evidence.FirstBoot = nil
			}
			if err := env.result(device.Name, ops.PhaseSucceeded, encode(t, evidence)); err != nil {
				t.Fatal(err)
			}
			env.settle(device.Name)
			if scenario == "admitted" {
				env.requirePhase(operation, ops.PhaseSucceeded, "")
			} else {
				env.requirePhase(operation, ops.PhaseFailed, ReasonInvalidEvidence)
			}
		})
	}

	// An allocation with no clean handoff is admitted only where the manager
	// says so, and only on a server with no earlier holder. A proof it does record is still
	// honored; the CRD refuses an incomplete one before admission sees it.
	for _, tt := range []struct {
		name       string
		unverified bool
		proof      string
		wantReason string
		earlier    string
	}{
		{"no-handoff-refused", false, "", ReasonTargetDisks, ""},
		{"no-handoff-admitted", true, "", "", ""},
		{"no-handoff-after-an-allocation", true, "", ReasonTargetDisks, "allocation"},
		{"no-handoff-after-an-installation", true, "", ReasonTargetDisks, "installation"},
		{"complete-proof-admitted", false, "proven", "", ""},
		// The setting admits an allocation with no proof. It never excuses
		// a proof that names a wipe custody cannot find.
		{"forged-proof-refused", false, "forged", ReasonTargetDisks, ""},
		{"forged-proof-refused-with-the-setting", true, "forged", ReasonTargetDisks, ""},
	} {
		t.Run("allocation-https/unverified/"+tt.name, func(t *testing.T) {
			env := e.sub(t)
			env.coord.Config.UnverifiedHandoff = tt.unverified
			device := fresh()
			spec := serviceInstallSpec(device)
			name := "alloc-" + tt.name
			spec.OperationEnvelope = envelope(device, providerUser, allocated(name))
			spec.HTTPSInstall = &ops.HTTPSInstallInput{BootMACAddress: device.Spec.Interfaces[0].MACAddress}
			env.allocation(device, name, metal.AllocationActive, func(target *metal.MachineAllocationSpec) {
				switch tt.proof {
				case "proven":
					target.CleanHandoff = env.handoffWipe(device, target, "prior-"+name, 1, nil)
				case "forged":
					target.CleanHandoff = &metal.CleanHandoff{Wipe: "prior-wipe", Fence: 1}
				}
				target.HTTPSInstall, target.TargetDisks = spec.HTTPSInstall, spec.TargetDisks
			})
			if err := env.coord.Claim(env.ctx, device.Name, device.UID, name); err != nil {
				t.Fatal(err)
			}
			switch tt.earlier {
			case "allocation":
				env.allocation(device, "alloc-of-an-earlier-project", metal.AllocationReleased)
			case "installation":
				earlier := serviceInstallSpec(device)
				earlier.OperationEnvelope = envelope(device, providerUser, allocated("alloc-of-an-earlier-project"))
				earlier.HTTPSInstall = spec.HTTPSInstall
				env.create(&ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Name: InstallationName("alloc-of-an-earlier-project", uid(n+9000)), Namespace: device.Namespace, Labels: map[string]string{ops.LabelInstallationUID: uid(n + 9000)}}, Spec: earlier})
			}
			request := uid(n)
			operation := &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Name: InstallationName(name, request), Namespace: device.Namespace, Labels: map[string]string{ops.LabelInstallationUID: request}}, Spec: spec}
			env.create(operation)
			env.settle(device.Name)
			if tt.wantReason != "" {
				env.requirePhase(operation, ops.PhaseFailed, tt.wantReason)
				return
			}
			env.requirePhase(operation, ops.PhaseAdmitted, "")
		})
	}

	t.Run("staff install a free Device by service request under a generated name", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		operation := e.serviceInstallation(device, nil)
		e.settle(device.Name)
		status := e.requirePhase(operation, ops.PhaseAdmitted, "")
		if got := status.Deadline.Sub(status.AdmittedAt.Time); got != ServiceInstallationDeadline {
			t.Fatalf("deadline = %s, want %s", got, ServiceInstallationDeadline)
		}
		if holder := e.custody(device.Name).Spec.Holder; holder.Type != ops.HolderService {
			t.Fatalf("holder = %+v, want Service", holder)
		}
		// The snapshot names the whole Redfish target, so a site needs no
		// enrollment to find the server.
		snapshot := e.custody(device.Name).Spec.ActiveOperation.Snapshot
		if snapshot.Extra[SnapshotSystemID] != "System-1" || snapshot.BMCEndpoint == "" || snapshot.SystemUUID == "" || snapshot.BMCPublicKeySHA256 == "" {
			t.Fatalf("snapshot = %+v", snapshot)
		}
	})

	for _, unverified := range []bool{true, false} {
		t.Run(fmt.Sprintf("staff reinstall a server an earlier allocation used, unverified handoff %v", unverified), func(t *testing.T) {
			env := e.sub(t)
			env.coord.Config.UnverifiedHandoff = unverified
			device := fresh()
			earlier := "alloc-earlier-" + device.Name
			released := env.allocation(device, earlier, metal.AllocationReleased)
			installed := serviceInstallSpec(device)
			installed.OperationEnvelope = envelope(device, providerUser, allocated(earlier))
			installed.HTTPSInstall = &ops.HTTPSInstallInput{BootMACAddress: device.Spec.Interfaces[0].MACAddress}
			finished := metav1.NewTime(env.clock.Now())
			installation := &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Name: InstallationName(earlier, uid(n)), Namespace: device.Namespace, Labels: map[string]string{ops.LabelInstallationUID: uid(n)}}, Spec: installed}
			env.create(installation)
			installation.Status = ops.OperationStatus{Admission: admitted(1), Fence: 1, Phase: ops.PhaseSucceeded, FinishedAt: &finished}
			if err := env.admin.Status().Update(env.ctx, installation); err != nil {
				t.Fatal(err)
			}
			proven := env.handoffWipe(device, &released.Spec, "wipe-proven-"+device.Name, 1, nil)
			wipe := env.handoffWipe(device, &released.Spec, "wipe-failed-"+device.Name, 2, func(wipe *ops.DeviceWipe) {
				wipe.Spec.Authority = allocated(earlier)
				wipe.Status.Phase, wipe.Status.Evidence = ops.PhaseFailed, nil
			})
			if holder, err := EarlierHolder(env.ctx, env.admin, device, ""); err != nil || holder == "" {
				t.Fatalf("no record of the earlier holder: %q, %v", holder, err)
			}

			operation := env.serviceInstallation(device, nil)
			env.settle(device.Name)
			status := env.requirePhase(operation, ops.PhaseAdmitted, "")
			if holder := env.custody(device.Name).Spec.Holder; holder.Type != ops.HolderService {
				t.Fatalf("holder = %+v, want Service", holder)
			}
			if err := env.result(device.Name, ops.PhaseSucceeded, encode(t, firstBoot(status, device))); err != nil {
				t.Fatal(err)
			}
			env.settle(device.Name)
			env.requirePhase(operation, ops.PhaseSucceeded, "")
			if holder := env.custody(device.Name).Spec.Holder; holder.Type != ops.HolderNone {
				t.Fatalf("holder after the staff install = %+v, want None", holder)
			}
			next := "alloc-next-" + device.Name
			for claim, err := range map[string]error{
				"with no wipe":               env.coord.ClaimNeverHeld(env.ctx, device.Name, device.UID, next),
				"with a wipe from before it": env.coord.ClaimAfterWipe(env.ctx, device.Name, device.UID, next, proven.Wipe, proven.Fence),
				"with the failed wipe":       env.coord.ClaimAfterWipe(env.ctx, device.Name, device.UID, next, wipe.Wipe, wipe.Fence),
			} {
				if !errors.Is(err, ErrUnavailable) {
					t.Errorf("a customer's claim %s after the staff install = %v", claim, err)
				}
			}
		})
	}

	t.Run("a staff install waits for discovery that went stale, then is admitted", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		key := device.Status.Discovery.TLS.PublicKeySHA256
		fence := e.custody(device.Name).Spec.Fence
		e.discover(device, key, e.clock.Now().Add(-DefaultDiscoveryMaxAge-time.Minute))
		operation := e.serviceInstallation(device, nil)
		if outcome := e.settle(device.Name); outcome.RequeueAfter == 0 {
			t.Fatalf("a waiting staff install asked for no recheck: %+v", outcome)
		}
		status := e.requirePhase(operation, ops.PhasePending, ReasonDiscoveryNotCurrent)
		if !strings.Contains(status.Message, "waiting for discovery to read the BMC again") {
			t.Fatalf("message = %q, want it to say what the install waits for", status.Message)
		}
		e.requireUntouched(device.Name, fence)
		e.discover(device, key, e.clock.Now())
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseAdmitted, "")
	})

	t.Run("a staff install waiting on a stuck Redfish service names it", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		fence := e.custody(device.Name).Spec.Fence
		e.discover(device, device.Status.Discovery.TLS.PublicKeySHA256, e.clock.Now().Add(-DefaultDiscoveryMaxAge-time.Minute))
		device.Status.Conditions = append(device.Status.Conditions, metav1.Condition{Type: inventory.ConditionDiscovered, Status: metav1.ConditionFalse,
			Reason: ReasonBMCRedfishStuck, Message: "refused", ObservedGeneration: device.Generation, LastTransitionTime: metav1.NewTime(e.clock.Now())})
		if err := e.admin.Status().Update(e.ctx, device); err != nil {
			t.Fatal(err)
		}
		operation := e.serviceInstallation(device, nil)
		e.settle(device.Name)
		status := e.requirePhase(operation, ops.PhasePending, ReasonDiscoveryNotCurrent)
		for _, want := range []string{"Redfish service", "refuses every request", "out of band"} {
			if !strings.Contains(status.Message, want) {
				t.Fatalf("message = %q, want it to name the stuck Redfish service", status.Message)
			}
		}
		if strings.Contains(status.Message, "older than") || strings.Contains(status.Message, "credential") {
			t.Fatalf("message = %q, want neither stale discovery nor a credential blamed", status.Message)
		}
		e.requireUntouched(device.Name, fence)
	})

	t.Run("a staff install waiting for discovery expires with what it waited for", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		fence := e.custody(device.Name).Spec.Fence
		e.discover(device, device.Status.Discovery.TLS.PublicKeySHA256, e.clock.Now().Add(-DefaultDiscoveryMaxAge-time.Minute))
		operation := e.serviceInstallation(device, nil)
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhasePending, ReasonDiscoveryNotCurrent)
		e.clock.Advance(DefaultStaffExpiry + time.Minute)
		e.settle(device.Name)
		status := e.requirePhase(operation, ops.PhaseCancelled, ReasonExpired)
		if !strings.Contains(status.Message, "discovery is older than") {
			t.Fatalf("message = %q, want the condition it waited for", status.Message)
		}
		e.requireUntouched(device.Name, fence)
	})

	t.Run("a staff install waiting for discovery fails when the refresh finds another identity", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		key := device.Status.Discovery.TLS.PublicKeySHA256
		fence := e.custody(device.Name).Spec.Fence
		e.discover(device, key, e.clock.Now().Add(-DefaultDiscoveryMaxAge-time.Minute))
		operation := e.serviceInstallation(device, nil)
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhasePending, ReasonDiscoveryNotCurrent)
		e.discover(device, key, e.clock.Now())
		device.Status.Conditions[0].Status = metav1.ConditionFalse
		if err := e.admin.Status().Update(e.ctx, device); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseFailed, ReasonDeviceIdentityMismatch)
		e.requireUntouched(device.Name, fence)
	})

	t.Run("a staff install fails at once when discovery found another identity", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		fence := e.custody(device.Name).Spec.Fence
		device.Status.Conditions[0].Status = metav1.ConditionFalse
		if err := e.admin.Status().Update(e.ctx, device); err != nil {
			t.Fatal(err)
		}
		operation := e.serviceInstallation(device, nil)
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseFailed, ReasonDeviceIdentityMismatch)
		e.requireUntouched(device.Name, fence)
	})

	t.Run("a staff install of an allocated or releasing Device is refused", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		if err := e.coord.Claim(e.ctx, device.Name, device.UID, "alloc-busy"); err != nil {
			t.Fatal(err)
		}
		fence := e.custody(device.Name).Spec.Fence
		held := e.serviceInstallation(device, nil)
		e.settle(device.Name)
		e.requirePhase(held, ops.PhaseFailed, ReasonHolderMismatch)
		if err := e.coord.BeginRelease(e.ctx, device.Name, "alloc-busy"); err != nil {
			t.Fatal(err)
		}
		releasing := e.serviceInstallation(device, nil)
		e.settle(device.Name)
		e.requirePhase(releasing, ops.PhaseFailed, ReasonHolderMismatch)
		e.requireUntouched(device.Name, fence)
	})

	t.Run("a staff install needs a generated name", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		fence := e.custody(device.Name).Spec.Fence
		operation := &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Name: device.Name + "-install-fixed", Namespace: "default"}, Spec: serviceInstallSpec(device)}
		e.create(operation)
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseFailed, ReasonNameMismatch)
		e.requireUntouched(device.Name, fence)
	})

	t.Run("staff cannot install under an allocation, and the provider cannot by service request", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		fence := e.custody(device.Name).Spec.Fence
		staff := e.serviceInstallation(device, func(spec *ops.DeviceInstallationSpec) { spec.Authority = allocated("alloc-x") })
		provider := e.serviceInstallation(device, func(spec *ops.DeviceInstallationSpec) { spec.Creator = ops.Creator{Username: providerUser} })
		e.settle(device.Name)
		e.requirePhase(staff, ops.PhaseFailed, ReasonCreatorNotPermitted)
		e.requirePhase(provider, ops.PhaseFailed, ReasonCreatorNotPermitted)
		e.requireUntouched(device.Name, fence)
	})

	t.Run("an input outside the staff shape is refused before custody changes", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		fence := e.custody(device.Name).Spec.Fence
		operation := e.serviceInstallation(device, func(spec *ops.DeviceInstallationSpec) { spec.Image.FirmwareModes = []string{"UEFI", "BIOS"} })
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseFailed, ReasonServiceInstallInputs)
		e.requireUntouched(device.Name, fence)
	})

	t.Run("a decommissioning Device is refused", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		fence := e.custody(device.Name).Spec.Fence
		device = e.read(device.Name)
		device.Spec.Lifecycle = inventory.DeviceDecommissioning
		if err := e.admin.Update(e.ctx, device); err != nil {
			t.Fatal(err)
		}
		e.discover(device, fmt.Sprintf("%064x", n), e.clock.Now())
		operation := e.serviceInstallation(device, nil)
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseFailed, ReasonDeviceNotActive)
		e.requireUntouched(device.Name, fence)
	})

	t.Run("a Device being deleted is refused", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		fence := e.custody(device.Name).Spec.Fence
		e.beginDeletion(device)
		operation := e.serviceInstallation(device, nil)
		e.settle(device.Name)
		e.requireDeleting(operation)
		e.requireUntouched(device.Name, fence)
	})

	t.Run("an allocation that still names a free Device blocks the install", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		// Custody lost its holder while an Active allocation still names the
		// Device, the state a claim also refuses.
		e.allocation(device, "alloc-occupant", "Active")
		if holder := e.custody(device.Name).Spec.Holder; holder.Type != ops.HolderNone {
			t.Fatalf("custody holder = %+v, want None", holder)
		}
		fence := e.custody(device.Name).Spec.Fence
		operation := e.serviceInstallation(device, nil)
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseFailed, ReasonHolderMismatch)
		e.requireUntouched(device.Name, fence)
	})

	t.Run("a fixed name set beside generateName is refused", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		fence := e.custody(device.Name).Spec.Fence
		operation := &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Name: "alloc-x-install-0123456789ab", GenerateName: device.Name + "-install-", Namespace: "default"}, Spec: serviceInstallSpec(device)}
		e.create(operation)
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseFailed, ReasonNameMismatch)
		e.requireUntouched(device.Name, fence)
	})

	t.Run("a serial two drives report is ambiguous", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		fence := e.custody(device.Name).Spec.Fence
		device = e.read(device.Name)
		storage := device.Status.Discovery.Inventory.Systems[0].Storage
		storage.Drives = append(storage.Drives, storage.Drives[0])
		storage.Drives[1].ID = "Storage/1/Drives/1"
		if err := e.admin.Status().Update(e.ctx, device); err != nil {
			t.Fatal(err)
		}
		operation := e.serviceInstallation(device, nil)
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseFailed, ReasonTargetDisks)
		e.requireUntouched(device.Name, fence)
	})

	t.Run("a serial discovery does not report is refused", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		operation := e.serviceInstallation(device, func(spec *ops.DeviceInstallationSpec) { spec.TargetDisks = []string{"serial:NOT-THERE"} })
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseFailed, ReasonTargetDisks)
	})

	t.Run("without discovered storage the operator's serial stands", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		device = e.read(device.Name)
		device.Status.Discovery.Inventory.Systems[0].Storage = nil
		if err := e.admin.Status().Update(e.ctx, device); err != nil {
			t.Fatal(err)
		}
		operation := e.serviceInstallation(device, func(spec *ops.DeviceInstallationSpec) { spec.TargetDisks = []string{"serial:FROM-LSBLK-01"} })
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseAdmitted, "")
	})

	t.Run("only the installed OS's matching report proves the success", func(t *testing.T) {
		for name, tc := range map[string]struct {
			mutate func(*ops.InstallationEvidence)
			phase  ops.Phase
			reason string
		}{
			"matching report":     {func(*ops.InstallationEvidence) {}, ops.PhaseSucceeded, ""},
			"no report":           {func(ev *ops.InstallationEvidence) { ev.FirstBoot = nil }, ops.PhaseFailed, ReasonInvalidEvidence},
			"another server":      {func(ev *ops.InstallationEvidence) { ev.FirstBoot.SystemUUID = uid(1) }, ops.PhaseFailed, ReasonInvalidEvidence},
			"another disk":        {func(ev *ops.InstallationEvidence) { ev.FirstBoot.RootDiskSerial = "DECOY" }, ops.PhaseFailed, ReasonInvalidEvidence},
			"another image":       {func(ev *ops.InstallationEvidence) { ev.FirstBoot.ImageDigest = imageDigest }, ops.PhaseFailed, ReasonInvalidEvidence},
			"BIOS boot":           {func(ev *ops.InstallationEvidence) { ev.FirstBoot.BootMode = "BIOS" }, ops.PhaseFailed, ReasonInvalidEvidence},
			"no source recorded":  {func(ev *ops.InstallationEvidence) { ev.FirstBoot.From = "" }, ops.PhaseFailed, ReasonInvalidEvidence},
			"more than 10 steps":  {func(ev *ops.InstallationEvidence) { ev.Steps = slices.Repeat(ev.Steps, 6) }, ops.PhaseFailed, ReasonInvalidEvidence},
			"bootstrap evidenced": {func(ev *ops.InstallationEvidence) { ev.InstallerVerifiedBootstrap = imageDigest }, ops.PhaseFailed, ReasonInvalidEvidence},
			"overwritten members": {func(ev *ops.InstallationEvidence) {
				ev.OverwrittenMembers = []ops.OverwrittenMemberEvidence{{Device: "nvme0n1p3", Type: "LVM2_member", UUID: "Aa1Bb2-Cc3D-d4Ee-5Ff6-Gg7H-h8Ii-9Jj0Kk", Volume: "vg0"}}
			}, ops.PhaseSucceeded, ""},
			"an overwritten member whose partner was absent": {func(ev *ops.InstallationEvidence) {
				ev.OverwrittenMembers = []ops.OverwrittenMemberEvidence{{Device: "nvme0n1p4", Type: "linux_raid_member", UUID: "6b1e2f3a-1111-4222-8333-944455556666", PartnerAbsent: true}}
			}, ops.PhaseSucceeded, ""},
			"an overwritten member out of bounds": {func(ev *ops.InstallationEvidence) {
				ev.OverwrittenMembers = []ops.OverwrittenMemberEvidence{{Device: "/dev/nvme0n1p3", Type: "LVM2_member", UUID: "a"}}
			}, ops.PhaseFailed, ReasonInvalidEvidence},
			"an overwritten device twice": {func(ev *ops.InstallationEvidence) {
				member := ops.OverwrittenMemberEvidence{Device: "nvme0n1p3", Type: "linux_raid_member", UUID: "6b1e2f3a-1111-4222-8333-944455556666"}
				ev.OverwrittenMembers = []ops.OverwrittenMemberEvidence{member, member}
			}, ops.PhaseFailed, ReasonInvalidEvidence},
			"an absent partners opt-in the installation did not set": {func(ev *ops.InstallationEvidence) {
				ev.OverwriteMembersWithAbsentPartners = true
			}, ops.PhaseFailed, ReasonInvalidEvidence},
			"reported in 2001": {func(ev *ops.InstallationEvidence) {
				ev.FirstBoot.ReportedAt = metav1.NewTime(time.Date(2001, 1, 1, 0, 0, 0, 0, time.UTC))
			}, ops.PhaseFailed, ReasonInvalidEvidence},
			"reported an hour from now": {func(ev *ops.InstallationEvidence) {
				ev.FirstBoot.ReportedAt = metav1.NewTime(time.Now().Add(time.Hour))
			}, ops.PhaseFailed, ReasonInvalidEvidence},
		} {
			t.Run(name, func(t *testing.T) {
				e := e.sub(t)
				device := fresh()
				operation := e.serviceInstallation(device, nil)
				e.settle(device.Name)
				status := e.requirePhase(operation, ops.PhaseAdmitted, "")
				if status.Snapshot.Extra[SnapshotInstallOverwritten] != InstallOverwrittenAccepted || status.Snapshot.Extra[SnapshotInstallPartnerAbsent] != InstallPartnerAbsentAccepted {
					t.Fatalf("the snapshot does not accept overwritten members: %v", status.Snapshot.Extra)
				}
				evidence := firstBoot(status, device)
				tc.mutate(&evidence)
				if err := e.result(device.Name, ops.PhaseSucceeded, encode(t, evidence)); err != nil {
					t.Fatal(err)
				}
				e.settle(device.Name)
				e.requirePhase(operation, tc.phase, tc.reason)
				if holder := e.custody(device.Name).Spec.Holder; holder.Type != ops.HolderNone {
					t.Fatalf("holder after the install = %+v, want None", holder)
				}
			})
		}
	})

	t.Run("a staff install's empty or null evidence proves nothing", func(t *testing.T) {
		for _, raw := range []string{"{}", "null"} {
			e := e.sub(t)
			device := fresh()
			operation := e.serviceInstallation(device, nil)
			e.settle(device.Name)
			e.requirePhase(operation, ops.PhaseAdmitted, "")
			if err := e.result(device.Name, ops.PhaseSucceeded, raw); err != nil {
				t.Fatal(err)
			}
			e.settle(device.Name)
			e.requirePhase(operation, ops.PhaseFailed, ReasonInvalidEvidence)
		}
	})

	t.Run("a tampered status snapshot cannot make another server's report pass", func(t *testing.T) {
		e := e.sub(t)
		device := fresh()
		operation := e.serviceInstallation(device, nil)
		e.settle(device.Name)
		status := e.requirePhase(operation, ops.PhaseAdmitted, "")
		evidence := firstBoot(status, device)
		evidence.FirstBoot.SystemUUID = uid(1)
		operation.Status.Snapshot.SystemUUID = uid(1)
		if err := e.admin.Status().Update(e.ctx, operation); err != nil {
			t.Fatal(err)
		}
		if err := e.result(device.Name, ops.PhaseSucceeded, encode(t, evidence)); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseFailed, ReasonInvalidEvidence)
	})

	t.Run("a provider install still succeeds on its worker's evidence, and not without any", func(t *testing.T) {
		e := e.sub(t)
		for index, tc := range []struct {
			evidence string
			phase    ops.Phase
			reason   string
		}{
			{`{"steps":[{"name":"write-image","completedAt":"2026-01-01T00:00:00Z"}]}`, ops.PhaseSucceeded, ""},
			{"", ops.PhaseFailed, ReasonInvalidEvidence},
			{"null", ops.PhaseFailed, ReasonInvalidEvidence},
		} {
			device := fresh()
			allocation := fmt.Sprintf("alloc-provider-%d", index)
			if err := e.coord.Claim(e.ctx, device.Name, device.UID, allocation); err != nil {
				t.Fatal(err)
			}
			operation := e.installation(device, allocation, fmt.Sprintf("request-%d", index))
			e.settle(device.Name)
			status := e.requirePhase(operation, ops.PhaseAdmitted, "")
			if got := status.Deadline.Sub(status.AdmittedAt.Time); got != InstallationDeadline {
				t.Fatalf("provider deadline = %s, want %s", got, InstallationDeadline)
			}
			if err := e.result(device.Name, ops.PhaseSucceeded, tc.evidence); err != nil {
				t.Fatal(err)
			}
			e.settle(device.Name)
			e.requirePhase(operation, tc.phase, tc.reason)
		}
	})
}

func TestCheckTargetSerial(t *testing.T) {
	drive := func(id, serial string, inVolume bool) inventory.ObservedDrive {
		return inventory.ObservedDrive{ID: id, SerialNumber: serial, InVolume: inVolume}
	}
	device := func(storage *inventory.ObservedStorage, systemUUID string) *inventory.Device {
		return &inventory.Device{
			Spec: inventory.DeviceSpec{Identity: inventory.DeviceIdentity{SystemUUID: uid(7)}},
			Status: inventory.DeviceStatus{Discovery: &inventory.DeviceDiscovery{Inventory: &inventory.ObservedInventory{
				Systems: []inventory.ObservedSystem{{ID: "System-1", UUID: systemUUID, Storage: storage}}}}},
		}
	}
	for name, tc := range map[string]struct {
		device *inventory.Device
		admit  bool
	}{
		"exactly one drive":             {device(&inventory.ObservedStorage{Drives: []inventory.ObservedDrive{drive("0", "SN-A", false), drive("1", "SN-B", false)}}, uid(7)), true},
		"padded serial":                 {device(&inventory.ObservedStorage{Drives: []inventory.ObservedDrive{drive("0", "  SN-A  ", false)}}, uid(7)), true},
		"system UUID in upper case":     {device(&inventory.ObservedStorage{Drives: []inventory.ObservedDrive{drive("0", "SN-A", false)}}, strings.ToUpper(uid(7))), true},
		"drive a Chassis lists":         {device(&inventory.ObservedStorage{Drives: []inventory.ObservedDrive{drive("Chassis/1/Drives/M.2-1", "SN-A", false), drive("Chassis/1/Drives/M.2-2", "SN-B", false)}}, uid(7)), true},
		"storage not reported":          {device(nil, uid(7)), true},
		"no such drive":                 {device(&inventory.ObservedStorage{Drives: []inventory.ObservedDrive{drive("0", "SN-B", false)}}, uid(7)), false},
		"empty storage":                 {device(&inventory.ObservedStorage{}, uid(7)), false},
		"two drives with the serial":    {device(&inventory.ObservedStorage{Drives: []inventory.ObservedDrive{drive("0", "SN-A", false), drive("1", "SN-A", false)}}, uid(7)), false},
		"one in a RAID volume, one not": {device(&inventory.ObservedStorage{Drives: []inventory.ObservedDrive{drive("0", "SN-A", true), drive("1", "SN-A", false)}}, uid(7)), false},
		"drive in a RAID volume":        {device(&inventory.ObservedStorage{Drives: []inventory.ObservedDrive{drive("0", "SN-A", true)}}, uid(7)), false},
		"case differs":                  {device(&inventory.ObservedStorage{Drives: []inventory.ObservedDrive{drive("0", "sn-a", false)}}, uid(7)), false},
		"system not discovered":         {device(nil, uid(8)), false},
	} {
		t.Run(name, func(t *testing.T) {
			refusal := checkTargetSerial(tc.device, "SN-A")
			if (refusal == nil) != tc.admit {
				t.Fatalf("refusal = %v, want admitted %v", refusal, tc.admit)
			}
			if refusal != nil && refusal.Reason != ReasonTargetDisks {
				t.Fatalf("reason = %s", refusal.Reason)
			}
		})
	}
}

var storageLeftOut = metav1.Condition{Type: inventory.ConditionDocumentsRead, Status: metav1.ConditionFalse, Reason: inventory.ReasonStorageUnread, Message: "System 1 storage left out, Drive 0: redfish: HTTP 500"}

func TestWipesWaitForStorageDiscoveryCouldNotRead(t *testing.T) {
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server-unread", Namespace: "default", UID: "device-unread"}, Spec: inventory.DeviceSpec{Identity: inventory.DeviceIdentity{SystemUUID: uid(7)}},
		Status: inventory.DeviceStatus{Discovery: &inventory.DeviceDiscovery{Inventory: &inventory.ObservedInventory{Systems: []inventory.ObservedSystem{{ID: "System-1", UUID: uid(7)}}}}}}
	unread := device.DeepCopyObject().(*inventory.Device)
	unread.Status.Conditions = []metav1.Condition{storageLeftOut}
	allocation := &metal.MachineAllocation{ObjectMeta: metav1.ObjectMeta{Name: "alloc-unread", Namespace: "default"}}
	reader := fake.NewClientBuilder().WithScheme(newScheme(t)).WithObjects(allocation).Build()
	release := &ops.DeviceWipe{ObjectMeta: metav1.ObjectMeta{Name: "wipe", Namespace: "default"}, Spec: ops.DeviceWipeSpec{OperationEnvelope: envelope(device, releaseUser, allocated(allocation.Name))}}
	staff := &ops.DeviceDiskWipe{ObjectMeta: metav1.ObjectMeta{Name: "diskwipe", Namespace: "default"}, Spec: diskWipeSpec(device)}
	for name, tc := range map[string]struct {
		check  func(*inventory.Device) *Refusal
		reason string
	}{
		"a release's wipe": {func(d *inventory.Device) *Refusal {
			return checkWipePlan(context.Background(), &Admission{Operation: release, Device: d, Reader: reader})
		}, ReasonPlanMismatch},
		"a staff disk wipe": {func(d *inventory.Device) *Refusal {
			return checkDiskWipe(context.Background(), &Admission{Operation: staff, Device: d, Reader: reader, Now: time.Now()})
		}, ReasonDiskWipeDiskUnknown},
	} {
		t.Run(name, func(t *testing.T) {
			if refusal := tc.check(unread); refusal == nil || refusal.Reason != tc.reason || !refusal.Retry {
				t.Fatalf("storage left out: refusal = %+v, want one that waits", refusal)
			}
			if refusal := tc.check(device); refusal == nil || refusal.Reason != tc.reason || refusal.Retry {
				t.Fatalf("no storage reported: refusal = %+v, want a final one", refusal)
			}
		})
	}
}

func TestAnInstallWaitsForStorageDiscoveryCouldNotRead(t *testing.T) {
	device := func(status metav1.ConditionStatus, reason string, storage *inventory.ObservedStorage) *inventory.Device {
		return &inventory.Device{
			Spec: inventory.DeviceSpec{Identity: inventory.DeviceIdentity{SystemUUID: uid(7)}},
			Status: inventory.DeviceStatus{
				Discovery:  &inventory.DeviceDiscovery{Inventory: &inventory.ObservedInventory{Systems: []inventory.ObservedSystem{{ID: "System-1", UUID: uid(7), Storage: storage}}}},
				Conditions: []metav1.Condition{{Type: inventory.ConditionDocumentsRead, Status: status, Reason: reason, Message: "System 1 storage left out, Drive 0: redfish: HTTP 500"}},
			},
		}
	}
	listed := &inventory.ObservedStorage{Drives: []inventory.ObservedDrive{{ID: "0", SerialNumber: "SN-A"}}}
	refusal := checkTargetSerial(device(metav1.ConditionFalse, inventory.ReasonStorageUnread, nil), "SN-A")
	if refusal == nil || refusal.Reason != ReasonTargetDisks || !refusal.Retry || !strings.Contains(refusal.Message, "Drive 0: redfish: HTTP 500") {
		t.Fatalf("refusal = %+v", refusal)
	}
	for name, admitted := range map[string]*inventory.Device{
		"the BMC reports no storage":       device(metav1.ConditionTrue, "DocumentsRead", nil),
		"only another document failed":     device(metav1.ConditionFalse, "DocumentUnreadable", nil),
		"this server's drives were listed": device(metav1.ConditionFalse, inventory.ReasonStorageUnread, listed),
	} {
		if refusal := checkTargetSerial(admitted, "SN-A"); refusal != nil {
			t.Errorf("%s: refusal = %+v", name, refusal)
		}
	}
}

// generated is a staff installation as the API server stores it after a
// create with generateName.
func generated(spec ops.DeviceInstallationSpec) *ops.DeviceInstallation {
	return &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{GenerateName: "server-shape-install-", Name: "server-shape-install-x7k2p", Namespace: "default"}, Spec: spec}
}

func TestCheckServiceInstallationShape(t *testing.T) {
	reader := fake.NewClientBuilder().WithScheme(newScheme(t)).Build()
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server-shape"}, Spec: inventory.DeviceSpec{Identity: inventory.DeviceIdentity{SystemUUID: uid(9)}}}
	device.Status.Discovery = &inventory.DeviceDiscovery{Inventory: &inventory.ObservedInventory{Systems: []inventory.ObservedSystem{{ID: "System-1", UUID: uid(9), Storage: harnessStorage(device)}}}}
	for name, tc := range map[string]struct {
		mutate func(*ops.DeviceInstallationSpec)
		reason string
	}{
		"the one shape":  {func(*ops.DeviceInstallationSpec) {}, ""},
		"bootstrap data": {func(s *ops.DeviceInstallationSpec) { s.Bootstrap = &ops.SealedInput{Ref: "seed", Digest: imageDigest} }, ReasonServiceInstallInputs},
		"a bootstrap Secret": {func(s *ops.DeviceInstallationSpec) {
			s.BootstrapSecretRef = &ops.BootstrapSecretReference{Name: "edge-worker-cloud-init"}
		}, ""},
		"virtual media":    {func(s *ops.DeviceInstallationSpec) { s.Delivery = ops.DeliveryInput{Method: ops.DeliveryVirtualMedia} }, ReasonServiceInstallInputs},
		"a boot network":   {func(s *ops.DeviceInstallationSpec) { s.BootNetwork = &ops.BootNetworkInput{Address: "192.0.2.5"} }, ReasonServiceInstallInputs},
		"no firmware mode": {func(s *ops.DeviceInstallationSpec) { s.Image.FirmwareModes = nil }, ReasonServiceInstallInputs},
		"BIOS":             {func(s *ops.DeviceInstallationSpec) { s.Image.FirmwareModes = []string{"BIOS"} }, ReasonServiceInstallInputs},
		"no download":      {func(s *ops.DeviceInstallationSpec) { s.Image.Downloads = nil }, ReasonServiceInstallInputs},
		"two downloads": {func(s *ops.DeviceInstallationSpec) {
			s.Image.Downloads = append(s.Image.Downloads, s.Image.Downloads[0])
		}, ReasonServiceInstallInputs},
		"another download name": {func(s *ops.DeviceInstallationSpec) { s.Image.Downloads[0].Name = "image" }, ReasonServiceInstallInputs},
		"an http image": {func(s *ops.DeviceInstallationSpec) {
			s.Image.Downloads[0].Reference = strings.Replace(osReference(), "https:", "http:", 1)
		}, ReasonServiceInstallInputs},
		"a private store image": {func(s *ops.DeviceInstallationSpec) {
			s.Image.Downloads[0].Reference = "gs://fleet-images/talos/metal-amd64.raw@sha256:" + osDigestHex
		}, ""},
		"a private store image with a path out": {func(s *ops.DeviceInstallationSpec) {
			s.Image.Downloads[0].Reference = "gs://fleet-images/../metal-amd64.raw@sha256:" + osDigestHex
		}, ReasonServiceInstallInputs},
		"an OCI image": {func(s *ops.DeviceInstallationSpec) {
			s.Image.Downloads[0].Reference = "ghcr.io/example/os@sha256:" + osDigestHex
		}, ReasonServiceInstallInputs},
		"two target disks":  {func(s *ops.DeviceInstallationSpec) { s.TargetDisks = append(s.TargetDisks, "serial:OTHER") }, ReasonServiceInstallInputs},
		"a disk by name":    {func(s *ops.DeviceInstallationSpec) { s.TargetDisks = []string{"disk-0"} }, ReasonServiceInstallInputs},
		"an unknown serial": {func(s *ops.DeviceInstallationSpec) { s.TargetDisks = []string{"serial:OTHER"} }, ReasonTargetDisks},
		"the absent partners opt-in": {func(s *ops.DeviceInstallationSpec) {
			s.OverwriteMembersWithAbsentPartners = true
		}, ""},
	} {
		t.Run(name, func(t *testing.T) {
			spec := serviceInstallSpec(device)
			tc.mutate(&spec)
			refusal := checkServiceInstallation(context.Background(), &Admission{Operation: generated(spec), Device: device, Reader: reader})
			got := ""
			if refusal != nil {
				got = refusal.Reason
			}
			if got != tc.reason {
				t.Fatalf("reason = %q (%v), want %q", got, refusal, tc.reason)
			}
		})
	}
	t.Run("a fixed name set beside generateName", func(t *testing.T) {
		operation := generated(serviceInstallSpec(device))
		operation.Name = "alloc-x-install-0123456789ab"
		refusal := checkServiceInstallation(context.Background(), &Admission{Operation: operation, Device: device, Reader: reader})
		if refusal == nil || refusal.Reason != ReasonNameMismatch {
			t.Fatalf("refusal = %v", refusal)
		}
	})
	t.Run("a fixed name that starts with generateName", func(t *testing.T) {
		operation := generated(serviceInstallSpec(device))
		operation.Name = operation.GenerateName + "abcde"
		refusal := checkServiceInstallation(context.Background(), &Admission{Operation: operation, Device: device, Reader: reader})
		if refusal == nil || refusal.Reason != ReasonNameMismatch {
			t.Fatalf("refusal = %v", refusal)
		}
	})
	t.Run("allocations that cannot be read", func(t *testing.T) {
		refusal := checkServiceInstallation(context.Background(), &Admission{Operation: generated(serviceInstallSpec(device)), Device: device})
		if refusal == nil || refusal.Reason != ReasonHolderMismatch {
			t.Fatalf("refusal = %v", refusal)
		}
	})
	t.Run("a list of allocations that fails", func(t *testing.T) {
		failing := fake.NewClientBuilder().WithScheme(newScheme(t)).WithInterceptorFuncs(interceptor.Funcs{
			List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
				return errors.New("etcdserver: request timed out")
			},
		}).Build()
		refusal := checkServiceInstallation(context.Background(), &Admission{Operation: generated(serviceInstallSpec(device)), Device: device, Reader: failing})
		if refusal == nil || refusal.Reason != ReasonHolderMismatch || !refusal.Retry {
			t.Fatalf("refusal = %+v, want a retried %s", refusal, ReasonHolderMismatch)
		}
	})
	t.Run("a Device that is not Active", func(t *testing.T) {
		retired := copyOf(device)
		retired.Spec.Lifecycle = inventory.DeviceRetired
		refusal := checkServiceInstallation(context.Background(), &Admission{Operation: generated(serviceInstallSpec(device)), Device: retired, Reader: reader})
		if refusal == nil || refusal.Reason != ReasonDeviceNotActive {
			t.Fatalf("refusal = %v", refusal)
		}
	})
}

func TestAPIServerGeneratedName(t *testing.T) {
	long := strings.Repeat("a", 70)
	for name, tc := range map[string]struct {
		name, generateName string
		want               bool
	}{
		"an API server name":          {"server-shape-install-x7k2p", "server-shape-install-", true},
		"every alphabet character":    {"p-bcdfg", "p-", true},
		"digits from the alphabet":    {"p-24567", "p-", true},
		"a truncated long prefix":     {long[:58] + "z9z9z", long, true},
		"the untruncated long prefix": {long + "z9z9z", long, false},
		"a vowel":                     {"server-shape-install-abcde", "server-shape-install-", false},
		"a zero":                      {"server-shape-install-x7k20", "server-shape-install-", false},
		"an upper-case character":     {"server-shape-install-X7K2P", "server-shape-install-", false},
		"four characters":             {"server-shape-install-x7k2", "server-shape-install-", false},
		"six characters":              {"server-shape-install-x7k2pq", "server-shape-install-", false},
		"a longer fixed name":         {"server-shape-install-0123456789ab", "server-shape-install-", false},
		"another prefix":              {"alloc-x-install-x7k2p", "server-shape-install-", false},
		"the prefix alone":            {"server-shape-install-", "server-shape-install-", false},
	} {
		t.Run(name, func(t *testing.T) {
			if got := apiServerGeneratedName(tc.name, tc.generateName); got != tc.want {
				t.Fatalf("apiServerGeneratedName(%q, %q) = %t, want %t", tc.name, tc.generateName, got, tc.want)
			}
		})
	}
}

func TestInstallationRowsAndDeclarations(t *testing.T) {
	registry, err := DefaultRegistry()
	if err != nil {
		t.Fatal(err)
	}
	kind := registry.Kind("DeviceInstallation")
	if !kind.EvidenceRequired || kind.ProvesSuccess == nil {
		t.Fatal("an installation requires evidence and proves its success")
	}
	var staff []Rule
	for _, rule := range registry.Rules() {
		if rule.Kind == "DeviceInstallation" && rule.Creator == CreatorStaff {
			staff = append(staff, rule)
		}
	}
	if len(staff) != 1 || staff[0].Authority != AuthorityService || !slices.Equal(staff[0].Holders, []ops.HolderType{ops.HolderNone}) || staff[0].Naming != GeneratedName || staff[0].Queue {
		t.Fatalf("staff installation rows = %+v", staff)
	}
	for _, reason := range []string{ReasonServiceInstallInputs, ReasonDeviceNotActive, ReasonTargetDisks} {
		if !registry.Declared("DeviceInstallation", reason, RaisedByCoordinator) {
			t.Errorf("%s is not declared from the coordinator", reason)
		}
	}
	if !registry.Declared("DeviceInstallation", ReasonTargetDisks, RaisedByWorker) || !registry.Declared("DeviceWipe", ReasonTargetDisks, RaisedByWorker) {
		t.Error("workers still raise TargetDisksUnknown")
	}
	if registry.Declared("DeviceWipe", ReasonServiceInstallInputs, RaisedByCoordinator) {
		t.Error("a wipe declares no staff installation reason")
	}
}

func TestCustomerInstallRequiresConfirmedWindowClose(t *testing.T) {
	operation := &ops.DeviceInstallation{Spec: ops.DeviceInstallationSpec{HTTPSInstall: &ops.HTTPSInstallInput{}}}
	for _, step := range []ops.StepEvidence{{}, {Name: InstallWindowClosedStep}, {Name: "install-close failed; the window expires on its own", CompletedAt: metav1.Now()}} {
		err := proveInstallation(operation, &ops.InstallationEvidence{Steps: []ops.StepEvidence{step}})
		if err == nil || !strings.Contains(err.Error(), "confirmed install window closure") {
			t.Fatalf("step %+v: got %v", step, err)
		}
	}
}

func TestInstallationEvidenceBounds(t *testing.T) {
	kind := DeviceInstallationKind()
	provider := &ops.DeviceInstallation{Spec: ops.DeviceInstallationSpec{OperationEnvelope: ops.OperationEnvelope{Authority: allocated("alloc-a")}}}
	for name, tc := range map[string]struct {
		raw string
		ok  bool
	}{
		"a lab worker's steps":                      {`{"steps":[{"name":"write-image","completedAt":"2026-01-01T00:00:00Z"}]}`, true},
		"empty evidence":                            {`{}`, true},
		"an unknown field":                          {`{"steps":[],"extra":true}`, false},
		"a first-boot report with an unknown field": {`{"firstBoot":{"systemUUID":"a","rootDiskSerial":"b","imageDigest":"c","bootMode":"UEFI","reportedAt":"2026-01-01T00:00:00Z","from":"192.0.2.1","token":"x"}}`, false},
		"a first-boot report from no address":       {`{"firstBoot":{"systemUUID":"a","rootDiskSerial":"b","imageDigest":"c","bootMode":"UEFI","reportedAt":"2026-01-01T00:00:00Z","from":"nowhere"}}`, false},
		"an oversized first-boot field":             {`{"firstBoot":{"systemUUID":"` + strings.Repeat("a", 129) + `","rootDiskSerial":"b","imageDigest":"c","bootMode":"UEFI","reportedAt":"2026-01-01T00:00:00Z","from":"192.0.2.1"}}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := kind.Evidence(provider, []byte(tc.raw))
			if (err == nil) != tc.ok {
				t.Fatalf("err = %v, want ok %v", err, tc.ok)
			}
		})
	}
	t.Run("an installation from a Secret may carry a verified digest only in its form", func(t *testing.T) {
		device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server-secret"}}
		spec := serviceInstallSpec(device)
		spec.BootstrapSecretRef = &ops.BootstrapSecretReference{Name: "edge-worker-cloud-init"}
		fromSecret := &ops.DeviceInstallation{Spec: spec}
		without := &ops.DeviceInstallation{Spec: serviceInstallSpec(device)}
		digest := "sha256:" + strings.Repeat("ab", 32)
		for name, tc := range map[string]struct {
			operation *ops.DeviceInstallation
			raw       string
			ok        bool
		}{
			"no digest, as a failure before the installer's check": {fromSecret, `{}`, true},
			"a digest":                         {fromSecret, `{"installerVerifiedBootstrap":"` + digest + `"}`, true},
			"not a digest":                     {fromSecret, `{"installerVerifiedBootstrap":"verified"}`, false},
			"an upper-case digest":             {fromSecret, `{"installerVerifiedBootstrap":"` + strings.ToUpper(digest) + `"}`, false},
			"a digest with no bootstrap named": {without, `{"installerVerifiedBootstrap":"` + digest + `"}`, false},
		} {
			if _, err := kind.Evidence(tc.operation, []byte(tc.raw)); (err == nil) != tc.ok {
				t.Errorf("%s: err = %v, want ok %v", name, err, tc.ok)
			}
		}
	})
	t.Run("a provider install needs no first-boot report", func(t *testing.T) {
		if err := kind.ProvesSuccess(provider, []byte(`{}`)); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("a staff install without an admission snapshot proves nothing", func(t *testing.T) {
		device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server-nosnap"}}
		staff := &ops.DeviceInstallation{Spec: serviceInstallSpec(device)}
		evidence := firstBoot(ops.OperationStatus{Snapshot: &ops.DeviceSnapshot{SystemUUID: uid(3)}}, device)
		if err := kind.ProvesSuccess(staff, []byte(encode(t, evidence))); err == nil {
			t.Fatal("a staff install without a snapshot proved its success")
		}
		staff.Status.Snapshot = &ops.DeviceSnapshot{SystemUUID: strings.ToUpper(uid(3))}
		if err := kind.ProvesSuccess(staff, []byte(encode(t, evidence))); err == nil {
			t.Fatal("a staff install without admission and finish times proved its success")
		}
		reported := evidence.FirstBoot.ReportedAt.Time
		for name, tc := range map[string]struct {
			admitted, finished time.Time
			ok                 bool
		}{
			"reported between admission and finish": {reported.Add(-time.Hour), reported.Add(time.Minute), true},
			"reported at admission":                 {reported, reported, true},
			"reported within the clock skew":        {reported.Add(-time.Hour), reported.Add(-FirstBootClockSkew), true},
			"reported before admission":             {reported.Add(time.Second), reported.Add(time.Hour), false},
			"reported past the clock skew":          {reported.Add(-time.Hour), reported.Add(-FirstBootClockSkew - time.Second), false},
		} {
			admitted, finished := metav1.NewTime(tc.admitted), metav1.NewTime(tc.finished)
			staff.Status.AdmittedAt, staff.Status.FinishedAt = &admitted, &finished
			if err := kind.ProvesSuccess(staff, []byte(encode(t, evidence))); (err == nil) != tc.ok {
				t.Errorf("%s: err = %v, want ok %v", name, err, tc.ok)
			}
		}
	})
	t.Run("null evidence is refused for every installation", func(t *testing.T) {
		for _, raw := range []string{"null", " null\n"} {
			if _, err := kind.Evidence(provider, []byte(raw)); err == nil {
				t.Errorf("%q accepted", raw)
			}
		}
	})
}

func TestServiceInstallRefusalsStateTheFix(t *testing.T) {
	reader := fake.NewClientBuilder().WithScheme(newScheme(t)).Build()
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server-shape"}, Spec: inventory.DeviceSpec{Identity: inventory.DeviceIdentity{SystemUUID: uid(9)}}}
	device.Status.Discovery = &inventory.DeviceDiscovery{Inventory: &inventory.ObservedInventory{Systems: []inventory.ObservedSystem{{ID: "System-1", UUID: uid(9), Storage: harnessStorage(device)}}}}
	unpinned := strings.TrimSuffix(osReference(), "@sha256:"+osDigestHex)
	for name, tc := range map[string]struct {
		mutate func(*ops.DeviceInstallationSpec)
		want   []string
	}{
		"httpsInstall on a staff installation": {func(s *ops.DeviceInstallationSpec) {
			s.HTTPSInstall = &ops.HTTPSInstallInput{BootMACAddress: "02:00:00:00:00:01"}
		}, []string{"boot MAC from the Device interface spec.bootInterface names", "omit spec.httpsInstall"}},
		"an image reference with no digest": {func(s *ops.DeviceInstallationSpec) {
			s.Image.Downloads[0].Reference = unpinned
		}, []string{"must end in @sha256:<the image digest>", "such as @" + imageDigest + " from spec.image.digest"}},
		"an image reference with a short digest": {func(s *ops.DeviceInstallationSpec) {
			s.Image.Downloads[0].Reference = unpinned + "@sha256:beef"
		}, []string{"must end in @sha256:<the image digest>", "such as @" + imageDigest}},
		"an image reference with no digest and no image digest": {func(s *ops.DeviceInstallationSpec) {
			s.Image.Downloads[0].Reference = unpinned
			s.Image.Digest = ""
		}, []string{"must end in @sha256:<the image digest>"}},
		"two target disks": {func(s *ops.DeviceInstallationSpec) {
			s.TargetDisks = append(s.TargetDisks, "serial:OTHER")
		}, []string{"exactly one target disk, as serial:<drive serial>"}},
	} {
		t.Run(name, func(t *testing.T) {
			spec := serviceInstallSpec(device)
			tc.mutate(&spec)
			refusal := checkServiceInstallation(context.Background(), &Admission{Operation: generated(spec), Device: device, Reader: reader})
			if refusal == nil || refusal.Reason != ReasonServiceInstallInputs {
				t.Fatalf("refusal = %v, want %s", refusal, ReasonServiceInstallInputs)
			}
			for _, want := range tc.want {
				if !strings.Contains(refusal.Message, want) {
					t.Errorf("message %q does not contain %q", refusal.Message, want)
				}
			}
		})
	}
	t.Run("the reference is not echoed", func(t *testing.T) {
		spec := serviceInstallSpec(device)
		spec.Image.Downloads[0].Reference = "https://user:s3cret@images.example/os.raw?sig=token"
		_, _, err := ServiceInstallImage(spec)
		if err == nil || strings.Contains(err.Error(), "s3cret") || strings.Contains(err.Error(), "token") {
			t.Fatalf("err = %v", err)
		}
	})
	t.Run("an @ in the path does not hide a digest that is present", func(t *testing.T) {
		spec := serviceInstallSpec(device)
		spec.Image.Downloads[0].Reference = "https://images.example/a@b.raw@sha256:" + osDigestHex
		_, digest, err := ServiceInstallImage(spec)
		if err != nil && strings.Contains(err.Error(), "must end in @sha256") {
			t.Fatalf("err = %v", err)
		}
		if err == nil && digest != "sha256:"+osDigestHex {
			t.Fatalf("digest = %s", digest)
		}
	})
	t.Run("no image digest to suggest", func(t *testing.T) {
		spec := serviceInstallSpec(device)
		spec.Image.Downloads[0].Reference = unpinned
		spec.Image.Digest = "latest"
		_, _, err := ServiceInstallImage(spec)
		if err == nil || strings.Contains(err.Error(), "such as") {
			t.Fatalf("err = %v", err)
		}
	})
}

func TestBootInterfaceRefusalListsTheDeviceInterfaces(t *testing.T) {
	device := &inventory.Device{Spec: inventory.DeviceSpec{Interfaces: []inventory.Interface{
		{Name: "eth0", MACAddress: "02:00:00:00:00:01"},
		{Name: "eth1", MACAddress: "02:00:00:00:00:02"},
		{Name: "bmc"},
	}}}
	refusal := checkNetworkBoot(context.Background(), &Admission{Device: device}, "DeviceInstallation", "NIC.Slot.1-1", nil)
	if refusal == nil || refusal.Reason != ReasonBootInterfaceUnknown {
		t.Fatalf("refusal = %v", refusal)
	}
	for _, want := range []string{`"NIC.Slot.1-1"`, `spec.bootInterface names one of the Device's spec.interfaces`, `"eth0", "eth1"`} {
		if !strings.Contains(refusal.Message, want) {
			t.Errorf("message %q does not contain %q", refusal.Message, want)
		}
	}
	if strings.Contains(refusal.Message, `"bmc"`) {
		t.Errorf("message %q lists an interface with no MAC address", refusal.Message)
	}
	if checkNetworkBoot(context.Background(), &Admission{Device: device}, "DeviceInstallation", "eth1", nil) != nil {
		t.Fatal("a named interface with a MAC address was refused")
	}
	empty := checkNetworkBoot(context.Background(), &Admission{Device: &inventory.Device{}}, "DeviceInstallation", "eth0", nil)
	if empty == nil || !strings.Contains(empty.Message, "no interface with a MAC address") {
		t.Fatalf("refusal = %v", empty)
	}
}

func TestNewRefusalMessagesFitStatus(t *testing.T) {
	const maxMessage = 1024
	long := func(r rune) string { return strings.Repeat(string(r), 63) }
	var interfaces []inventory.Interface
	for i := range 32 {
		interfaces = append(interfaces, inventory.Interface{Name: fmt.Sprintf("%02d", i) + long('\x01')[2:], MACAddress: fmt.Sprintf("02:00:00:00:00:%02x", i)})
	}
	refusal := checkNetworkBoot(context.Background(), &Admission{Device: &inventory.Device{Spec: inventory.DeviceSpec{Interfaces: interfaces}}}, "DeviceInstallation", long('\x01'), nil)
	if refusal == nil || len([]rune(refusal.Message)) > maxMessage {
		t.Fatalf("interface refusal is %d runes: %v", len([]rune(refusal.Message)), refusal)
	}
	if !strings.Contains(refusal.Message, "more") {
		t.Errorf("message %q does not say more interfaces exist", refusal.Message)
	}
	plain := make([]inventory.Interface, 32)
	for i := range plain {
		plain[i] = inventory.Interface{Name: fmt.Sprintf("%02d", i) + long('n')[2:], MACAddress: fmt.Sprintf("02:00:00:00:00:%02x", i)}
	}
	refusal = checkNetworkBoot(context.Background(), &Admission{Device: &inventory.Device{Spec: inventory.DeviceSpec{Interfaces: plain}}}, "DeviceInstallation", long('x'), nil)
	if refusal == nil || len([]rune(refusal.Message)) > maxMessage || !strings.Contains(refusal.Message, "and 24 more") {
		t.Fatalf("interface refusal is %d runes: %v", len([]rune(refusal.Message)), refusal)
	}
	tags := make([]inventory.Interface, 32)
	for i := range tags {
		tags[i] = inventory.Interface{Name: fmt.Sprintf("%02d", i) + strings.Repeat("\u0080", 61), MACAddress: fmt.Sprintf("02:00:00:00:00:%02x", i)}
	}
	refusal = checkNetworkBoot(context.Background(), &Admission{Device: &inventory.Device{Spec: inventory.DeviceSpec{Interfaces: tags}}}, "DeviceInstallation", strings.Repeat("\U000E0001", 63), nil)
	if refusal == nil || len([]rune(refusal.Message)) > maxMessage || strings.Contains(refusal.Message, "are and") {
		t.Fatalf("interface refusal is %d runes: %v", len([]rune(refusal.Message)), refusal)
	}
	refusal = checkNetworkBoot(context.Background(), &Admission{Device: &inventory.Device{}}, "DeviceInstallation", strings.Repeat("\U000E0001", 63), nil)
	if refusal == nil || len([]rune(refusal.Message)) > maxMessage {
		t.Fatalf("interface refusal: %v", refusal)
	}
	if got := interfaceList([]string{strings.Repeat("x", maxListedInterfaceBytes+1), "y"}); got != "2 interfaces" {
		t.Errorf("interfaceList = %q", got)
	}
	for _, reference := range []string{strings.Repeat("\x01", 512), strings.Repeat(`\`, 512)} {
		spec := ops.DeviceInstallationSpec{Image: ops.ImageInput{Digest: imageDigest, Downloads: []ops.DownloadInput{{Name: "os", Reference: reference}}}}
		_, _, err := ServiceInstallImage(spec)
		if err == nil || len([]rune(err.Error())) > maxMessage {
			t.Fatalf("image refusal: %v", err)
		}
	}
	spec := ops.DeviceInstallationSpec{HTTPSInstall: &ops.HTTPSInstallInput{}, TargetDisks: []string{"serial:A", "serial:B"}}
	if _, err := ServiceInstallSerial(spec); err == nil || len([]rune(err.Error())) > maxMessage {
		t.Fatalf("serial refusal: %v", err)
	}
}

func TestInstallationReadsThatFailWaitInsteadOfFailing(t *testing.T) {
	scheme := newScheme(t)
	unavailable := errors.New("etcdserver: request timed out")
	failing := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
			return unavailable
		},
		List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
			return unavailable
		},
	}).Build()
	empty := fake.NewClientBuilder().WithScheme(scheme).Build()
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server-reads", Namespace: "default", UID: "device-reads"}, Spec: inventory.DeviceSpec{Identity: inventory.DeviceIdentity{SystemUUID: uid(9)}}}
	device.Status.Discovery = &inventory.DeviceDiscovery{TLS: &inventory.ObservedTLS{PublicKeySHA256: strings.Repeat("ab", 32)}}

	httpsInstall := func() *ops.DeviceInstallation {
		spec := serviceInstallSpec(device)
		spec.OperationEnvelope = envelope(device, providerUser, allocated("alloc-reads"))
		spec.HTTPSInstall = &ops.HTTPSInstallInput{BootMACAddress: "02:00:00:00:00:01"}
		return &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Name: InstallationName("alloc-reads", uid(7)), Namespace: "default", Labels: map[string]string{ops.LabelInstallationUID: uid(7)}}, Spec: spec}
	}
	sealedInstall := func() *ops.DeviceInstallation {
		return &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Name: InstallationName("alloc-reads", uid(8)), Namespace: "default"}, Spec: ops.DeviceInstallationSpec{
			OperationEnvelope: envelope(device, providerUser, allocated("alloc-reads")),
			Image:             ops.ImageInput{Name: "debian-12", Digest: imageDigest}, Bootstrap: &ops.SealedInput{Ref: "seed", Digest: imageDigest}, BootInterface: "primary", Delivery: ops.DeliveryInput{Method: ops.DeliveryNetworkBoot},
		}}
	}
	installation := DeviceInstallationKind()
	for name, tc := range map[string]struct {
		check  func(client.Reader) *Refusal
		reason string
	}{
		"the allocation of an HTTPS install": {func(reader client.Reader) *Refusal {
			return checkAllocationHTTPSInstall(context.Background(), &Admission{Operation: httpsInstall(), Device: device, Reader: reader})
		}, ReasonHolderMismatch},
		"the sealed bootstrap payload": {func(reader client.Reader) *Refusal {
			return installation.Check(context.Background(), &Admission{Operation: sealedInstall(), Device: device, Reader: reader})
		}, ReasonBootstrapUnavailable},
		"the other Devices for the BMC key": {func(reader client.Reader) *Refusal {
			return (&Coordinator{Client: reader.(client.Client)}).sharedKey(context.Background(), device)
		}, ReasonSharedPublicKey},
	} {
		t.Run(name, func(t *testing.T) {
			if refusal := tc.check(failing); refusal == nil || refusal.Reason != tc.reason || !refusal.Retry {
				t.Fatalf("a read that failed: refusal = %+v, want a retried %s", refusal, tc.reason)
			}
			if name == "the other Devices for the BMC key" {
				return
			}
			if refusal := tc.check(empty); refusal == nil || refusal.Reason != tc.reason || refusal.Retry {
				t.Fatalf("an object that does not exist: refusal = %+v, want a final %s", refusal, tc.reason)
			}
		})
	}
}

func TestOnlyAStaffInstallationOverwritesMembersWithAbsentPartners(t *testing.T) {
	kind := DeviceInstallationKind()
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "server-partners"}, Spec: inventory.DeviceSpec{Identity: inventory.DeviceIdentity{SystemUUID: uid(9)}}}
	allocation := serviceInstallSpec(device)
	allocation.Authority = ops.Authority{AllocationRef: &ops.LocalReference{Name: "alloc-partners"}}
	allocation.HTTPSInstall = &ops.HTTPSInstallInput{BootMACAddress: "02:00:00:00:00:01"}
	allocation.OverwriteMembersWithAbsentPartners = true
	refusal := kind.Check(context.Background(), &Admission{Device: device, Operation: &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Name: InstallationName("alloc-partners", "request-1"), Namespace: "default"}, Spec: allocation}})
	if refusal == nil || refusal.Reason != ReasonServiceInstallInputs || !strings.Contains(refusal.Message, "only a staff installation") {
		t.Fatalf("an allocation's installation with the opt-in: refusal = %+v", refusal)
	}
	for _, delivery := range []ops.DeliveryInput{{Method: ops.DeliveryVirtualMedia}, virtualMedia, {}} {
		for who, authority := range map[string]ops.Authority{"staff": serviceInstallSpec(device).Authority, "allocation": allocation.Authority} {
			spec := serviceInstallSpec(device)
			spec.Authority, spec.Delivery, spec.OverwriteMembersWithAbsentPartners = authority, delivery, true
			if authority.AllocationRef != nil {
				spec.HTTPSInstall = allocation.HTTPSInstall
			}
			name := InstallationName("alloc-partners", "request-1")
			if authority.AllocationRef == nil {
				name = "install-partners"
			}
			refusal := kind.Check(context.Background(), &Admission{Device: device, Operation: &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Spec: spec}})
			want := "only a network boot installation"
			if authority.AllocationRef != nil {
				want = "only a staff installation"
			}
			if refusal == nil || !strings.Contains(refusal.Message, want) {
				t.Errorf("%s with delivery %q and the opt-in: refusal = %+v; want %q", who, delivery.Method, refusal, want)
			}
		}
	}
	staff := serviceInstallSpec(device)
	optedIn := staff
	optedIn.OverwriteMembersWithAbsentPartners = true
	for _, test := range []struct {
		name     string
		spec     ops.DeviceInstallationSpec
		evidence string
		ok       bool
	}{
		{"opted in and recorded", optedIn, `{"overwriteMembersWithAbsentPartners":true}`, true},
		{"opted in and not recorded", optedIn, `{}`, true},
		{"recorded without the opt-in", staff, `{"overwriteMembersWithAbsentPartners":true}`, false},
	} {
		t.Run(test.name, func(t *testing.T) {
			if _, err := kind.Evidence(&ops.DeviceInstallation{Spec: test.spec}, []byte(test.evidence)); test.ok != (err == nil) {
				t.Fatalf("err = %v", err)
			}
		})
	}
}
