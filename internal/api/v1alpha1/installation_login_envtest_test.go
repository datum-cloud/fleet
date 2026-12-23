package v1alpha1

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
)

// TestAnAPIServerStoresTheLoginAndNotTheKeys installs the packaged CRDs. The
// status and image fields of SSH login are stored and bounded. The key field
// is not served yet, so a key is dropped, or the create refused under strict
// validation, which is what the portal asks for.
func TestAnAPIServerStoresTheLoginAndNotTheKeys(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS required")
	}
	environment := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join("..", "..", "..", "config", "base", "crd")}, ErrorIfCRDPathMissing: true}
	config, err := environment.Start()
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = environment.Stop() })
	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	api, err := client.New(config, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	installation := func(name string) *Installation {
		return &Installation{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Spec: InstallationSpec{
			MachineRef: MachineReference{Name: "machine"}, ImageRef: LocalReference{Name: "image"}, ExpectedPredecessor: InstallationPredecessor{Type: "None"},
			SSHAuthorizedKeys: []string{"ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFB"}}}
	}
	get := func(name string) *Installation {
		t.Helper()
		var stored Installation
		if err := api.Get(ctx, client.ObjectKey{Namespace: "default", Name: name}, &stored); err != nil {
			t.Fatal(err)
		}
		return &stored
	}

	dropped := installation("dropped")
	if err := api.Create(ctx, dropped); err != nil {
		t.Fatal(err)
	}
	if keys := get("dropped").Spec.SSHAuthorizedKeys; keys != nil {
		t.Fatalf("the API server kept %q", keys)
	}
	err = client.WithFieldValidation(api, metav1.FieldValidationStrict).Create(ctx, installation("strict"))
	if !apierrors.IsBadRequest(err) || !strings.Contains(err.Error(), "spec.sshAuthorizedKeys") {
		t.Fatalf("a strict create: %v", err)
	}
	if err := api.Get(ctx, client.ObjectKey{Namespace: "default", Name: "strict"}, &Installation{}); !apierrors.IsNotFound(err) {
		t.Fatalf("a refused create stored an object: %v", err)
	}

	for _, disk := range []string{DiskUnchanged, DiskMayHaveChanged, DiskInstalled} {
		current := get("dropped")
		current.Status = InstallationStatus{Phase: "Ready", Disk: disk, Login: &InstallationLogin{User: "debian", Address: "2001:db8::22"}}
		if err := api.Status().Update(ctx, current); err != nil {
			t.Fatalf("%s: %v", disk, err)
		}
		if status := get("dropped").Status; status.Disk != disk || status.Login == nil || *status.Login != (InstallationLogin{User: "debian", Address: "2001:db8::22"}) {
			t.Fatalf("stored %+v", status)
		}
	}
	current := get("dropped")
	current.Status.Login = &InstallationLogin{User: "debian"}
	if err := api.Status().Update(ctx, current); err != nil {
		t.Fatalf("a login with no address: %v", err)
	}
	if login := get("dropped").Status.Login; login == nil || *login != (InstallationLogin{User: "debian"}) {
		t.Fatalf("stored login %+v", login)
	}
	for name, status := range map[string]InstallationStatus{
		"a disk value of its own":  {Disk: "Unknown"},
		"a disk value in lower":    {Disk: "installed"},
		"a login with no user":     {Login: &InstallationLogin{Address: "192.0.2.10"}},
		"a login user too long":    {Login: &InstallationLogin{User: strings.Repeat("a", 33), Address: "192.0.2.10"}},
		"a login user for a shell": {Login: &InstallationLogin{User: "a;b", Address: "192.0.2.10"}},
		"an address for a shell":   {Login: &InstallationLogin{User: "debian", Address: "192.0.2.10;b"}},
		"a login address too long": {Login: &InstallationLogin{User: "debian", Address: strings.Repeat("1", 46)}},
	} {
		current := get("dropped")
		current.Status = status
		if err := api.Status().Update(ctx, current); !apierrors.IsInvalid(err) {
			t.Errorf("%s: %v", name, err)
		}
	}

	image := func(name, user string) *MachineImage {
		return &MachineImage{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Spec: MachineImageSpec{Availability: ImageAvailable,
			Definition: &ImageDefinition{Family: "example-linux", Version: "1.2", Architecture: "amd64", FirmwareModes: []string{FirmwareUEFI}, Digest: "sha256:" + strings.Repeat("ab", 32), LoginUser: user}}}
	}
	if err := api.Create(ctx, image("with-user", "debian")); err != nil {
		t.Fatal(err)
	}
	var stored MachineImage
	if err := api.Get(ctx, client.ObjectKey{Namespace: "default", Name: "with-user"}, &stored); err != nil || stored.Spec.Definition.LoginUser != "debian" {
		t.Fatalf("stored %+v, %v", stored.Spec.Definition, err)
	}
	for name, user := range map[string]string{"capital": "Debian", "digit-first": "1user", "space": "a b", "shell": "a;b", "newline": "a\n", "long": strings.Repeat("a", 33)} {
		if err := api.Create(ctx, image(name, user)); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "loginUser") {
			t.Errorf("%s: %v", name, err)
		}
	}
}
