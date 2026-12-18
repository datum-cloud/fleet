package coordination

import (
	"errors"
	"testing"

	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
)

const otherCell = "cell-example-b"

func (f *rig) serve() {
	f.t.Helper()
	if _, _, err := f.hub.Fence(f.ctx, device); err != nil {
		f.t.Fatalf("%s: the fence report: %v", f.hub.Cell, err)
	}
	f.fed.sync()
	f.observe()
}

func (f *rig) declare(method string) {
	f.cell.Delivery = func() ([]custody.OfferedMethod, error) {
		return custody.ParseOffered([]byte(`[{"method":"` + method + `"}]`))
	}
	f.cell.Relay = func() (string, error) { return "https://" + f.hub.Cell + ".example.com", nil }
}

func (f *rig) run(assignment site.Assignment) {
	f.t.Helper()
	if err := f.hub.Deliver(f.ctx, assignment, nil); err != nil {
		f.t.Fatal(err)
	}
	f.fed.sync()
	if err := f.work(AssignmentName(assignment)); err != nil {
		f.t.Fatal(err)
	}
	f.observe()
	reported, err := f.hub.Results(f.ctx)
	if err != nil || len(reported) != 1 || reported[0].Result.Fence != assignment.Fence {
		f.t.Fatalf("%s: results = %+v, %v", f.hub.Cell, reported, err)
	}
	if err := f.hub.Forget(f.ctx, reported[0]); err != nil {
		f.t.Fatal(err)
	}
	f.fed.sync()
	f.observe()
}

func (f *rig) reports(seen int64) {
	f.t.Helper()
	fence, reported, err := f.hub.Fence(f.ctx, device)
	if err != nil || !reported || fence.Seen != seen {
		f.t.Fatalf("%s: fence = %+v, %v, %v; want %d", f.hub.Cell, fence, reported, err, seen)
	}
	if methods, reported, err := f.hub.DeliveryMethods(f.ctx, device); err != nil || !reported || len(methods) != 1 {
		f.t.Fatalf("%s: methods = %+v, %v, %v", f.hub.Cell, methods, reported, err)
	}
	if endpoint, reported, err := f.hub.RelayEndpoint(f.ctx, device); err != nil || !reported || endpoint != "https://"+f.hub.Cell+".example.com" {
		f.t.Fatalf("%s: relay = %q, %v, %v", f.hub.Cell, endpoint, reported, err)
	}
}

func TestADeviceMovesBetweenCellsOfOneHubAndBack(t *testing.T) {
	api := hubClient()
	first, second := newCell(t, api, cellName), newCell(t, api, otherCell)
	for _, cell := range []*rig{first, second} {
		cell.declare("NetworkBoot")
	}
	first.serve()
	first.run(first.wipe(3, "00000000-0000-4000-8000-000000000701"))
	first.reports(3)

	second.serve()
	second.reports(0)
	first.handoff(ReportName(device))
	hold := site.Hold{Name: "example", Message: "held at the new cell"}
	if err := second.cell.Hold(second.ctx, device, hold); err != nil {
		t.Fatal(err)
	}
	if held, found, err := second.cell.Held(second.ctx, device, hold.Name); err != nil || !found || held != hold {
		t.Fatalf("hold = %+v, %v, %v", held, found, err)
	}
	second.run(second.wipe(4, "00000000-0000-4000-8000-000000000702"))
	second.reports(4)
	first.reports(3)

	first.serve()
	first.run(first.wipe(5, "00000000-0000-4000-8000-000000000703"))
	first.reports(5)
}

func TestAnAssignmentIsDeliveredToOneCellOfAHub(t *testing.T) {
	api := hubClient()
	first, second := newCell(t, api, cellName), newCell(t, api, otherCell)
	assignment := first.wipe(3, "00000000-0000-4000-8000-000000000704")
	if err := first.hub.Deliver(first.ctx, assignment, nil); err != nil {
		t.Fatal(err)
	}
	if err := second.hub.Deliver(second.ctx, assignment, nil); !errors.Is(err, ErrConflict) {
		t.Fatalf("a running assignment reached a second cell: %v", err)
	}
}
