package allocation

import (
	"context"
	"errors"
	"testing"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

// unwiping is a site that does not report that it runs release wipes.
type unwiping struct{ custody.Sites }

func (unwiping) ReleaseWipes(context.Context, string, *inventory.Device) (bool, error) {
	return false, nil
}

// wiping is a site that reports that it runs release wipes.
type wiping struct{ custody.Sites }

func (wiping) ReleaseWipes(context.Context, string, *inventory.Device) (bool, error) {
	return true, nil
}

// TestAServerItsSiteCannotWipeIsNotBound skips a matching server whose site
// does not report that it wipes released servers, says why, and binds the
// same server once the site reports that it does.
func TestAServerItsSiteCannotWipeIsNotBound(t *testing.T) {
	e := startEnv(t)
	server := e.server(1)
	wipes := e.allocator.Sites
	e.allocator.Sites = unwiping{wipes}
	if _, err := e.allocator.Allocate(e.ctx, e.request(1)); !errors.Is(err, ErrInsufficientCapacity) || !errors.Is(err, ErrNoReleaseWipe) {
		t.Fatalf("allocate = %v, want insufficient capacity naming the missing release wipe", err)
	}
	if holder := e.custody(server.Name).Spec.Holder; holder.Type != ops.HolderNone {
		t.Fatalf("a server its site cannot wipe was bound: %+v", holder)
	}
	e.allocator.Sites = wipes
	if allocation, err := e.allocator.Allocate(e.ctx, e.request(1)); err != nil || allocation.Spec.DeviceRef.Name != server.Name {
		t.Fatalf("allocate = %+v, %v", allocation, err)
	}
}

// TestAnAllocationOnlyServerNeedsNoReleaseWipe binds a server whose release
// runs no wipe at a site that does not wipe.
func TestAnAllocationOnlyServerNeedsNoReleaseWipe(t *testing.T) {
	e := startEnv(t)
	e.allocationOnly()
	server := e.server(1)
	owner := e.request(1)
	e.reserve(server.Name, &owner.Machine.Consumer)
	e.allocator.Sites = unwiping{e.allocator.Sites}
	if allocation, err := e.allocator.Allocate(e.ctx, owner); err != nil || allocation.Spec.DeviceRef.Name != server.Name || !allocation.Spec.AllocationOnly {
		t.Fatalf("allocate = %+v, %v", allocation, err)
	}
}

// TestAnAdoptedServerWaitsForItsSiteToWipe keeps the adopted server's
// Machine waiting, with the reason, while its site does not wipe released
// servers: an adopted server's release always wipes it.
func TestAnAdoptedServerWaitsForItsSiteToWipe(t *testing.T) {
	e := startEnv(t)
	adopted := e.inUse(1)
	owner := e.reservedOnly(1)
	e.adopt(adopted.Name, owner.Machine.Consumer)
	wipes := e.allocator.Sites
	e.allocator.Sites = unwiping{wipes}
	_, err := e.allocator.Allocate(e.ctx, owner)
	if !errors.Is(err, ErrInsufficientCapacity) || !errors.Is(err, ErrAdoptionBlocked) {
		t.Fatalf("allocate = %v, want insufficient capacity naming the blocked adoption", err)
	}
	if waits := AdoptionWaits(err); len(waits) != 1 || waits[0] != "its site cannot yet wipe a server when it is released" {
		t.Fatalf("waits = %q", waits)
	}
	if holder := e.custody(adopted.Name).Spec.Holder; holder.Type != ops.HolderNone {
		t.Fatalf("the adopted server was bound: %+v", holder)
	}
	e.allocator.Sites = wipes
	if allocation, err := e.allocator.Allocate(e.ctx, owner); err != nil || allocation.Spec.DeviceRef.Name != adopted.Name {
		t.Fatalf("allocate = %+v, %v", allocation, err)
	}
}
