package v1alpha1

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	extensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"go.datum.net/fleet/internal/envteststart"
)

const labelRule = "a new image definition needs a displayName and a buildDate"

// TestAnAPIServerKeepsOlderImageDefinitionsUsable stores a definition under
// the schema from before the label fields, then installs the packaged schema.
// The older definition can still be withdrawn and restored, a new one without
// the label is refused, and an Installation's status stores the label.
func TestAnAPIServerKeepsOlderImageDefinitionsUsable(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS required")
	}
	packaged := loadCRDs(t)
	images := packaged["machineimages.metal.datumapis.com"]
	older := images.DeepCopy()
	spec := older.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
	spec.XValidations = slices.DeleteFunc(spec.XValidations, func(rule extensionsv1.ValidationRule) bool { return rule.Message == labelRule })
	if len(spec.XValidations) != len(images.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"].XValidations)-1 {
		t.Fatal("the packaged schema has no label rule to remove")
	}
	older.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"] = spec
	environment := &envtest.Environment{CRDs: []*extensionsv1.CustomResourceDefinition{older, packaged["installations.metal.datumapis.com"]}}
	config, err := envteststart.Start(environment)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = environment.Stop() })
	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	if err := extensionsv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	api, err := client.New(config, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	image := func(name, displayName, buildDate string) *MachineImage {
		return &MachineImage{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Spec: MachineImageSpec{Availability: ImageAvailable,
			Definition: &ImageDefinition{DisplayName: displayName, BuildDate: buildDate, Family: "example-linux", Version: "1.2", Architecture: "amd64", FirmwareModes: []string{FirmwareUEFI}, Digest: "sha256:" + strings.Repeat("ab", 32)}}}
	}
	if err := api.Create(ctx, image("older", "", "")); err != nil {
		t.Fatal(err)
	}

	current := &extensionsv1.CustomResourceDefinition{}
	if err := api.Get(ctx, client.ObjectKey{Name: images.Name}, current); err != nil {
		t.Fatal(err)
	}
	current.Spec = images.Spec
	if err := api.Update(ctx, current); err != nil {
		t.Fatal(err)
	}
	// The API server applies a CRD update shortly after it stores it.
	deadline := time.Now().Add(30 * time.Second)
	for attempt := 0; ; attempt++ {
		err := api.Create(ctx, image(fmt.Sprintf("unlabelled-%d", attempt), "", ""))
		if apierrors.IsInvalid(err) && strings.Contains(err.Error(), labelRule) {
			break
		} else if err != nil {
			t.Fatalf("a new unlabelled definition: %v", err)
		}
		if time.Now().After(deadline) {
			t.Fatal("the packaged schema never refused a new definition without its label")
		}
		time.Sleep(200 * time.Millisecond)
	}

	stored := &MachineImage{}
	for _, availability := range []string{ImageWithdrawn, ImageAvailable} {
		if err := api.Get(ctx, client.ObjectKey{Namespace: "default", Name: "older"}, stored); err != nil {
			t.Fatal(err)
		}
		stored.Spec.Availability = availability
		if err := api.Update(ctx, stored); err != nil {
			t.Fatalf("setting an older definition %s: %v", availability, err)
		}
	}
	stored.Spec.Definition.DisplayName, stored.Spec.Definition.BuildDate = "Example Linux 1.2", "2026-12-15"
	if err := api.Update(ctx, stored); !apierrors.IsInvalid(err) {
		t.Fatalf("labelling an older definition: %v", err)
	}
	for name, test := range map[string][2]string{"no-build-date": {"Example Linux 1.2", ""}, "no-display-name": {"", "2026-12-15"}, "a-timestamp": {"Example Linux 1.2", "2026-12-15T00:00:00Z"}, "a-newline": {"Example\nLinux", "2026-12-15"}} {
		if err := api.Create(ctx, image(name, test[0], test[1])); !apierrors.IsInvalid(err) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := api.Create(ctx, image("labelled", "Example Linux 1.2", "2026-12-15")); err != nil {
		t.Fatal(err)
	}
	if err := api.Get(ctx, client.ObjectKey{Namespace: "default", Name: "labelled"}, stored); err != nil || stored.Spec.Definition.DisplayName != "Example Linux 1.2" || stored.Spec.Definition.BuildDate != "2026-12-15" {
		t.Fatalf("stored %+v, %v", stored.Spec.Definition, err)
	}

	installation := &Installation{ObjectMeta: metav1.ObjectMeta{Name: "install", Namespace: "default"}, Spec: InstallationSpec{
		MachineRef: MachineReference{Name: "machine"}, ImageRef: LocalReference{Name: "labelled"}, ExpectedPredecessor: InstallationPredecessor{Type: "None"}}}
	if err := api.Create(ctx, installation); err != nil {
		t.Fatal(err)
	}
	want := ResolvedImage{Name: "labelled", Digest: "sha256:" + strings.Repeat("ab", 32), DisplayName: "Example Linux 1.2", BuildDate: "2026-12-15"}
	installation.Status.ResolvedImage = &want
	if err := api.Status().Update(ctx, installation); err != nil {
		t.Fatal(err)
	}
	kept := &Installation{}
	if err := api.Get(ctx, client.ObjectKeyFromObject(installation), kept); err != nil || kept.Status.ResolvedImage == nil || *kept.Status.ResolvedImage != want {
		t.Fatalf("stored resolvedImage %+v, %v", kept.Status.ResolvedImage, err)
	}
}
