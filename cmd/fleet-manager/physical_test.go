package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	crfake "sigs.k8s.io/controller-runtime/pkg/client/fake"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	"go.datum.net/fleet/internal/coordination"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/delivery"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/dynamic/fake"
	ktesting "k8s.io/client-go/testing"
)

const exampleRoute = `providerProject: provider-example
deviceNamespace: inventory
coordinatorCertDir: /credentials/coordinator
releaseCertDir: /credentials/release
projectorCertDir: /credentials/projector
hubKubeconfig: /credentials/hub/config
cell: cell-example
site: site-example
`

func routeFile(t *testing.T, content string) string {
	t.Helper()
	path := filepath.Join(t.TempDir(), "route.yaml")
	if err := os.WriteFile(path, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return path
}

type confirmedPlacementSite struct{ delivery.Site }

func (confirmedPlacementSite) PhysicalFence(context.Context, string, types.UID) (custody.SiteFence, bool, error) {
	return custody.SiteFence{}, true, nil
}

func TestPhysicalPlacement(t *testing.T) {
	route, err := readPhysicalSite(routeFile(t, exampleRoute))
	if err != nil {
		t.Fatal(err)
	}
	scheme := runtime.NewScheme()
	if err := inventory.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	meta := func(name string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: name, Namespace: "inventory", UID: types.UID(name)}
	}
	ref := func(name string) inventory.LocalReference { return inventory.LocalReference{Name: name} }
	facility := &inventory.Facility{ObjectMeta: meta("facility")}
	rack := &inventory.Rack{ObjectMeta: meta("rack"), Spec: inventory.RackSpec{FacilityRef: ref("facility")}}
	rackRef := ref("rack")
	claim := &inventory.DeviceClaim{ObjectMeta: meta("claim"), Spec: inventory.DeviceClaimSpec{Placement: inventory.Placement{RackRef: &rackRef}}}
	site := &inventory.Site{ObjectMeta: meta(route.Site), Spec: inventory.SiteSpec{FacilityRefs: []inventory.LocalReference{ref("facility")}}}
	device := &inventory.Device{ObjectMeta: meta("existing"), Spec: inventory.DeviceSpec{ClaimRef: ref("claim")}}
	ctx := context.Background()
	reader := crfake.NewClientBuilder().WithScheme(scheme).WithObjects(device, facility, claim, site, rack).Build()
	api := fake.NewSimpleDynamicClient(runtime.NewScheme())
	sites := &delivery.Sites{Sites: map[string]delivery.Site{}, Devices: map[string][]string{"fixture": {syntheticSite}}}
	if err := route.attach(sites, api, reader); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"existing", "new"} {
		if name == "new" {
			device.ObjectMeta = meta(name)
			if err := reader.Create(ctx, device); err != nil {
				t.Fatal(err)
			}
		}
		if err := reader.Get(ctx, client.ObjectKeyFromObject(device), device); err != nil {
			t.Fatal(err)
		}
		if route.placement(ctx, reader, device) == "" {
			t.Fatalf("no route for %s", name)
		}
		if _, allowed := sites.AdmissionRoute(ctx, device, &ops.DeviceWipe{}); allowed {
			t.Fatal("missing fence accepted")
		}
	}
	other := site.DeepCopyObject().(*inventory.Site)
	fixture := &inventory.Device{ObjectMeta: meta("fixture"), Spec: device.Spec}
	sites.Sites[syntheticSite] = nil
	serving := sites.Serving(fixture)
	if len(serving) != 1 || serving[0] != syntheticSite {
		t.Fatalf("fixture escaped synthetic site: %v", serving)
	}
	device.Spec.ReportedPlacement = &inventory.ReportedPlacement{FacilityRef: &inventory.LocalReference{Name: "different"}, RackRef: &rackRef}
	if route.placement(ctx, reader, device) != "" {
		t.Fatal("conflicting reported rack and facility accepted")
	}
	device.Spec.ReportedPlacement = nil
	observedRack := &inventory.Rack{ObjectMeta: meta("reported-rack"), Spec: rack.Spec}
	if err := reader.Create(ctx, observedRack); err != nil {
		t.Fatal(err)
	}
	for _, reportedRack := range []*inventory.LocalReference{nil, {Name: observedRack.Name}} {
		device.Spec.ReportedPlacement = &inventory.ReportedPlacement{FacilityRef: &inventory.LocalReference{Name: facility.Name}, RackRef: reportedRack}
		sites.Sites[route.Cell] = confirmedPlacementSite{}
		sites.Reader, sites.Registry = reader, &custody.Registry{}
		operation := &ops.DevicePowerOperation{ObjectMeta: meta("power")}
		token, ok := sites.AdmissionRoute(ctx, device, operation)
		snapshot := ops.DeviceSnapshot{Extra: map[string]string{custody.PhysicalRouteKey: token, custody.PhysicalDeviceUIDKey: string(device.UID)}}
		if !ok || !sites.Current(ctx, device, snapshot) {
			t.Fatal("expected current admission before rack replacement")
		}
		if err := reader.Delete(ctx, rack); err != nil {
			t.Fatal(err)
		}
		rack.UID += "-replacement"
		rack.ResourceVersion = ""
		if err := reader.Create(ctx, rack); err != nil {
			t.Fatal(err)
		}
		if route.placement(ctx, reader, device) == "" || sites.Current(ctx, device, snapshot) {
			t.Fatal("same-facility rack replacement must leave placement valid but invalidate old admission")
		}
	}
	device.Spec.ReportedPlacement = nil
	other.ObjectMeta = meta("other")
	if err := reader.Create(ctx, other); err != nil {
		t.Fatal(err)
	}
	if route.placement(ctx, reader, device) != "" {
		t.Fatal("overlapping Sites accepted")
	}
	for _, action := range api.Actions() {
		if action.GetVerb() == "create" {
			obj := action.(ktesting.CreateAction).GetObject().(metav1.Object)
			if !strings.HasPrefix(obj.GetName(), "fence-") {
				t.Fatal("unexpected executable handoff")
			}
		}
	}
}

func TestCommissioningNeverFallsBackToSynthetic(t *testing.T) {
	config := &physicalSite{Commissioning: true}
	sites := &delivery.Sites{Devices: map[string][]string{"server": {syntheticSite}}}
	if config.attach(sites, nil, nil) == nil {
		t.Fatal("synthetic collision accepted")
	}
}

func TestCommissioningSiteRoutesTwoDevices(t *testing.T) {
	ctx := context.Background()
	route, err := readPhysicalSite(routeFile(t, exampleRoute+"commissioning: true\n"))
	if err != nil {
		t.Fatal(err)
	}
	meta := func(name string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Name: name, Namespace: route.DeviceNamespace, UID: types.UID(name + "-uid")}
	}
	facility := &inventory.Facility{ObjectMeta: meta("facility")}
	facilityRef := inventory.LocalReference{Name: facility.Name}
	claim := &inventory.DeviceClaim{ObjectMeta: meta("claim"), Spec: inventory.DeviceClaimSpec{Placement: inventory.Placement{FacilityRef: &facilityRef}}}
	location := &inventory.Site{ObjectMeta: meta(route.Site), Spec: inventory.SiteSpec{FacilityRefs: []inventory.LocalReference{facilityRef}}}
	scheme := runtime.NewScheme()
	if err := inventory.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	otherFacility := &inventory.Facility{ObjectMeta: meta("elsewhere")}
	otherRef := inventory.LocalReference{Name: otherFacility.Name}
	otherClaim := &inventory.DeviceClaim{ObjectMeta: meta("other-claim"), Spec: inventory.DeviceClaimSpec{Placement: inventory.Placement{FacilityRef: &otherRef}}}
	otherSite := &inventory.Site{ObjectMeta: meta("other-site"), Spec: inventory.SiteSpec{FacilityRefs: []inventory.LocalReference{otherRef}}}
	if err := ops.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	reader := crfake.NewClientBuilder().WithScheme(scheme).WithObjects(facility, claim, location, otherFacility, otherSite, otherClaim).Build()
	api := fake.NewSimpleDynamicClient(runtime.NewScheme())
	registry, err := custody.DefaultRegistry()
	if err != nil {
		t.Fatal(err)
	}
	sites := &delivery.Sites{Sites: map[string]delivery.Site{}, Registry: registry, Reader: reader}
	if err := route.attach(sites, api, reader); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"alpha", "beta"} {
		device := &inventory.Device{ObjectMeta: meta(name)}
		device.Spec.ClaimRef.Name = claim.Name
		device.Spec.Identity.SystemUUID = "system-" + name
		device.Status.Discovery = &inventory.DeviceDiscovery{TLS: &inventory.ObservedTLS{PublicKeySHA256: "pin-" + name}}
		request := &ops.DeviceCommissioning{ObjectMeta: meta("request-" + name)}
		request.Spec.DeviceRef.Name = name
		request.Labels = map[string]string{ops.LabelDeviceUID: string(device.UID)}
		check := func(want bool) {
			t.Helper()
			if _, ok := sites.AdmissionRoute(ctx, device, request); ok != want {
				t.Fatalf("%s: route eligibility %v, want %v", name, ok, want)
			}
		}
		check(false)
		target := device.Namespace + "/" + name
		report := &unstructured.Unstructured{}
		report.SetAPIVersion(coordination.Resource.GroupVersion().String())
		report.SetKind(coordination.Kind)
		report.SetName(coordination.ReportName(target))
		report.SetNamespace("fleet-coordination")
		report.SetLabels(map[string]string{coordination.CellLabel: route.Cell, coordination.RoleLabel: coordination.RoleReport})
		report.Object["spec"] = map[string]any{"cell": route.Cell, "device": target}
		now := time.Now().UTC().Format(time.RFC3339Nano)
		boot := map[string]any{"target": "Pxe", "enabled": "Once", "systemUUID": device.Spec.Identity.SystemUUID, "bmcPublicKeySHA256": device.Status.Discovery.TLS.PublicKeySHA256, "observedAt": now}
		obs := map[string]any{"cell": route.Cell, "providerProject": route.ProviderProject, "deviceUID": string(device.UID), "observedAt": now, "fence": map[string]any{"seen": int64(4), "stopped": int64(4)}, "commissioningBoot": boot}
		report.Object["status"] = map[string]any{"reflected": []any{map[string]any{"clusterName": route.Cell, "observation": obs}}}
		if _, err := api.Resource(coordination.Resource).Namespace(report.GetNamespace()).Create(ctx, report, metav1.CreateOptions{}); err != nil {
			t.Fatal(err)
		}
		check(true)
		request.Spec.DeviceRef.Name = "other"
		check(false)
		request.Spec.DeviceRef.Name = name
		request.Labels[ops.LabelDeviceUID] = "other"
		check(false)
		request.Labels[ops.LabelDeviceUID] = string(device.UID)
		device.Status.Discovery.TLS.PublicKeySHA256 = "mismatched"
		check(false)
		device.Status.Discovery.TLS.PublicKeySHA256 = "pin-" + name
		device.Spec.ClaimRef.Name = otherClaim.Name
		check(false)
		device.Spec.ClaimRef.Name = claim.Name
		device.UID = "replacement"
		request.Labels[ops.LabelDeviceUID] = string(device.UID)
		check(false)
	}
}

func TestPhysicalConfigRejectsAmbiguousRoutes(t *testing.T) {
	for _, bad := range []string{exampleRoute + "cel: elsewhere\n", exampleRoute + "cell: other\n", strings.Replace(exampleRoute, "cell-example", syntheticSite, 1), exampleRoute + "devices: {}\n", exampleRoute + "commissioningDeviceUID: old\n", exampleRoute + "commissioningDeviceName: old\n", strings.Replace(exampleRoute, "/credentials/hub/config", "''", 1)} {
		if _, err := readPhysicalSite(routeFile(t, bad)); err == nil {
			t.Fatal("accepted invalid config")
		}
	}
	route, err := readPhysicalSite(routeFile(t, exampleRoute))
	if err != nil {
		t.Fatal(err)
	}
	flags := &managerFlags{}
	if err := route.checkScope(flags, ""); err != nil {
		t.Fatal(err)
	}
	flags.syntheticStaging = true
	if err := route.checkScope(flags, "other"); err == nil {
		t.Fatal("mixed provider scopes accepted")
	}
	flags.syntheticDeviceNamespace = route.DeviceNamespace
	flags.syntheticCoordinatorCertDir = route.CoordinatorCertDir
	flags.syntheticProjectorCertDir = route.ProjectorCertDir
	flags.syntheticReleaseCertDir = route.ReleaseCertDir
	if err := route.checkScope(flags, route.ProviderProject); err != nil {
		t.Fatal(err)
	}
}
