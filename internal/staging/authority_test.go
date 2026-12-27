package staging

import (
	"context"
	"errors"
	"reflect"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

var (
	recordedSynthetic = fleetv1.AllocationAuthority{Principal: "synthetic-staging:consumer-example", Decision: "synthetic-staging:default/recorded"}
	recordedPhysical  = fleetv1.AllocationAuthority{Principal: "physical-manager:consumer-example", Decision: "physical-manager:default/recorded"}
)

// TestAnAllocationRecordsWhichManagerMadeIt requires a physical allocation to
// record a physical principal and decision, and a simulated one to keep the
// synthetic values. Neither names the Machine's creator, which the handler
// cannot tell was verified.
func TestAnAllocationRecordsWhichManagerMadeIt(t *testing.T) {
	for name, test := range map[string]struct {
		physical bool
		want     fleetv1.AllocationAuthority
	}{
		"physical":  {true, recordedPhysical},
		"simulated": {false, recordedSynthetic},
	} {
		t.Run(name, func(t *testing.T) {
			s := startStack(t)
			s.server(1)
			handler := s.handler()
			handler.ServePower = test.physical
			claim := &fleetv1.Machine{Spec: fleetv1.MachineSpec{MachineClassRef: fleetv1.LocalReference{Name: className}, MachineProfileRef: fleetv1.LocalReference{Name: profileName},
				LocationRef: fleetv1.LocalReference{Name: locationName}, Creator: &fleetv1.MachineCreator{Username: "alice@example.com", UID: "alice-uid"}}}
			claim.Namespace, claim.Name = "default", "recorded"
			s.createIn(s.public, claim)
			drive(t, s.ctx, handler, consumerProject, claim, 2)
			record, err := s.allocator.Get(s.ctx, machineIdentity(consumerProject, claim))
			if err != nil || record == nil {
				t.Fatalf("allocation = %v, %v", record, err)
			}
			if record.Spec.Authority != test.want {
				t.Fatalf("authority = %+v, want %+v", record.Spec.Authority, test.want)
			}
		})
	}
}

// TestAnAllocationOutlivesTheManagerThatRecordedIt stores an allocation with
// one manager's authority and lets a manager that records the other bind and
// release it. "stored before" is an allocation already on a physical server
// when the manager is upgraded; "stored after" is an older manager beside a
// newer one. The spec must never change, and no second allocation may appear.
func TestAnAllocationOutlivesTheManagerThatRecordedIt(t *testing.T) {
	for name, test := range map[string]struct {
		makerPhysical bool
		want          fleetv1.AllocationAuthority
	}{
		"stored before": {false, recordedSynthetic},
		"stored after":  {true, recordedPhysical},
	} {
		t.Run(name, func(t *testing.T) {
			s := startStack(t)
			device := s.server(1)
			s.server(2)
			claim := s.claim("recorded")

			// The first manager stops right after it stored the allocation,
			// so the server is not bound yet.
			watching, err := client.NewWithWatch(s.config, client.Options{Scheme: stackScheme(t)})
			if err != nil {
				t.Fatal(err)
			}
			stopped := errors.New("the manager stopped")
			first := *s.allocator
			first.Provider = interceptor.NewClient(watching, interceptor.Funcs{Create: func(ctx context.Context, c client.WithWatch, object client.Object, opts ...client.CreateOption) error {
				if err := c.Create(ctx, object, opts...); err != nil {
					return err
				}
				return stopped
			}})
			maker := s.handler()
			maker.Allocator, maker.ServePower = &first, test.makerPhysical
			drive(t, s.ctx, maker, consumerProject, claim, 1)
			if out := maker.ReconcileEvent(s.ctx, projectRequest(consumerProject, claim)); !errors.Is(out.RetryError, stopped) {
				t.Fatalf("outcome = %v, want the manager to stop after the create", out.RetryError)
			}
			stored, err := s.allocator.Get(s.ctx, machineIdentity(consumerProject, claim))
			if err != nil || stored == nil || stored.Status.Phase == fleetv1.AllocationActive {
				t.Fatalf("stored allocation = %+v, %v", stored, err)
			}
			if stored.Spec.Authority != test.want {
				t.Fatalf("authority = %+v, want %+v", stored.Spec.Authority, test.want)
			}

			unchanged := func(phase string) {
				t.Helper()
				var all fleetv1.MachineAllocationList
				if err := s.admin.List(s.ctx, &all, client.InNamespace(providerNamespace)); err != nil {
					t.Fatal(err)
				}
				if len(all.Items) != 1 || all.Items[0].UID != stored.UID || !reflect.DeepEqual(all.Items[0].Spec, stored.Spec) || all.Items[0].Status.Phase != phase {
					t.Fatalf("allocations = %+v, want only %+v, %s", all.Items, stored.Spec, phase)
				}
			}
			other := s.handler()
			other.ServePower = !test.makerPhysical
			drive(t, s.ctx, other, consumerProject, claim, 2)
			assertPhase(t, s.get(claim), "Ready")
			unchanged(fleetv1.AllocationActive)
			// Its first manager finds it bound and leaves it so.
			maker.Allocator = s.allocator
			drive(t, s.ctx, maker, consumerProject, claim, 1)
			unchanged(fleetv1.AllocationActive)
			bound := stored.Spec.DeviceRef.Name
			if holder := s.custody(bound).Spec.Holder; holder.AllocationRef == nil || holder.AllocationRef.Name != stored.Name {
				t.Fatalf("holder of %s = %+v (first server %s)", bound, holder, device.Name)
			}

			if err := s.public.Delete(s.ctx, s.get(claim)); err != nil {
				t.Fatal(err)
			}
			s.until("the Machine is released", func() bool {
				if out := other.ReconcileEvent(s.ctx, projectRequest(consumerProject, claim)); out.RetryError != nil {
					t.Logf("release: %v", out.RetryError)
				}
				return apierrors.IsNotFound(s.public.Get(s.ctx, client.ObjectKeyFromObject(claim), &fleetv1.Machine{}))
			})
			wipe := &ops.DeviceWipe{}
			if err := s.admin.Get(s.ctx, client.ObjectKey{Namespace: providerNamespace, Name: custody.WipeName(stored.Name, 1)}, wipe); err != nil || wipe.Status.Phase != ops.PhaseSucceeded {
				t.Fatalf("wipe = %+v, %v", wipe.Status, err)
			}
			unchanged(fleetv1.AllocationReleased)
		})
	}
}
