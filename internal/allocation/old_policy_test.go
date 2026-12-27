package allocation

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"k8s.io/apimachinery/pkg/api/equality"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
	"go.datum.net/fleet/internal/site/fixture"
	"go.datum.net/fleet/internal/site/simwork"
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

// controllerSite is a site whose BMC erases drives behind a RAID controller,
// beside a drive the host reaches.
type controllerSite struct{ custody.Sites }

func (controllerSite) ReleaseWipe(context.Context, string, *inventory.Device) (custody.WipeCapability, error) {
	erases := site.OverwriteWipe.Clone()
	erases.BMCMethods = []ops.CleaningMethod{ops.MethodBMCSecureErase}
	return erases, nil
}

// controllerWipe is that site's wipe: it reports every planned drive wiped.
type controllerWipe struct{ simwork.Wipe }

func (controllerWipe) Check(context.Context, *site.Work) *custody.Refusal { return nil }

func (k controllerWipe) Run(ctx context.Context, work *site.Work) (any, error) {
	result, err := k.Wipe.Run(ctx, work)
	if err != nil {
		return nil, err
	}
	var spec ops.DeviceWipeSpec
	if err := json.Unmarshal(work.Inputs, &spec); err != nil {
		return nil, err
	}
	evidence := result.(ops.WipeEvidence)
	evidence.WipedDisks = nil
	for _, drive := range spec.Drives {
		evidence.WipedDisks = append(evidence.WipedDisks, drive.Name)
	}
	return evidence, nil
}

// TestARecoveryUsesTheCapacityPolicyOnlyForDrivesBehindAController stops a
// release whose pinned policy has no rule for a drive behind a RAID controller,
// then points the capacity at other policies. A recovery is refused while the
// capacity's policy treats the other drive differently, and waits while that
// policy cannot be read. It accepts one that adds only the missing rule, says
// so, and leaves the pin alone. A policy changed after that is caught when the
// wipe is admitted, and a new recovery under the changed one frees the server.
func TestARecoveryUsesTheCapacityPolicyOnlyForDrivesBehindAController(t *testing.T) {
	e := startEnv(t)
	e.disks = []string{"disk-0", "disk-1"}
	e.runner.Kinds["DeviceWipe"] = controllerWipe{}
	device := e.server(1)
	held, err := e.allocator.Allocate(e.ctx, e.request(1))
	if err != nil {
		t.Fatal(err)
	}
	pinned := e.read(held).Spec.CleaningPolicy
	device = e.device(device.Name)
	device.Status.Discovery.Inventory.Systems[0].Storage.Drives[0].BehindRAIDController = true
	if err := e.admin.Status().Update(e.ctx, device); err != nil {
		t.Fatal(err)
	}
	grace := time.Duration(0)
	e.allocator.CleaningGrace = &grace
	e.allocator.Sites = controllerSite{e.allocator.Sites}
	e.releaseUntilWipeFails(held, machine(1), "the release used a method its pinned policy does not name")

	policy := func(name string, change func(*ops.CleaningPolicySpec)) *ops.CleaningPolicy {
		made := examplePolicy(namespace)
		made.Name = name
		behind := made.Spec.Rules[0]
		behind.Name, behind.Match.Attachment = "nvme-behind-raid", ops.AttachmentRAIDController
		behind.Methods, behind.Verify = []ops.CleaningMethod{ops.MethodBMCSecureErase}, ops.VerifySpec{Mode: ops.VerifyBMCTask}
		made.Spec.Rules = append(made.Spec.Rules, behind)
		made.Spec.Qualified = []ops.QualifiedModel{{Model: fixture.SimulatedModel, Firmware: []string{"sim"}, Methods: []ops.CleaningMethod{ops.MethodBMCSecureErase}}}
		if change != nil {
			change(&made.Spec)
		}
		return made
	}
	names := func(name string) {
		t.Helper()
		capacity := e.capacity(device.Name)
		capacity.Spec.CleaningPolicyRef.Name = name
		if err := e.admin.Update(e.ctx, capacity); err != nil {
			t.Fatal(err)
		}
	}
	e.create(policy("example-other-method", func(spec *ops.CleaningPolicySpec) {
		spec.Rules[0].Methods = []ops.CleaningMethod{ops.MethodFormat, ops.MethodOverwrite}
	}))
	names("example-other-method")
	e.requireRefused(e.newRecovery("recovery-other-method", device, held.Name), nil, RecoveryNoCleaningPolicy)

	current := policy("example-controller", nil)
	e.create(current)
	names(current.Name)
	recovery := e.newRecovery("recovery-changed", device, held.Name)
	e.create(recovery)
	e.allocator.Provider = unreadPolicies{e.admin}
	if _, err := e.allocator.Recover(e.ctx, client.ObjectKeyFromObject(recovery), nil); err != nil {
		t.Fatal(err)
	}
	if status := e.readRecovery(recovery.Name).Status; status.Phase != ops.RecoveryPending || status.Reason != RecoveryUndecided {
		t.Fatalf("with an unread policy the recovery is %+v, want it to wait", status)
	}
	e.allocator.Provider = e.admin
	accepted := e.recoverUntil(e.allocator, recovery.Name, nil, ops.RecoveryAccepted)
	if message := accepted.Status.Message; accepted.Status.Acceptance.Pin.CleaningPolicy.Name != current.Name || !strings.Contains(message, current.Name) || !strings.Contains(message, pinned.Name) {
		t.Fatalf("accepted %+v, want the capacity's policy, named beside the pinned one", accepted.Status)
	}

	// The policy is made again, with other content, before the first wipe.
	if err := e.admin.Delete(e.ctx, current); err != nil {
		t.Fatal(err)
	}
	e.create(policy(current.Name, func(spec *ops.CleaningPolicySpec) { spec.Rules[1].TimePerTiB.Duration *= 2 }))
	failed := e.recoverUntil(e.allocator, recovery.Name, nil, ops.RecoveryFailed)
	for _, made := range failed.Status.Wipes {
		wipe := &ops.DeviceWipe{}
		if err := e.admin.Get(e.ctx, client.ObjectKey{Namespace: namespace, Name: made.Name}, wipe); err != nil {
			t.Fatal(err)
		}
		if wipe.Status.Reason != custody.ReasonRecoveryMismatch || wipe.Status.Admission != nil {
			t.Fatalf("wipe %s = %+v, want refused with %s", wipe.Name, wipe.Status, custody.ReasonRecoveryMismatch)
		}
	}

	again := e.newRecovery("recovery-again", device, held.Name)
	e.create(again)
	wiping := e.recoverUntil(e.allocator, again.Name, nil, ops.RecoveryWiping)
	if !strings.Contains(wiping.Status.Message, current.Name) {
		t.Fatalf("message = %q, want it to name the policy it wipes under", wiping.Status.Message)
	}
	e.recoverUntil(e.allocator, again.Name, nil, ops.RecoverySucceeded)
	e.until("the server is free", func() bool { return Free(e.custody(device.Name), e.device(device.Name)) })
	if after := e.read(held).Spec.CleaningPolicy; !equality.Semantic.DeepEqual(after, pinned) {
		t.Fatalf("the pin changed to %+v", after)
	}
}

// unreadPolicies cannot read cleaning policies.
type unreadPolicies struct{ client.Client }

func (u unreadPolicies) Get(ctx context.Context, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
	if _, policy := object.(*ops.CleaningPolicy); policy {
		return errors.New("synthetic: not readable")
	}
	return u.Client.Get(ctx, key, object, options...)
}
