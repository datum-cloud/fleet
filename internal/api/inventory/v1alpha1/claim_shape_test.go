package v1alpha1

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"go.datum.net/fleet/internal/envteststart"
)

// TestClaimNamesItsModel pins the claim's shape: a required DeviceType
// reference and an optional expected serial. The manufacturer and model are
// the DeviceType's, never repeated as text.
func TestClaimNamesItsModel(t *testing.T) {
	claim := syntheticClaim()
	claim.Spec.ExpectedSerial = "SYNTHETIC-0001"
	if errs := admit(t, "DeviceClaim", object(t, claim), nil); len(errs) > 0 {
		t.Fatal(errs)
	}
	missing := object(t, syntheticClaim())
	delete(missing["spec"].(map[string]any), "deviceTypeRef")
	if errs := admit(t, "DeviceClaim", missing, nil); len(errs) == 0 {
		t.Error("a claim without a DeviceType was accepted")
	}
	empty := object(t, syntheticClaim())
	empty["spec"].(map[string]any)["expectedSerial"] = ""
	if errs := admit(t, "DeviceClaim", empty, nil); len(errs) == 0 {
		t.Error("an empty expected serial was accepted")
	}
	properties := loadCRDs(t)["DeviceClaim"].Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].Properties
	if _, ok := properties["expectedIdentity"]; ok {
		t.Error("the claim still carries a free-text expected identity")
	}
	// Staff correct the planned model by changing the reference; placement
	// stays immutable.
	next := syntheticClaim()
	next.Spec.DeviceTypeRef.Name = "example-2u"
	if errs := admit(t, "DeviceClaim", object(t, next), object(t, syntheticClaim())); len(errs) > 0 {
		t.Errorf("changing the planned model was rejected: %v", errs)
	}
}

func TestClaimFitsModel(t *testing.T) {
	height := func(units float64) *DeviceType {
		return &DeviceType{ObjectMeta: metav1.ObjectMeta{Name: "example"}, Spec: DeviceTypeSpec{ModelShape: &ModelShape{HeightUnits: &units}}}
	}
	units := func(span int32) *DeviceClaim {
		claim := syntheticClaim()
		claim.Spec.Placement.Height = span
		return &claim
	}
	membership := syntheticClaim()
	membership.Spec.Placement = Placement{Scope: "RackMembership", RackRef: &LocalReference{Name: "rack-01"}}
	zeroU := syntheticClaim()
	zeroU.Spec.Placement = Placement{Scope: "ZeroU", RackRef: &LocalReference{Name: "rack-01"}, Face: "rear", Side: RackSideLeft}
	for name, test := range map[string]struct {
		claim *DeviceClaim
		model *DeviceType
		fits  bool
	}{
		"same height":                 {units(2), height(2), true},
		"taller than the model":       {units(2), height(1), false},
		"shorter than the model":      {units(1), height(2), false},
		"zero-U model in rack units":  {units(1), height(0), false},
		"fractional model height":     {units(1), height(1.5), false},
		"no recorded shape":           {units(4), &DeviceType{}, true},
		"shape without a height":      {units(4), &DeviceType{Spec: DeviceTypeSpec{ModelShape: &ModelShape{}}}, true},
		"rack membership has no span": {&membership, height(2), true},
		"zero-U on a zero-U model":    {&zeroU, height(0), true},
		"zero-U on a 1U model":        {&zeroU, height(1), false},
		"zero-U with no shape":        {&zeroU, &DeviceType{}, true},
	} {
		err := ClaimFitsModel(test.claim, test.model)
		if (err == nil) != test.fits {
			t.Errorf("%s: fits=%v, err=%v", name, test.fits, err)
		}
		if err != nil && !strings.Contains(err.Error(), "does not match") {
			t.Errorf("%s: unexpected message %q", name, err)
		}
	}
}

// TestClaimModelAgainstTheAPIServer checks a real API server refuses a claim
// without a DeviceType and stores its model reference and expected serial.
func TestClaimModelAgainstTheAPIServer(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS required for the API server checks")
	}
	environment := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join(inventoryRoot, "crds")}, ErrorIfCRDPathMissing: true}
	config, err := envteststart.Start(environment)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := environment.Stop(); err != nil {
			t.Error(err)
		}
	})
	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := corev1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	api, err := client.New(config, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := api.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "fleet-system"}}); err != nil {
		t.Fatal(err)
	}
	claim := syntheticClaim()
	claim.TypeMeta = metav1.TypeMeta{}
	claim.Spec.DeviceTypeRef.Name = ""
	if err := api.Create(ctx, &claim); !apierrors.IsInvalid(err) {
		t.Fatalf("a claim without a DeviceType: %v", err)
	}
	claim.Spec.DeviceTypeRef.Name = "server-2u"
	claim.Spec.ExpectedSerial = "SYNTHETIC-0001"
	if err := api.Create(ctx, &claim); err != nil {
		t.Fatal(err)
	}
	stored := &DeviceClaim{}
	if err := api.Get(ctx, client.ObjectKeyFromObject(&claim), stored); err != nil {
		t.Fatal(err)
	}
	if stored.Spec.DeviceTypeRef.Name != "server-2u" || stored.Spec.ExpectedSerial != "SYNTHETIC-0001" {
		t.Fatalf("stored claim lost its model or serial: %+v", stored.Spec)
	}
}
