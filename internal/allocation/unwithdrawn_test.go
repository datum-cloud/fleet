package allocation

import (
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/bootaddress"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site/simwork"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// TestBootClaimsOutliveCustodyOfAnUnconfirmedWithdrawal deletes custody of an
// installation whose site could not confirm that its boot reservation was
// withdrawn. Missing custody shows no such proof, so the claims stay until the
// installation's own deadline, and go then.
func TestBootClaimsOutliveCustodyOfAnUnconfirmedWithdrawal(t *testing.T) {
	e := startEnv(t)
	e.runner.Kinds["DeviceInstallation"] = unwithdrawnSite{syncedSite{simwork.Installation{}}}
	recorder := &ipam{Client: e.admin}
	e.allocator.Provider, e.allocator.Releaser = writer{recorder, "DeviceInstallation"}, writer{recorder, "DeviceWipe"}
	e.allocator.BootAddresses = &bootaddress.Claimer{Class: "provisioning"}
	e.server(1)
	allocation, err := e.allocator.Allocate(e.ctx, e.request(1))
	if err != nil {
		t.Fatal(err)
	}
	operation, err := e.allocator.Install(e.ctx, allocation, Installation{Image: image(), Installation: e.installation(1, "debian-12", "")})
	if err != nil {
		t.Fatal(err)
	}
	e.until("the installation fails", func() bool {
		if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(operation), operation); err != nil {
			t.Fatal(err)
		}
		return operation.Status.Phase.Ended()
	})
	if !custody.Unproven(operation.Status) || operation.Status.Deadline == nil {
		t.Fatalf("installation = %+v, want an unproven failure with a deadline", operation.Status)
	}
	state := &ops.DeviceCustody{}
	if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: operation.Namespace, Name: operation.Spec.DeviceRef.Name}, state); err != nil {
		t.Fatal(err)
	}
	state.Finalizers = nil
	if err := e.admin.Update(e.ctx, state); err != nil {
		t.Fatal(err)
	}
	if err := client.IgnoreNotFound(e.admin.Delete(e.ctx, state)); err != nil {
		t.Fatal(err)
	}
	claims := e.allocator.installClaims()
	if none, err := e.allocator.releaseBootAddresses(e.ctx, allocation, false); err != nil || none {
		t.Fatalf("release with no custody before the deadline: none=%v %v", none, err)
	}
	if names, err := claims.Operations(e.ctx, allocation.Name); err != nil || len(names) != 1 {
		t.Fatalf("claims = %v, %v, want the failed installation's claim kept", names, err)
	}
	now := e.allocator.Now
	defer func() { e.allocator.Now = now }()
	e.allocator.Now = func() time.Time { return operation.Status.Deadline.Add(e.allocator.Custody.SkewMargin()) }
	if _, err := e.allocator.releaseBootAddresses(e.ctx, allocation, false); err != nil {
		t.Fatal(err)
	}
	if names, err := claims.Operations(e.ctx, allocation.Name); err != nil || len(names) != 0 {
		t.Fatalf("claims = %v, %v, want none after the deadline", names, err)
	}
}
