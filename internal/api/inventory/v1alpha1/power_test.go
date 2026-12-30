package v1alpha1

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"go.datum.net/fleet/internal/envteststart"
)

func TestPowerDeclarations(t *testing.T) {
	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	for _, kind := range []string{"PowerPanel", "PowerPanelList"} {
		if _, err := scheme.New(GroupVersion.WithKind(kind)); err != nil {
			t.Fatal(err)
		}
	}
	panel := PowerPanel{Spec: PowerPanelSpec{PhysicalMetadata: PhysicalMetadata{DisplayName: "Example"}, FacilityRef: LocalReference{Name: "example"}}}
	if errs := admit(t, "PowerPanel", object(t, panel), nil); len(errs) != 0 {
		t.Fatal(errs)
	}
	feed := PowerFeed{Spec: PowerFeedSpec{PhysicalMetadata: PhysicalMetadata{DisplayName: "Example"}, FacilityRef: LocalReference{Name: "example"}, PanelRef: &PanelReference{Name: "example", UID: "synthetic"}, Designation: "Redundant", Terminations: []PowerFeedTermination{{ID: "out", Name: "Out", Type: "PowerOutlet"}}}}
	for _, pct := range []int32{-1, 0, 100, 101} {
		feed.Spec.MaxUtilizationPercent = &pct
		if valid := len(admit(t, "PowerFeed", object(t, feed), nil)) == 0; valid != (pct >= 0 && pct <= 100) {
			t.Fatal(pct)
		}
	}
	feed.Spec.MaxUtilizationPercent = nil
	feed.Spec.PanelRef.UID = ""
	if len(admit(t, "PowerFeed", object(t, feed), nil)) == 0 {
		t.Fatal("accepted empty panel UID")
	}
	device := syntheticDevice()
	device.Spec.Interfaces = nil
	device.Spec.TopologyAuthority = "Cable"
	zero := int32(0)
	one := int32(1)
	for _, tc := range []struct {
		kind, leg          string
		maximum, allocated *int32
		valid              bool
	}{{"PowerInlet", "", nil, &zero, true}, {"PowerInlet", "", &zero, &one, false}, {"PowerOutlet", "A", nil, nil, true}, {"PowerOutlet", "D", nil, nil, false}, {"PowerInlet", "B", nil, nil, false}, {"NetworkPort", "", &zero, nil, false}} {
		device.Spec.Components = []InstalledComponent{{Component: Component{ID: "p", Name: "P", Type: tc.kind}, FeedLeg: tc.leg, MaximumDrawW: tc.maximum, AllocatedDrawW: tc.allocated}}
		if valid := len(admit(t, "Device", object(t, device), nil)) == 0; valid != tc.valid {
			t.Fatalf("%+v", tc)
		}
	}
}

func TestInstalledPowerSSA(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("requires disposable apiserver")
	}
	environment := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join(inventoryRoot, "crds")}}
	config, err := envteststart.Start(environment)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := environment.Stop(); err != nil {
			t.Error(err)
		}
	})
	api, err := client.New(config, client.Options{})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	device := syntheticDevice()
	device.Namespace = "default"
	device.Spec.Interfaces = nil
	device.Spec.TopologyAuthority = "Cable"
	target := &unstructured.Unstructured{Object: object(t, device)}
	if err := api.Create(ctx, target); err != nil {
		t.Fatal(err)
	}
	apply := func(manager, components string) error {
		body := fmt.Sprintf(`{"apiVersion":"fleet.datumapis.com/v1alpha1","kind":"Device","metadata":{"name":%q,"namespace":"default"},"spec":{"components":%s}}`, target.GetName(), components)
		return api.Patch(ctx, target, client.RawPatch("application/apply-patch+yaml", []byte(body)), client.FieldOwner(manager), client.FieldValidation(metav1.FieldValidationStrict))
	}
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	must(apply("power-a", `[{"id":"p","name":"P","type":"PowerInlet","maximumDrawW":0,"allocatedDrawW":0}]`))
	must(apply("power-b", `[{"id":"p","connector":"C14"},{"id":"q","name":"Q","type":"PowerOutlet","feedLeg":"B"}]`))
	must(apply("power-a", `[{"id":"p","name":"P","type":"PowerInlet","maximumDrawW":0}]`))
	if err := apply("power-a", `[{"id":"p","name":"P","type":"PowerInlet","maximumDrawW":0,"connector":"other"}]`); !apierrors.IsConflict(err) {
		t.Fatalf("expected conflict: %v", err)
	}
	must(api.Get(ctx, client.ObjectKeyFromObject(target), target))
	owned := map[string][]byte{}
	for _, entry := range target.GetManagedFields() {
		if entry.FieldsV1 != nil {
			owned[entry.Manager] = entry.FieldsV1.Raw
		}
	}
	if !bytes.Contains(owned["power-a"], []byte(`"f:maximumDrawW"`)) || bytes.Contains(owned["power-a"], []byte(`"f:allocatedDrawW"`)) || bytes.Contains(owned["power-a"], []byte(`"f:connector"`)) || !bytes.Contains(owned["power-b"], []byte(`"f:connector"`)) || !bytes.Contains(owned["power-b"], []byte(`"f:feedLeg"`)) {
		t.Fatalf("unexpected power field owners: %s", owned)
	}
	items, _, err := unstructured.NestedSlice(target.Object, "spec", "components")
	must(err)
	if len(items) != 2 {
		t.Fatal(items)
	}
	for _, item := range items {
		entry := item.(map[string]any)
		switch entry["id"] {
		case "p":
			if _, has := entry["allocatedDrawW"]; has || entry["maximumDrawW"] != int64(0) || entry["connector"] != "C14" {
				t.Fatal(entry)
			}
		case "q":
			if entry["feedLeg"] != "B" {
				t.Fatal(entry)
			}
		default:
			t.Fatal(entry)
		}
	}
}
