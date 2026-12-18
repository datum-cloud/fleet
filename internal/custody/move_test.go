package custody

import (
	"fmt"
	"strings"
	"testing"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
)

func TestAdmissionRecordsTheSiteAndRaisesTheFenceAcrossAMove(t *testing.T) {
	e := startEnv(t)
	device := e.verified("server-moved", uid(787), fmt.Sprintf("%064x", 787))
	var last int64
	for index, cell := range []string{"cell-a", "cell-b", "cell-a"} {
		e.sites.mu.Lock()
		e.sites.serving[device.Name] = []string{cell}
		e.sites.mu.Unlock()
		e.staffOp(device, string(rune('a'+index)))
		e.settle(device.Name)
		active := e.custody(device.Name).Spec.ActiveOperation
		if active == nil || active.Site != cell || active.Fence <= last {
			t.Fatalf("at %s after fence %d, the active operation = %+v", cell, last, active)
		}
		last = active.Fence
		e.sites.mu.Lock()
		e.sites.fences[cell+"/"+device.Name] = last
		e.sites.mu.Unlock()
		if err := e.result(device.Name, ops.PhaseFailed, ""); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
	}
}

func (s *fakeSites) serve(device string, placing bool, cells ...string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.placing, s.serving[device] = placing, cells
}

func TestAnOperationWaitsUntilASiteServesTheDevice(t *testing.T) {
	e := startEnv(t)
	kinds := map[string]func(*env, *inventory.Device) ops.Operation{
		"power": func(e *env, device *inventory.Device) ops.Operation {
			return e.staffPower(device, ops.PowerForceOff, device.Spec.Identity.SystemUUID)
		},
		"disk wipe": func(e *env, device *inventory.Device) ops.Operation {
			e.discover(device, device.Status.Discovery.TLS.PublicKeySHA256, e.clock.Now())
			allocation := "alloc-" + device.Name
			e.allocation(device, allocation, metal.AllocationActive)
			if err := e.coord.Claim(e.ctx, device.Name, device.UID, allocation); err != nil {
				t.Fatal(err)
			}
			if err := e.coord.BeginRelease(e.ctx, device.Name, allocation); err != nil {
				t.Fatal(err)
			}
			return e.wipe(device, allocation, 1)
		},
		"install": func(e *env, device *inventory.Device) ops.Operation {
			allocation := "alloc-" + device.Name
			e.allocation(device, allocation, metal.AllocationActive)
			if err := e.coord.Claim(e.ctx, device.Name, device.UID, allocation); err != nil {
				t.Fatal(err)
			}
			return e.installation(device, allocation, uid(702))
		},
		"BMC reset": func(e *env, device *inventory.Device) ops.Operation { return e.bmcReset(bmcResetSpec(device)) },
	}
	n := 1790
	for name, create := range kinds {
		n++
		device, _ := e.powered(n)
		t.Run(name+" waits and is admitted once placed", func(t *testing.T) {
			e := e.sub(t)
			e.sites.serve(device.Name, true)
			operation := create(e, device)
			e.settle(device.Name)
			e.requirePhase(operation, ops.PhasePending, ReasonDeviceUnplaced)
			if active := e.custody(device.Name).Spec.ActiveOperation; active != nil {
				t.Fatalf("admitted with no site: %+v", active)
			}
			outcome, err := e.coord.Reconcile(e.ctx, device.Name)
			if err != nil || outcome.WaitingForSite != 1 || outcome.WaitingSince.Before(operation.GetCreationTimestamp().Time) {
				t.Fatalf("waiting outcome = %+v, %v", outcome, err)
			}
			e.sites.serve(device.Name, true, "cell-a")
			e.settle(device.Name)
			if active := e.custody(device.Name).Spec.ActiveOperation; active == nil || active.Name != operation.GetName() || active.Site != "cell-a" {
				t.Fatalf("active = %+v, want %s at cell-a", active, operation.GetName())
			}
			if outcome, err := e.coord.Reconcile(e.ctx, device.Name); err != nil || outcome.WaitingForSite != 0 || !outcome.WaitingSince.IsZero() {
				t.Fatalf("placed outcome = %+v, %v", outcome, err)
			}
		})
	}

	t.Run("a Device that static routing gives no site is admitted as before", func(t *testing.T) {
		e := e.sub(t)
		device, _ := e.powered(1795)
		e.sites.serve(device.Name, false)
		operation := e.staffPower(device, ops.PowerForceOff, device.Spec.Identity.SystemUUID)
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseAdmitted, "")
	})

	t.Run("a running operation ends while its Device is unplaced", func(t *testing.T) {
		e := e.sub(t)
		device, _ := e.powered(1796)
		operation := e.staffPower(device, ops.PowerForceOff, device.Spec.Identity.SystemUUID)
		e.settle(device.Name)
		e.sites.serve(device.Name, true)
		if err := e.result(device.Name, ops.PhaseFailed, ""); err != nil {
			t.Fatal(err)
		}
		e.settle(device.Name)
		e.requirePhase(operation, ops.PhaseFailed, "")
	})

	t.Run("a staff operation still expires", func(t *testing.T) {
		e := e.sub(t)
		device, _ := e.powered(1797)
		e.sites.serve(device.Name, true)
		operation := e.staffPower(device, ops.PowerForceOff, device.Spec.Identity.SystemUUID)
		e.settle(device.Name)
		e.clock.Advance(operation.CreationTimestamp.Add(DefaultStaffExpiry).Sub(e.clock.Now()) + time.Second)
		e.settle(device.Name)
		if status := e.requirePhase(operation, ops.PhaseCancelled, ReasonExpired); !strings.Contains(status.Message, ReasonDeviceUnplaced) {
			t.Fatalf("message = %q", status.Message)
		}
	})
}
