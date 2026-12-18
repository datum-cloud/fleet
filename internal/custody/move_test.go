package custody

import (
	"fmt"
	"testing"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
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

func TestAnOperationWaitsUntilASiteServesTheDevice(t *testing.T) {
	e := startEnv(t)
	device := e.verified("server-unplaced", uid(788), fmt.Sprintf("%064x", 788))
	serve := func(cells ...string) {
		e.sites.mu.Lock()
		defer e.sites.mu.Unlock()
		e.sites.serving[device.Name] = cells
	}
	serve()
	operation := e.staffOp(device, "waits")
	e.settle(device.Name)
	e.requirePhase(operation, ops.PhasePending, ReasonDeviceUnplaced)
	if state := e.custody(device.Name).Spec; state.ActiveOperation != nil {
		t.Fatalf("admitted with no site: %+v", state.ActiveOperation)
	}
	serve("cell-a")
	e.settle(device.Name)
	if active := e.custody(device.Name).Spec.ActiveOperation; active == nil || active.Name != operation.Name || active.Site != "cell-a" {
		t.Fatalf("after a site serves the Device, the active operation = %+v", active)
	}
}
