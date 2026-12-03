package coordination

import (
	"context"
	"encoding/json"
	"os"
	"testing"
	"time"

	lua "github.com/yuin/gopher-lua"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/site"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/dynamic/fake"
	kubeclient "sigs.k8s.io/controller-runtime/pkg/client"
	kubefake "sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/yaml"
)

type observerSites struct {
	hub *Hub
}

func (observerSites) DeliveryMethods(context.Context, string, *inventory.Device) ([]custody.OfferedMethod, bool, error) {
	return nil, false, nil
}

func (sites observerSites) Serving(*inventory.Device) []string { return []string{sites.hub.Cell} }
func (sites observerSites) Fence(ctx context.Context, cell string, asset *inventory.Device) (custody.SiteFence, bool, error) {
	return sites.hub.PhysicalFence(ctx, asset.Namespace+"/"+asset.Name, asset.UID)
}
func (observerSites) RequiresFence(*inventory.Device) bool { return true }
func (observerSites) AdmissionRoute(context.Context, *inventory.Device, ops.Operation) (string, bool) {
	return "route", true
}
func (observerSites) Current(context.Context, *inventory.Device, ops.DeviceSnapshot) bool {
	return true
}

// Run the shipped interpreter; keep the observation opaque to the fixture, as the interpreter must.
func reflectPinned(t *testing.T, cell *Cell, hub *Hub, name string) {
	t.Helper()
	ctx := t.Context()
	member, err := cell.api().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	manifest, err := os.ReadFile("../../config/multiplane/karmada-api/interpreter.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var interpreter struct {
		Spec struct {
			Customizations map[string]struct{ LuaScript string }
		}
	}
	if err = yaml.Unmarshal(manifest, &interpreter); err != nil {
		t.Fatal(err)
	}
	vm := lua.NewState()
	defer vm.Close()
	for _, stage := range []string{"statusReflection", "statusAggregation"} {
		if err = vm.DoString(interpreter.Spec.Customizations[stage].LuaScript); err != nil {
			t.Fatal(err)
		}
	}
	input, status := vm.NewTable(), vm.NewTable()
	input.RawSetString("status", status)
	if obs, ok, _ := unstructured.NestedMap(member.Object, "status", "observation"); ok {
		opaque := vm.NewUserData()
		opaque.Value = obs
		status.RawSetString("observation", opaque)
	}
	vm.SetGlobal("member", input)
	vm.SetGlobal("cell", lua.LString(cell.Name))
	if err = vm.DoString(`reflected = AggregateStatus({}, {{clusterName=cell,status=ReflectStatus(member)}}).status.reflected`); err != nil {
		t.Fatal(err)
	}
	items := []any{}
	vm.GetGlobal("reflected").(*lua.LTable).ForEach(func(_ lua.LValue, entry lua.LValue) {
		row := entry.(*lua.LTable)
		items = append(items, map[string]any{"clusterName": row.RawGetString("clusterName").String(), "observation": row.RawGetString("observation").(*lua.LUserData).Value})
	})
	target, err := hub.api().Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	target.Object["status"] = map[string]any{"reflected": items}
	if _, err = hub.api().UpdateStatus(ctx, target, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
}

func testPinnedObserver(t *testing.T, source *Cell, device *inventory.Device, plan *ops.DeviceCommissioningPlan, binding ops.RunningHostBinding, journal *unstructured.Unstructured) {
	ctx := t.Context()
	cfgMaps := schema.GroupVersionResource{Version: "v1", Resource: "configmaps"}
	authority, err := source.API.Resource(cfgMaps).Namespace(source.Namespace).Get(ctx, "fleet-credential-authority", metav1.GetOptions{})
	if err != nil {
		t.Fatal(err)
	}
	for _, scenario := range []string{"current", "authority missing", "authority replaced", "journal missing", "journal replaced", "journal binding changed", "authority project changed", "wrong hub project"} {
		t.Run(scenario, func(t *testing.T) {
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			pins := FencePins{MemberBinding: site.MemberBinding{Cell: source.Name, Device: device.Namespace + "/" + device.Name, UID: string(device.UID), Project: "provider", EnrollmentID: binding.JournalBindingID}, AuthorityUID: string(authority.GetUID()), JournalUID: string(journal.GetUID())}
			api := client().(*fake.FakeDynamicClient)
			cell := Cell{Name: source.Name, Namespace: source.Namespace, API: api, Now: source.Now}
			hub := Hub{API: client(), Namespace: source.Namespace, Cell: source.Name, ProviderProject: pins.Project, MaxAge: time.Minute, Now: source.Now}
			report := newObject(cell.Namespace, ReportName(pins.Device), RoleReport, Spec{Cell: cell.Name, Device: pins.Device})
			_, err := hub.api().Create(ctx, report.DeepCopy(), metav1.CreateOptions{})
			must(err)
			_, err = cell.api().Create(ctx, report.DeepCopy(), metav1.CreateOptions{})
			must(err)
			localAuthority := api.Resource(cfgMaps).Namespace(cell.Namespace)
			_, err = localAuthority.Create(ctx, authority.DeepCopy(), metav1.CreateOptions{})
			must(err)
			localJournal := api.Resource(site.JournalResource).Namespace(cell.Namespace)
			_, err = localJournal.Create(ctx, journal.DeepCopy(), metav1.CreateOptions{})
			must(err)
			must(cell.PublishPinnedFence(ctx, pins))
			reflectPinned(t, &cell, &hub, report.GetName())
			if _, ok, err := hub.PhysicalFence(ctx, pins.Device, device.UID); !ok || err != nil {
				t.Fatal("initial observation not reflected", err)
			}
			switch scenario {
			case "authority missing":
				must(localAuthority.Delete(ctx, authority.GetName(), metav1.DeleteOptions{}))
			case "journal missing":
				must(localJournal.Delete(ctx, journal.GetName(), metav1.DeleteOptions{}))
			case "authority replaced", "authority project changed":
				replacement := authority.DeepCopy()
				if scenario == "authority replaced" {
					replacement.SetUID("replacement")
				} else {
					must(unstructured.SetNestedField(replacement.Object, "other", "data", "project"))
				}
				_, err = localAuthority.Update(ctx, replacement, metav1.UpdateOptions{})
				must(err)
			case "journal replaced", "journal binding changed":
				replacement := journal.DeepCopy()
				if scenario == "journal replaced" {
					replacement.SetUID("replacement")
				} else {
					must(unstructured.SetNestedField(replacement.Object, "other", "status", "memberBinding", "providerProject"))
				}
				_, err = localJournal.Update(ctx, replacement, metav1.UpdateOptions{})
				must(err)
			case "wrong hub project":
				hub.ProviderProject = "other"
			}
			api.ClearActions()
			publishErr := cell.PublishPinnedFence(ctx, pins)
			wantPublish := scenario == "current" || scenario == "wrong hub project"
			if (publishErr == nil) != wantPublish {
				t.Fatalf("publication: %v", publishErr)
			}
			for _, action := range api.Actions() {
				if action.GetVerb() == "get" && (action.GetResource() == cfgMaps || action.GetResource() == site.JournalResource || action.GetResource() == Resource) {
					continue
				}
				if action.GetVerb() == "update" && action.GetResource() == Resource && action.GetSubresource() == "status" {
					continue
				}
				t.Fatalf("unexpected observer action %v", action)
			}
			reflectPinned(t, &cell, &hub, report.GetName())
			testReflectedAdmission(t, &hub, device, plan, binding, scenario == "current")
		})
	}
}

func testReflectedAdmission(t *testing.T, hub *Hub, source *inventory.Device, plan *ops.DeviceCommissioningPlan, binding ops.RunningHostBinding, want bool) {
	t.Helper()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx := t.Context()
	now := metav1.NewTime(hub.now())
	asset := source.DeepCopyObject().(*inventory.Device)
	asset.ResourceVersion = ""
	asset.Spec.Identity.Serial = "serial"
	asset.Status.Discovery.Inventory = &inventory.ObservedInventory{ObservedAt: now}
	asset.Status.Conditions = []metav1.Condition{{Type: inventory.ConditionIdentityMatched, Status: metav1.ConditionTrue, ObservedGeneration: asset.Generation}}
	operation, err := custody.NewCommissioning(asset, plan, ops.Creator{Username: "operator"}, "synthetic")
	must(err)
	operation.CreationTimestamp = now
	operation.UID = "new-operation"
	operation.Name = "commission-new"
	state := &ops.DeviceCustody{ObjectMeta: metav1.ObjectMeta{Name: asset.Name, Namespace: asset.Namespace, UID: "custody", Labels: map[string]string{ops.LabelDeviceUID: string(asset.UID)}}, Spec: ops.DeviceCustodySpec{State: ops.CustodyVerified, Holder: ops.Holder{Type: ops.HolderNone}}}
	scheme := runtime.NewScheme()
	must(inventory.AddToScheme(scheme))
	must(ops.AddToScheme(scheme))
	provider := kubefake.NewClientBuilder().WithScheme(scheme).WithStatusSubresource(operation).WithObjects(asset, plan.DeepCopyObject().(*ops.DeviceCommissioningPlan), operation, state).Build()
	registry := custody.NewRegistry()
	must(registry.Register(custody.DeviceCommissioningKind()))
	for _, rule := range custody.CommissioningRules() {
		must(registry.AddRule(rule))
	}
	coord := custody.Coordinator{Client: provider, Registry: registry, Sites: observerSites{hub: hub}, Now: hub.Now, Config: custody.Config{Namespace: asset.Namespace}}
	_, err = coord.Reconcile(ctx, asset.Name)
	must(err)
	must(provider.Get(ctx, kubeclient.ObjectKeyFromObject(state), state))
	must(provider.Get(ctx, kubeclient.ObjectKeyFromObject(operation), operation))
	if (state.Spec.ActiveOperation != nil) != want {
		t.Fatalf("admitted=%v, operation status=%+v", state.Spec.ActiveOperation != nil, operation.Status)
	}
	if !want {
		if operation.Status.Reason != custody.ReasonPlanNotQualified {
			t.Fatalf("unexpected rejection: %+v", operation.Status)
		}
		return
	}
	extra := state.Spec.ActiveOperation.Snapshot.Extra
	encoded, err := json.Marshal(binding)
	must(err)
	if extra[custody.RunningHostAuthorityUIDKey] != "synthetic-authority" || extra[custody.RunningHostBindingKey] != string(encoded) || extra[custody.RunningHostJournalUIDKey] != binding.JournalUID || state.Spec.ActiveOperation.Fence != 1 {
		t.Fatalf("incorrect retained observer evidence: %+v", extra)
	}
}
