package networktelemetry

import (
	"context"
	"errors"
	"maps"
	"reflect"
	"testing"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
)

func TestReplacement(t *testing.T) {
	now := time.Unix(100, 0)
	scope := Scope{"authority", "inventory", "switch", "uid-a", "target-revision-a"}
	approved := Approval{Scope: scope, Cluster: "cluster", Site: "site", DeviceLabel: "switch", VerifiedAt: now, ValidUntil: now.Add(time.Hour), Mappings: []Mapping{{"left", "Eth/1", 907}, {"right", "Eth/2", 81}}}
	device := inventory.Device{ObjectMeta: metav1.ObjectMeta{Namespace: "inventory", Name: "switch", UID: "uid-a", ResourceVersion: "v1"}, Spec: inventory.DeviceSpec{Components: []inventory.Component{{ID: "left", Type: "NetworkPort"}, {ID: "right", Type: "NetworkPort"}}}}
	exact := func(plan Plan, ports ...Mapping) {
		t.Helper()
		var want []map[string]string
		for index, port := range ports {
			if len(plan.Ports) != len(ports) || plan.Ports[index].Mapping != port {
				t.Fatal(plan)
			}
			for _, family := range []string{"fleet_network_receive_bytes_total", "fleet_network_transmit_bytes_total"} {
				want = append(want, map[string]string{"__name__": family, "cluster": "cluster", "site": "site", "device": "switch", "resource_namespace": "inventory", "resource_name": "switch", "device_uid": "uid-a", "component_id": port.ComponentID, "interface": port.IfName})
			}
		}
		if len(ports) > 0 {
			want = append(want, map[string]string{"__name__": "fleet_network_device_info", "cluster": "cluster", "site": "site", "device": "switch", "resource_namespace": "inventory", "resource_name": "switch", "device_uid": "uid-a", "component_id": "", "interface": ""})
		}
		if len(plan.Ports) != len(ports) || !reflect.DeepEqual(plan.StaffMatches(), want) {
			t.Fatal(plan.StaffMatches(), want)
		}
	}
	checkEmpty := func() {
		t.Helper()
		plan := Desired(scope, &device, &approved, now)
		if plan.Scope != scope || len(plan.Ports) != 0 || len(plan.StaffMatches()) != 0 {
			t.Fatalf("unexpected scope or assignments: %+v", plan)
		}
	}
	checkEmpty()
	device.Spec.NetworkTelemetryPorts = []string{"right", "left", "not-approved"}
	plan := Desired(scope, &device, &approved, now)
	exact(plan, approved.Mappings...)
	revised := approved
	revised.Scope.TargetRevision = "mapping-b"
	revised.Mappings = append([]Mapping(nil), approved.Mappings...)
	revised.Mappings[0].IfIndex = 82
	replacement := Desired(revised.Scope, &device, &revised, now)
	exact(replacement, revised.Mappings...)
	exact(Desired(revised.Scope, &device, &approved, now))
	if replacement.DeviceVersion != plan.DeviceVersion || plan.DeviceVersion != "v1" || replacement.Scope.TargetRevision == plan.Scope.TargetRevision {
		t.Fatal(replacement, plan)
	}
	if len(plan.Ports) != 2 || plan.Ports[0].Mapping.IfIndex != 907 || plan.Ports[1].Mapping.IfIndex != 81 || len(plan.StaffMatches()) != 5 || plan.Expires != approved.ValidUntil {
		t.Fatal(plan)
	}
	for i, assignment := range plan.Ports {
		for offset, family := range []string{"fleet_network_receive_bytes_total", "fleet_network_transmit_bytes_total"} {
			match := plan.StaffMatches()[2*i+offset]
			if match["__name__"] != family || match["device_uid"] != scope.UID || match["component_id"] != assignment.Mapping.ComponentID || match["interface"] != assignment.Mapping.IfName {
				t.Fatal(match)
			}
			delete(match, "__name__")
			if !maps.Equal(match, assignment.CounterLabels) {
				t.Fatal(match)
			}
		}
	}
	device.Spec.NetworkTelemetryPorts = []string{"right"}
	exact(Desired(scope, &device, &approved, now), approved.Mappings[1])
	device.Spec.NetworkTelemetryPorts = nil
	exact(Desired(scope, &device, &approved, now))
	device.Spec.NetworkTelemetryPorts = []string{"right"}
	if plan := Desired(scope, &device, &approved, now); len(plan.Ports) != 1 || plan.Ports[0].Mapping.IfIndex != 81 || len(plan.StaffMatches()) != 3 {
		t.Fatal(plan)
	}
	device.UID = "uid-b"
	checkEmpty()
	device.UID = "uid-a"
	approved.Scope.TargetRevision = "rebound"
	checkEmpty()
	approved.Scope = scope
	approved.Mappings[0].IfIndex = 81
	checkEmpty()
	approved.Mappings[0].IfIndex = 907
	device.Spec.Components[1].Type = "PowerOutlet"
	checkEmpty()
	device.Spec.Components[1].Type = "NetworkPort"
	now = approved.ValidUntil
	checkEmpty()
}

func TestNamedRead(t *testing.T) {
	scope := Scope{"root", "ns", "name", "uid", "rev"}
	scheme := runtime.NewScheme()
	if err := inventory.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	reader := Reader{"root", fake.NewClientBuilder().WithScheme(scheme).Build()}
	approval := &Approval{Scope: scope}
	plan, err := reader.Read(t.Context(), scope, approval, time.Now)
	if err != nil || len(plan.Ports) != 0 || plan.Scope != scope {
		t.Fatal(plan, err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	now := time.Now()
	device := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "name", Namespace: "ns", UID: "uid", ResourceVersion: "1"}, Spec: inventory.DeviceSpec{NetworkTelemetryPorts: []string{"port"}, Components: []inventory.Component{{ID: "port", Type: "NetworkPort"}}}}
	reader.Client = fake.NewClientBuilder().WithScheme(scheme).WithObjects(device).Build()
	approval.Cluster, approval.Site, approval.DeviceLabel = "cluster", "site", "switch"
	approval.VerifiedAt, approval.ValidUntil = now, now.Add(time.Hour)
	approval.Mappings = []Mapping{{"port", "Eth/1", 907}}
	plan, err = reader.Read(ctx, scope, approval, time.Now)
	if err != nil || plan.Scope != scope || len(plan.Ports) != 1 || plan.Ports[0].Mapping != approval.Mappings[0] {
		t.Fatal(plan, err)
	}
	reader.Client = fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
		return &apierrors.StatusError{ErrStatus: metav1.Status{Reason: metav1.StatusReasonForbidden}}
	}}).Build()
	plan, err = reader.Read(ctx, scope, approval, time.Now)
	if !apierrors.IsForbidden(err) || plan.Scope != scope || len(plan.Ports) != 0 || len(plan.StaffMatches()) != 0 {
		t.Fatal(plan, err)
	}
	cancel()
	reader.Client = fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
		return context.Canceled
	}}).Build()
	plan, err = reader.Read(ctx, scope, approval, time.Now)
	if !errors.Is(err, context.Canceled) || len(plan.StaffMatches()) != 0 {
		t.Fatal(plan, err)
	}
	reader.Authority = "other"
	if _, err := reader.Read(ctx, scope, approval, time.Now); err != nil {
		t.Fatal("cross-authority GET", err)
	}
}
