package allocation

import (
	"strings"
	"testing"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const burnInTargetLabel = "fleet.datumapis.com/burnin-target"

// withoutRemovedMethodRule runs before with the CRDs as they were while
// RunningHostSSH could still be named, then restores them, so a test can
// hold objects that were stored before the method was removed.
func (e *env) withoutRemovedMethodRule(probe *ops.DeviceCommissioningPlan, before func()) {
	e.t.Helper()
	names := []string{"devicecommissioningplans.fleet.datumapis.com", "devicecommissionings.fleet.datumapis.com"}
	shipped := map[string]any{}
	accepted := func() bool {
		err := e.admin.Create(e.ctx, probe.DeepCopyObject().(client.Object), client.DryRunAll)
		if err != nil && !apierrors.IsInvalid(err) {
			e.t.Fatal(err)
		}
		return err == nil
	}
	replace := func(name string, schema func(map[string]any) any) {
		crd := &unstructured.Unstructured{}
		crd.SetAPIVersion("apiextensions.k8s.io/v1")
		crd.SetKind("CustomResourceDefinition")
		if err := e.admin.Get(e.ctx, client.ObjectKey{Name: name}, crd); err != nil {
			e.t.Fatal(err)
		}
		crd.Object["spec"] = schema(crd.Object["spec"].(map[string]any))
		if err := e.admin.Update(e.ctx, crd); err != nil {
			e.t.Fatal(err)
		}
	}
	for _, name := range names {
		replace(name, func(spec map[string]any) any {
			shipped[name] = spec
			return withoutRule(runtimeCopy(spec), ops.RunningHostSSHRemoved)
		})
	}
	e.until("the earlier CRDs are served", accepted)
	before()
	for _, name := range names {
		replace(name, func(map[string]any) any { return shipped[name] })
	}
	e.until("the shipped CRDs are served", func() bool { return !accepted() })
}

func runtimeCopy(spec map[string]any) map[string]any {
	return (&unstructured.Unstructured{Object: spec}).DeepCopy().Object
}

// withoutRule drops every validation rule with the message from a schema.
func withoutRule(node any, message string) any {
	switch value := node.(type) {
	case map[string]any:
		for key, child := range value {
			rules, ok := child.([]any)
			if key != "x-kubernetes-validations" || !ok {
				value[key] = withoutRule(child, message)
				continue
			}
			var kept []any
			for _, rule := range rules {
				if rule.(map[string]any)["message"] != message {
					kept = append(kept, rule)
				}
			}
			if len(kept) == 0 {
				delete(value, key)
			} else {
				value[key] = kept
			}
		}
	case []any:
		for index, child := range value {
			value[index] = withoutRule(child, message)
		}
	}
	return node
}

// RunningHostSSH was removed. A new plan or commissioning that names it is
// refused by name at the API. A plan stored before the removal stays the
// Device's current plan and can still be changed and deleted, so evidence
// recorded under it keeps its meaning, but a commissioning that names it is
// refused by the coordinator with nothing delivered.
func TestTheRemovedBurnInMethodIsRefusedAndStoredPlansRemain(t *testing.T) {
	env := startEnv(t)
	target := env.server(1)
	target.Labels[burnInTargetLabel] = string(target.UID)
	if err := env.admin.Update(env.ctx, target); err != nil {
		t.Fatal(err)
	}
	plan := env.plan.DeepCopyObject().(*ops.DeviceCommissioningPlan)
	plan.ObjectMeta = metav1.ObjectMeta{Name: "ssh-target", Namespace: namespace}
	plan.Spec.DeviceSelector.MatchLabels = map[string]string{burnInTargetLabel: string(target.UID)}
	plan.Spec.Supersedes = []string{env.plan.Name}
	plan.Spec.Content.BurnIn.Method = ops.RunningHostSSH
	refused := func(what string, object client.Object) {
		t.Helper()
		if err := env.admin.Create(env.ctx, object); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), ops.RunningHostSSHRemoved) {
			t.Fatalf("%s naming the removed method: %v", what, err)
		}
	}
	refused("a new plan", plan.DeepCopyObject().(client.Object))

	probe := plan.DeepCopyObject().(*ops.DeviceCommissioningPlan)
	probe.Name = "probe"
	var request *ops.DeviceCommissioning
	env.withoutRemovedMethodRule(probe, func() {
		env.create(plan)
		var err error
		if request, err = custody.NewCommissioning(target, plan, ops.Creator{Username: "operator@example.com", UID: uid(805)}, "test"); err != nil {
			t.Fatal(err)
		}
		env.create(request)
	})

	fresh, err := custody.NewCommissioning(target, plan, ops.Creator{Username: "operator@example.com", UID: uid(805)}, "test")
	if err != nil {
		t.Fatal(err)
	}
	refused("a new commissioning", fresh)

	// The stored commissioning reaches the coordinator, which refuses it.
	env.until("the stored commissioning is refused", func() bool {
		if err := env.admin.Get(env.ctx, client.ObjectKeyFromObject(request), request); err != nil {
			t.Fatal(err)
		}
		return request.Status.Phase == ops.PhaseFailed
	})
	if request.Status.Reason != custody.ReasonBurnInMethodRemoved || request.Status.Message != ops.RunningHostSSHRemoved || request.Status.Admission != nil {
		t.Fatalf("the stored commissioning ended %+v", request.Status)
	}
	held := &ops.DeviceCustody{}
	if err := env.admin.Get(env.ctx, client.ObjectKey{Namespace: namespace, Name: target.Name}, held); err != nil || held.Spec.ActiveOperation != nil {
		t.Fatalf("a refused commissioning changed custody: %+v, %v", held.Spec, err)
	}

	// The stored plan is still the Device's current plan, and still an
	// object staff can label and delete.
	current, reason, err := custody.CurrentPlan(env.ctx, env.admin, target)
	if err != nil || current == nil || current.Name != plan.Name {
		t.Fatalf("current plan = %v, %s, %v", current, reason, err)
	}
	if err := env.admin.Get(env.ctx, client.ObjectKeyFromObject(plan), plan); err != nil {
		t.Fatal(err)
	}
	plan.Labels = map[string]string{"example.com/note": "kept"}
	if err := env.admin.Update(env.ctx, plan); err != nil {
		t.Fatalf("a stored plan naming the removed method cannot be changed: %v", err)
	}
	if err := env.admin.Delete(env.ctx, plan); err != nil {
		t.Fatalf("a stored plan naming the removed method cannot be deleted: %v", err)
	}
}
