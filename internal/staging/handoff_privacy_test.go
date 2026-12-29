package staging

import (
	"context"
	"encoding/json"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/cleaning"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/manager"
	"go.datum.net/fleet/internal/site"
	"go.datum.net/fleet/internal/site/simwork"
)

type provenWipe struct{ simwork.Wipe }

func (k provenWipe) Run(ctx context.Context, work *site.Work) (any, error) {
	result, err := k.Wipe.Run(ctx, work)
	if err != nil {
		return nil, err
	}
	var spec ops.DeviceWipeSpec
	if err := json.Unmarshal(work.Inputs, &spec); err != nil {
		return nil, err
	}
	evidence := result.(ops.WipeEvidence)
	for _, drive := range spec.Drives {
		evidence.Drives = append(evidence.Drives, ops.DriveWipeEvidence{Name: drive.Name, SerialNumber: drive.SerialNumber, CapacityBytes: drive.CapacityBytes,
			Method: ops.MethodOverwrite, Verify: ops.VerifyFull, OverwrittenBytes: drive.CapacityBytes, VerifiedBytes: drive.CapacityBytes})
	}
	return evidence, nil
}

// TestARefusedInstallationNamesNoOtherCustomersServer refuses a customer's
// installation, and a Machine, because of what another customer's server or
// allocation shows. What the customer reads names none of it. The log does.
func TestARefusedInstallationNamesNoOtherCustomersServer(t *testing.T) {
	const otherAllocation, drive = "allocation-of-another-customer", "EXAMPLE-MOVED-DRIVE"
	for _, test := range []struct {
		name     string
		wiped    bool
		free     bool
		admitted bool
		reason   string
	}{
		{name: "a drive was used in another server while the Machine held this one", wiped: true, reason: "was used elsewhere"},
		{name: "a drive was used in another server before the Machine was created", wiped: true, free: true},
		{name: "a drive was used in another server once the installation was admitted", wiped: true, admitted: true},
		{name: "another allocation had the server", reason: "must be wiped"},
		{name: "another allocation had the server before the Machine was created", free: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			s := startStack(t)
			logged := s.logs()
			s.kinds["DeviceWipe"] = provenWipe{}
			device := s.server(1)
			other := s.record(2, "claim-another")
			storage := cleaning.StorageOf(device)
			storage.Drives[0].CapacityBytes, storage.Drives[0].SerialNumber = httpsboot.DefaultMinDiskBytes, drive
			if err := s.admin.Status().Update(s.ctx, device); err != nil {
				t.Fatal(err)
			}
			capacity := s.capacity(device.Name)
			capacity.Spec.HTTPSInstall = &fleetv1.HTTPSInstallTarget{BootInterface: device.Spec.Interfaces[0].Name, TargetDiskSerial: drive}
			if err := s.admin.Update(s.ctx, capacity); err != nil {
				t.Fatal(err)
			}
			i := s.installer()
			i.publishHTTPSImage(imageName)
			coordinator := s.loop.Coordinator
			private := []string{otherAllocation, other.Name}
			if test.wiped {
				earlier := i.bound("earlier")
				held, err := s.allocator.Get(s.ctx, machineIdentity(consumerProject, earlier))
				if err != nil || held == nil {
					t.Fatalf("the earlier allocation = %v, %v", held, err)
				}
				private = append(private, held.Name, drive)
				if err := i.public.Delete(s.ctx, earlier); err != nil {
					t.Fatal(err)
				}
				s.until("the earlier Machine is released", func() bool {
					_ = i.handler.Handler.ReconcileEvent(s.ctx, projectRequest(consumerProject, earlier))
					return apierrors.IsNotFound(i.public.Get(s.ctx, client.ObjectKeyFromObject(earlier), &fleetv1.Machine{}))
				})
			} else {
				s.allocator.UnverifiedHandoff, coordinator.Config.UnverifiedHandoff = true, true
			}
			s.allocator.PhysicalHTTPS = true
			spoil := func() {
				t.Helper()
				if !test.wiped {
					record := &fleetv1.MachineAllocation{ObjectMeta: metav1.ObjectMeta{Name: otherAllocation, Namespace: providerNamespace}}
					own := &fleetv1.MachineAllocationList{}
					if err := s.admin.List(s.ctx, own, client.InNamespace(providerNamespace)); err != nil {
						t.Fatal(err)
					}
					if len(own.Items) != 0 {
						record.Spec, record.Labels = own.Items[0].Spec, own.Items[0].Labels
						s.create(record)
						record.Status.Phase = fleetv1.AllocationReleased
						if err := s.admin.Status().Update(s.ctx, record); err != nil {
							t.Fatal(err)
						}
						return
					}
					if err := coordinator.Claim(s.ctx, device.Name, device.UID, otherAllocation); err != nil {
						t.Fatal(err)
					}
					state := s.custody(device.Name)
					state.Spec.Holder, state.Spec.Fence = ops.Holder{Type: ops.HolderNone}, state.Spec.Fence+1
					if err := s.admin.Update(s.ctx, state); err != nil {
						t.Fatal(err)
					}
					return
				}
				if err := coordinator.Claim(s.ctx, other.Name, other.UID, otherAllocation); err != nil {
					t.Fatal(err)
				}
				if err := s.admin.Get(s.ctx, client.ObjectKeyFromObject(other), other); err != nil {
					t.Fatal(err)
				}
				other.Status.Discovery.Inventory.Systems[0].Storage.Drives[0].SerialNumber = drive
				other.Status.Discovery.Inventory.ObservedAt = metav1.NewTime(time.Now().Add(time.Minute))
				if err := s.admin.Status().Update(s.ctx, other); err != nil {
					t.Fatal(err)
				}
			}
			secret := func(object client.Object) {
				t.Helper()
				read, err := json.Marshal(object)
				if err != nil {
					t.Fatal(err)
				}
				for _, name := range private {
					if strings.Contains(strings.ToLower(string(read)), strings.ToLower(name)) {
						t.Errorf("the customer reads %q in %s", name, read)
					}
				}
			}
			if test.free {
				spoil()
				machine := i.bound("next")
				if bound := apiMeta.FindStatusCondition(machine.Status.Conditions, "Bound"); bound == nil || bound.Status != metav1.ConditionFalse || bound.Reason != "InsufficientCapacity" {
					t.Fatalf("Bound = %+v", bound)
				}
				secret(machine)
				return
			}
			machine := i.bound("next")
			if bound := apiMeta.FindStatusCondition(machine.Status.Conditions, "Bound"); bound == nil || bound.Status != metav1.ConditionTrue {
				t.Fatalf("Bound = %+v", bound)
			}
			said := func(want string) {
				t.Helper()
				if said := strings.ToLower(logged.String()); !strings.Contains(said, otherAllocation) || test.wiped && !strings.Contains(said, strings.ToLower(drive)) {
					t.Errorf("%s does not say why: %s", want, said)
				}
			}
			operation := func() *ops.DeviceInstallation {
				t.Helper()
				made := i.operations()
				if len(made) != 1 {
					t.Fatalf("%d operations, want one", len(made))
				}
				return &made[0]
			}
			if !test.admitted {
				spoil()
			}
			installation := i.ask(machine, imageName, "")
			if test.admitted {
				i.reconcile(installation)
				if err := s.loop.Settle(s.ctx, device.Name); err != nil {
					t.Fatal(err)
				}
				spoil()
				err := s.loop.Courier.Deliver(s.ctx, device.Name)
				if err == nil {
					t.Fatal("the installation was sent to the site")
				}
				logged.add(err.Error())
				said("the refused dispatch")
				if err := s.loop.Settle(s.ctx, device.Name); err != nil {
					t.Fatal(err)
				}
				i.reconcile(installation)
				if status := operation().Status; status.Phase != ops.PhaseAdmitted {
					t.Fatalf("the operation = %+v", status)
				}
				private = slices.DeleteFunc(private, func(name string) bool { return name == drive })
				secret(&ops.DeviceInstallation{Status: operation().Status})
				secret(i.current(installation))
				secret(i.getIn(i.public, machine))
				return
			}
			s.until("the installation ends", func() bool {
				i.reconcile(installation)
				return i.current(installation).Status.Phase == InstallationFailed
			})
			ended := i.current(installation)
			ready := apiMeta.FindStatusCondition(ended.Status.Conditions, "Ready")
			if ready == nil || ready.Reason != custody.ReasonTargetDisks || !strings.Contains(ready.Message, test.reason) {
				t.Fatalf("Ready = %+v, want %s saying %q", ready, custody.ReasonTargetDisks, test.reason)
			}
			if message := operation().Status.Message; !strings.Contains(message, test.reason) || !strings.Contains(ready.Message, "Nothing was installed.") {
				t.Errorf("the operation says %q and the Installation %q", message, ready.Message)
			}
			secret(&ops.DeviceInstallation{Status: ops.OperationStatus{Reason: operation().Status.Reason, Message: operation().Status.Message}})
			secret(ended)
			secret(i.getIn(i.public, machine))
			said("the log")
		})
	}
}

// logLines is what the code under test logged.
type logLines struct {
	mu    sync.Mutex
	lines strings.Builder
}

func (l *logLines) add(line string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.lines.WriteString(line + "\n")
}

func (l *logLines) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.lines.String()
}

// logs collects what is logged under the stack's context from now on.
func (s *stack) logs() *logLines {
	logged := &logLines{}
	s.ctx = ctrllog.IntoContext(s.ctx, funcr.New(func(_, args string) { logged.add(args) }, funcr.Options{}))
	return logged
}

func (i *installer) publishHTTPSImage(name string) {
	i.t.Helper()
	i.create(&fleetv1.MachineImage{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: providerNamespace}, Spec: fleetv1.MachineImageSpec{
		Availability: fleetv1.ImageAvailable,
		Definition: &fleetv1.ImageDefinition{DisplayName: imageDisplayName, BuildDate: imageBuildDate, Family: "example-linux", Version: "1.2", Architecture: "amd64", FirmwareModes: []string{fleetv1.FirmwareUEFI}, Digest: imageDigest,
			HTTPSInstall: &fleetv1.HTTPSInstallArtifacts{OSReference: "https://images.example/os.raw@sha256:" + strings.Repeat("b", 64)}},
	}})
	if err := i.handler.Images.Publish(i.ctx, i.admin, manager.ProjectConsumer(consumerProject, i.public), "default", name); err != nil {
		i.t.Fatal(err)
	}
}
