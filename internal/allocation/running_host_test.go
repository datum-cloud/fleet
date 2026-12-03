package allocation

import (
	"context"
	"testing"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
	"go.datum.net/fleet/internal/site/simwork"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type syntheticSSHResult struct{ simwork.Commissioning }

func (syntheticSSHResult) Check(context.Context, *site.Work) *custody.Refusal { return nil }
func (fixture syntheticSSHResult) Run(ctx context.Context, work *site.Work) (any, error) {
	result, err := fixture.Commissioning.Run(ctx, work)
	if err != nil {
		return nil, err
	}
	evidence := result.(ops.CommissioningEvidence)
	evidence.BurnIn.Method = ops.RunningHostSSH
	evidence.BurnIn.RedfishOff = true
	evidence.BurnIn.WorkloadDigest = fixtureDigest
	evidence.Steps = []ops.StepEvidence{{Name: "ssh-burnin", CompletedAt: evidence.BurnIn.CompletedAt}, {Name: "redfish-off", CompletedAt: evidence.BurnIn.CompletedAt}}
	return evidence, nil
}

func TestRunningHostTargetAndProjection(t *testing.T) {
	env := startEnv(t)
	target, other := env.server(1), env.server(2)
	const label = "fleet.datumapis.com/burnin-target"
	for _, device := range []*inventory.Device{target, other} {
		device.Labels[label] = string(target.UID)
		if err := env.admin.Update(env.ctx, device); err != nil {
			t.Fatal(err)
		}
	}
	plan := env.plan.DeepCopyObject().(*ops.DeviceCommissioningPlan)
	plan.ObjectMeta = metav1.ObjectMeta{Name: "ssh-target", Namespace: namespace}
	plan.Spec.DeviceSelector.MatchLabels = map[string]string{label: string(target.UID)}
	plan.Spec.Supersedes = []string{env.plan.Name}
	plan.Spec.Content.BurnIn.Method = "unsupported"
	if err := env.admin.Create(env.ctx, plan); !apierrors.IsInvalid(err) {
		t.Fatalf("invalid plan method: %v", err)
	}
	plan.Spec.Content.BurnIn.Method = ops.RunningHostSSH
	env.create(plan)
	for _, device := range []*inventory.Device{other, target} {
		current, reason, err := custody.CurrentPlan(env.ctx, env.admin, device)
		want := env.plan.Name
		if device == target {
			want = plan.Name
		}
		if err != nil || current == nil || current.Name != want {
			t.Fatalf("%s current plan = %v, %s, %v", device.Name, current, reason, err)
		}
		offered, _, err := env.projector.Offer(env.ctx, env.capacity(device.Name))
		if err != nil || offered != (device == other) {
			t.Fatalf("%s offered before SSH commissioning: %t, %v", device.Name, offered, err)
		}
	}
	env.runner.Kinds["DeviceCommissioning"] = syntheticSSHResult{}
	for _, device := range []*inventory.Device{other, target} {
		request, err := custody.NewCommissioning(device, plan, ops.Creator{Username: "operator@example.com", UID: uid(805)}, "test")
		if err != nil {
			t.Fatal(err)
		}
		request.Spec.Plan.Content.BurnIn.Method = "unsupported"
		if err := env.admin.Create(env.ctx, request); !apierrors.IsInvalid(err) {
			t.Fatalf("invalid operation method: %v", err)
		}
		request.Spec.Plan.Content.BurnIn.Method = ops.RunningHostSSH
		env.create(request)
		env.until("target-specific admission and result", func() bool {
			if err := env.admin.Get(env.ctx, client.ObjectKeyFromObject(request), request); err != nil {
				t.Fatal(err)
			}
			if request.Spec.Plan.Content.BurnIn.Method != ops.RunningHostSSH {
				t.Fatal("operation method pruned")
			}
			if device == other {
				return request.Status.Phase == ops.PhaseFailed && request.Status.Reason == custody.ReasonPlanNotCurrent
			}
			return request.Status.Phase == ops.PhaseSucceeded
		})
	}
	offered, hw, err := env.projector.Offer(env.ctx, env.capacity(target.Name))
	if err != nil || !offered || hw.CPU.Cores != 2 {
		t.Fatalf("SSH evidence projection: offered=%t hardware=%+v err=%v", offered, hw, err)
	}
}
