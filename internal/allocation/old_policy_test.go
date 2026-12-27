package allocation

import (
	"strings"
	"testing"
	"time"

	apiMeta "k8s.io/apimachinery/pkg/api/meta"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

// TestAReleaseWithoutAnErasePathSaysSo releases a server whose drive is behind
// a RAID controller, under a pinned policy with no rule for such drives. The
// release waits, then stops, and says each time that the policy is why. It never
// uses a method its pin does not name, and a recovery, which would wipe with
// the same policy, is refused for the same reason, before it takes the server.
// Once the host reaches the drive, a recovery frees the server.
func TestAReleaseWithoutAnErasePathSaysSo(t *testing.T) {
	e := startEnv(t)
	device := e.server(1)
	held, err := e.allocator.Allocate(e.ctx, e.request(1))
	if err != nil {
		t.Fatal(err)
	}
	behind := func(controller bool) {
		t.Helper()
		device = e.device(device.Name)
		device.Status.Discovery.Inventory.Systems[0].Storage.Drives[0].BehindRAIDController = controller
		if err := e.admin.Status().Update(e.ctx, device); err != nil {
			t.Fatal(err)
		}
	}
	behind(true)
	const why = "cleaning policy example-cleaning has no method for drive disk-0"
	refused := func(name, reason string) {
		t.Helper()
		recovery := e.newRecovery(name, device, held.Name)
		e.requireRefused(recovery, nil, reason)
		if message := e.readRecovery(name).Status.Message; !strings.Contains(message, why) {
			t.Fatalf("message = %q, want it to name the policy", message)
		}
	}
	e.until("the release waits for the drive", func() bool {
		_, _ = e.allocator.Release(e.ctx, e.read(held), machine(1))
		return apiMeta.FindStatusCondition(e.read(held).Status.Conditions, ConditionCleaning) != nil
	})
	e.requireStopped(held, custody.ReasonDriveUncovered, why)
	refused("recovery-waiting", RecoveryNotRecoverable)

	grace := time.Duration(0)
	e.allocator.CleaningGrace = &grace
	e.releaseUntilWipeFails(held, machine(1), "the release used a method its pinned policy does not name")
	e.requireStopped(held, custody.ReasonWipeFailed, why)
	e.requireStopped(held, custody.ReasonWipeFailed, "Keep the server out of use until")
	e.requireEveryWipeStepFailed(held, custody.ReasonDriveUncovered)
	refused("recovery-stopped", RecoveryNoCleaningPolicy)

	behind(false)
	recovery := e.newRecovery("recovery-moved-drive", device, held.Name)
	e.create(recovery)
	e.recoverUntil(e.allocator, recovery.Name, nil, ops.RecoverySucceeded)
	e.until("the server is free", func() bool { return Free(e.custody(device.Name), e.device(device.Name)) })
}
