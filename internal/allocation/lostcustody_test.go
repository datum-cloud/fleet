package allocation

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/bootaddress"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site/simwork"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/log"
)

// dropCustody deletes a Device's custody as a forced delete or a restore would.
func (e *env) dropCustody(name string) {
	e.t.Helper()
	state := e.custody(name)
	state.Finalizers = nil
	if err := e.admin.Update(e.ctx, state); err != nil {
		e.t.Fatal(err)
	}
	if err := client.IgnoreNotFound(e.admin.Delete(e.ctx, state)); err != nil {
		e.t.Fatal(err)
	}
}

// releasing is an allocation whose release made its first wipe.
type releasing struct {
	*env
	n          int
	device     *inventory.Device
	allocation *fleetv1.MachineAllocation
	wipe       *ops.DeviceWipe
}

// step makes one step of the release and reads the allocation again.
func (r *releasing) step() bool {
	r.t.Helper()
	if err := r.admin.Get(r.ctx, client.ObjectKeyFromObject(r.allocation), r.allocation); err != nil {
		r.t.Fatal(err)
	}
	released, err := r.allocator.Release(r.ctx, r.allocation, machine(r.n))
	if err != nil {
		r.t.Fatalf("release = %v", err)
	}
	return released
}

func (r *releasing) claims() int {
	r.t.Helper()
	names, err := r.allocator.wipeClaims().Operations(r.ctx, r.allocation.Name)
	if err != nil {
		r.t.Fatal(err)
	}
	return len(names)
}

func (r *releasing) deleteDevice() {
	r.t.Helper()
	if err := r.admin.Delete(r.ctx, r.device); err != nil {
		r.t.Fatal(err)
	}
}

// requireEndsAtDeadline requires that the release keeps the wipe's boot claim
// until the wipe's deadline, and then ends and still says that nothing shows the
// server cleaned.
func (r *releasing) requireEndsAtDeadline() {
	r.t.Helper()
	for range 2 {
		if r.step() || r.allocation.Status.Phase != fleetv1.AllocationReleasing || r.claims() != 1 {
			r.t.Fatalf("before the wipe's deadline: allocation %s with %d boot claims, want it Releasing with the claim kept", r.allocation.Status.Phase, r.claims())
		}
		r.requireStopped(r.allocation, custody.ReasonCustodyLost, "nothing shows that the server was cleaned")
	}
	r.allocator.Now = func() time.Time { return r.wipe.Status.Deadline.Add(r.allocator.Custody.SkewMargin()) }
	defer func() { r.allocator.Now = nil }()
	if !r.step() || r.allocation.Status.Phase != fleetv1.AllocationReleased || r.claims() != 0 {
		r.t.Fatalf("after the wipe's deadline: allocation %s with %d boot claims, want it Released with none", r.allocation.Status.Phase, r.claims())
	}
	r.requireStopped(r.allocation, custody.ReasonCustodyLost, "nothing shows that the server was cleaned")
	if erase, err := r.allocator.ReleaseErase(r.ctx, r.allocation); err != nil || erase.Erased {
		r.t.Fatalf("erase = %+v, %v, want none shown", erase, err)
	}
}

// TestAReleaseWhoseCustodyIsLost loses custody while the release's wipe is
// admitted. The release neither ends nor gives up the wipe's boot claim then. It
// goes on when custody comes back, and ends by itself when it cannot.
func TestAReleaseWhoseCustodyIsLost(t *testing.T) {
	e := startEnv(t)
	e.runner.Kinds["DeviceWipe"] = syncedSite{simwork.Wipe{}}
	recorder := &ipam{Client: e.admin}
	e.allocator.Provider, e.allocator.Releaser = writer{recorder, "DeviceInstallation"}, writer{recorder, "DeviceWipe"}
	e.allocator.BootAddresses = &bootaddress.Claimer{Class: "provisioning"}
	hold := func(held bool) {
		e.site.mu.Lock()
		defer e.site.mu.Unlock()
		e.site.holdDeliver = held
	}
	n := 0
	start := func(t *testing.T, phase ops.Phase) *releasing {
		t.Helper()
		n++
		copied := *e
		copied.t = t
		r := &releasing{env: &copied, n: n, wipe: &ops.DeviceWipe{}}
		hold(false)
		r.device = r.server(n)
		allocation, err := r.allocator.Allocate(r.ctx, r.request(n))
		if err != nil {
			t.Fatal(err)
		}
		r.allocation = allocation
		hold(phase == ops.PhaseAdmitted)
		r.until("the release's wipe is "+string(phase), func() bool {
			if r.allocation.Status.Wipe == nil {
				r.step()
				return false
			}
			if err := r.admin.Get(r.ctx, client.ObjectKey{Namespace: namespace, Name: r.allocation.Status.Wipe.Name}, r.wipe); err != nil {
				return false
			}
			return r.wipe.Status.Phase == phase
		})
		if r.allocation.Status.Phase != fleetv1.AllocationReleasing || r.claims() != 1 {
			t.Fatalf("allocation %s with %d boot claims", r.allocation.Status.Phase, r.claims())
		}
		return r
	}

	t.Run("the Device exists", func(t *testing.T) {
		r := start(t, ops.PhaseAdmitted)
		r.dropCustody(r.device.Name)
		var logged []string
		quiet := r.ctx
		r.ctx = log.IntoContext(quiet, funcr.New(func(_, line string) { logged = append(logged, line) }, funcr.Options{}))
		for range 2 {
			if r.step() || r.allocation.Status.Phase != fleetv1.AllocationReleasing || r.claims() != 1 {
				t.Fatalf("allocation %s with %d boot claims, want the release to wait", r.allocation.Status.Phase, r.claims())
			}
			r.requireStopped(r.allocation, "", "")
		}
		r.ctx = quiet
		if len(logged) != 2 || !strings.Contains(logged[0], "waits for the coordinator to create custody") || !strings.Contains(logged[0], r.device.Name) {
			t.Fatalf("logged %q, want each try to say what it waits for", logged)
		}
		r.until("custody is held for the release again", func() bool {
			state := r.custody(r.device.Name)
			return state != nil && state.Spec.Holder.Type == ops.HolderRelease && state.Spec.Holder.AllocationRef.Name == r.allocation.Name
		})
		if r.step() || r.allocation.Status.Phase != fleetv1.AllocationReleasing {
			t.Fatalf("allocation %s, want the release to go on", r.allocation.Status.Phase)
		}
	})
	t.Run("the Device is gone", func(t *testing.T) {
		r := start(t, ops.PhaseAdmitted)
		r.dropCustody(r.device.Name)
		r.deleteDevice()
		r.requireEndsAtDeadline()
	})
	t.Run("the Device is gone while the release waits for it", func(t *testing.T) {
		r := start(t, ops.PhaseAdmitted)
		r.dropCustody(r.device.Name)
		if r.step() {
			t.Fatal("released")
		}
		r.deleteDevice()
		r.requireEndsAtDeadline()
	})
	t.Run("the Device was recorded again", func(t *testing.T) {
		r := start(t, ops.PhaseAdmitted)
		r.dropCustody(r.device.Name)
		r.deleteDevice()
		again := &inventory.Device{ObjectMeta: r.device.ObjectMeta, Spec: r.device.Spec}
		again.ResourceVersion, again.UID = "", ""
		r.create(again)
		if err := r.loop.Settle(r.ctx, again.Name); err != nil {
			t.Fatal(err)
		}
		if state := r.custody(again.Name); state == nil || state.Labels[ops.LabelDeviceUID] != string(again.UID) || state.Spec.Holder.Type != ops.HolderNone {
			t.Fatalf("custody = %+v, want it free for the new Device", state)
		}
		// The coordinator ended the wipe, because its Device is another now.
		if err := r.admin.Get(r.ctx, client.ObjectKeyFromObject(r.wipe), r.wipe); err != nil || !custody.CustodyWasLost(r.wipe.Status) {
			t.Fatalf("wipe = %+v, %v, want it ended for lost custody", r.wipe.Status, err)
		}
		r.requireEndsAtDeadline()
	})
	t.Run("the wipe had succeeded", func(t *testing.T) {
		r := start(t, ops.PhaseSucceeded)
		r.dropCustody(r.device.Name)
		r.deleteDevice()
		if !r.step() || r.allocation.Status.Phase != fleetv1.AllocationReleased || r.claims() != 0 {
			t.Fatalf("allocation %s with %d boot claims, want it Released", r.allocation.Status.Phase, r.claims())
		}
		r.requireStopped(r.allocation, "", "")
	})
}

// TestAnActiveAllocationEndsOnceItsDeviceIsGone loses custody and the Device of
// an Active allocation while its installation is admitted. Nothing changes until
// its release is asked for. The release then ends at the installation's deadline
// and returns the quota.
func TestAnActiveAllocationEndsOnceItsDeviceIsGone(t *testing.T) {
	e := startEnv(t)
	q := &quota{}
	e.allocator.Quota = q
	recorder := &ipam{Client: e.admin}
	e.allocator.Provider, e.allocator.Releaser = writer{recorder, "DeviceInstallation"}, writer{recorder, "DeviceWipe"}
	e.allocator.BootAddresses = &bootaddress.Claimer{Class: "provisioning"}
	device := e.server(1)
	allocation, err := e.allocator.Allocate(e.ctx, e.request(1))
	if err != nil {
		t.Fatal(err)
	}
	e.site.mu.Lock()
	e.site.holdDeliver = true
	e.site.mu.Unlock()
	install, err := e.allocator.Install(e.ctx, allocation, Installation{Image: image(), Installation: e.installation(1, "debian-12", "")})
	if err != nil {
		t.Fatal(err)
	}
	e.until("the installation is admitted", func() bool {
		return e.admin.Get(e.ctx, client.ObjectKeyFromObject(install), install) == nil && install.Status.Phase == ops.PhaseAdmitted
	})
	require := func(phase string, claims int, held bool) {
		t.Helper()
		if err := e.admin.Get(e.ctx, client.ObjectKeyFromObject(allocation), allocation); err != nil {
			t.Fatal(err)
		}
		names, err := e.allocator.installClaims().Operations(e.ctx, allocation.Name)
		if err != nil || allocation.Status.Phase != phase || len(names) != claims || q.holds(machine(1)) != held {
			t.Fatalf("allocation %s, boot claims %v (%v), quota held %v; want %s, %d and %v", allocation.Status.Phase, names, err, q.holds(machine(1)), phase, claims, held)
		}
	}
	e.dropCustody(device.Name)
	// Custody can come back while the Device exists, so a release only stops.
	if released, err := e.allocator.ReleaseMachine(e.ctx, machine(1)); released || !ReleaseStopped(err) || !errors.Is(err, ErrCustodyLost) {
		t.Fatalf("release = %v, %v, want it stopped", released, err)
	}
	require(fleetv1.AllocationActive, 1, true)
	if err := e.admin.Delete(e.ctx, device); err != nil {
		t.Fatal(err)
	}
	// No release is asked for: the Machine is live, and nothing reclaims it.
	if _, err := e.allocator.Allocate(e.ctx, e.request(1)); err == nil {
		t.Fatal("the allocation was given to its Machine without custody")
	}
	if done, err := e.allocator.Reclaim(e.ctx, client.ObjectKeyFromObject(allocation)); !done || err != nil {
		t.Fatalf("reclaim = %v, %v, want nothing to do", done, err)
	}
	if err := e.loop.Pass(e.ctx); err != nil {
		t.Fatal(err)
	}
	require(fleetv1.AllocationActive, 1, true)

	for range 2 {
		if released, err := e.allocator.ReleaseMachine(e.ctx, machine(1)); released || err != nil {
			t.Fatalf("release before the deadline = %v, %v", released, err)
		}
		require(fleetv1.AllocationReleasing, 1, false)
		e.requireStopped(allocation, custody.ReasonCustodyLost, "nothing shows that the server was cleaned")
	}
	e.allocator.Now = func() time.Time { return install.Status.Deadline.Add(e.allocator.Custody.SkewMargin()) }
	if released, err := e.allocator.ReleaseMachine(e.ctx, machine(1)); !released || err != nil {
		t.Fatalf("release after the deadline = %v, %v", released, err)
	}
	require(fleetv1.AllocationReleased, 0, false)
	e.requireStopped(allocation, custody.ReasonCustodyLost, "nothing shows that the server was cleaned")
}
