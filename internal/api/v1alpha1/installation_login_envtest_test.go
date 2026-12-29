package v1alpha1

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	"go.datum.net/fleet/internal/envteststart"
)

// TestAnAPIServerStoresTheKeysAndTheLogin installs the packaged CRDs. The
// fields of SSH login are stored and bounded, and keys and the fixed
// bootstrapConfigRef are taken only together.
func TestAnAPIServerStoresTheKeysAndTheLogin(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS required")
	}
	environment := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join("..", "..", "..", "config", "base", "crd")}, ErrorIfCRDPathMissing: true}
	config, err := envteststart.Start(environment)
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
	const key = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFBQUFB"
	installation := func(name string) *Installation {
		return &Installation{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Spec: InstallationSpec{
			MachineRef: MachineReference{Name: "machine"}, ImageRef: LocalReference{Name: "image"}, ExpectedPredecessor: InstallationPredecessor{Type: "None"},
			BootstrapConfigRef: &LocalReference{Name: SSHKeysBootstrapName}, SSHAuthorizedKeys: []string{key}}}
	}
	get := func(name string) *Installation {
		t.Helper()
		var stored Installation
		if err := api.Get(ctx, client.ObjectKey{Namespace: "default", Name: name}, &stored); err != nil {
			t.Fatal(err)
		}
		return &stored
	}

	strict := client.WithFieldValidation(api, metav1.FieldValidationStrict)
	if err := strict.Create(ctx, installation("keys")); err != nil {
		t.Fatal(err)
	}
	if spec := get("keys").Spec; !slices.Equal(spec.SSHAuthorizedKeys, []string{key}) || spec.BootstrapConfigRef == nil || spec.BootstrapConfigRef.Name != SSHKeysBootstrapName {
		t.Fatalf("stored %+v", spec)
	}
	const marker = "PRIVATE-MARKER"
	const needsName, needsKeys = "also set spec.bootstrapConfigRef.name to ssh-authorized-keys", "Add at least one SSH public key, or remove spec.bootstrapConfigRef"
	for name, test := range map[string]struct {
		change func(*InstallationSpec)
		want   string
	}{
		"keys-alone":        {func(s *InstallationSpec) { s.BootstrapConfigRef = nil }, needsName},
		"keys-and-a-secret": {func(s *InstallationSpec) { s.BootstrapConfigRef.Name = "example-bootstrap" }, needsName},
		"keys-and-no-name":  {func(s *InstallationSpec) { s.BootstrapConfigRef.Name = "" }, needsName},
		"name-alone":        {func(s *InstallationSpec) { s.SSHAuthorizedKeys = nil }, needsKeys},
		"six-keys":          {func(s *InstallationSpec) { s.SSHAuthorizedKeys = slices.Repeat([]string{marker}, 6) }, "must have at most 5 items"},
		"a-key-over-4096":   {func(s *InstallationSpec) { s.SSHAuthorizedKeys[0] = marker + strings.Repeat("a", 4097-len(marker)) }, "spec.sshAuthorizedKeys[0]"},
		"a-secret-beside-it": {func(s *InstallationSpec) {
			s.BootstrapConfigRef.Name, s.SSHAuthorizedKeys[0] = "example-bootstrap", marker
		}, needsName},
	} {
		refused := installation(name)
		test.change(&refused.Spec)
		if err := strict.Create(ctx, refused); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), test.want) || strings.Contains(err.Error(), marker) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// omitempty drops an empty list, so this one is sent as it is.
	empty := &unstructured.Unstructured{Object: map[string]any{"apiVersion": GroupVersion.String(), "kind": "Installation", "metadata": map[string]any{"name": "name-and-an-empty-list", "namespace": "default"},
		"spec": map[string]any{"machineRef": map[string]any{"name": "machine"}, "imageRef": map[string]any{"name": "image"}, "expectedPredecessor": map[string]any{"type": "None"},
			"bootstrapConfigRef": map[string]any{"name": SSHKeysBootstrapName}, "sshAuthorizedKeys": []any{}}}}
	if err := api.Create(ctx, empty); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), needsKeys) {
		t.Errorf("the name and an empty list: %v", err)
	}
	for name, change := range map[string]func(*InstallationSpec){
		"no-keys":     func(s *InstallationSpec) { s.BootstrapConfigRef, s.SSHAuthorizedKeys = nil, nil },
		"longest-key": func(s *InstallationSpec) { s.SSHAuthorizedKeys[0] = key + " " + strings.Repeat("a", 4096-len(key)-1) },
		// The manager refuses it, as it did before SSH keys.
		"a-secret": func(s *InstallationSpec) { s.BootstrapConfigRef.Name, s.SSHAuthorizedKeys = "example-bootstrap", nil },
	} {
		taken := installation(name)
		change(&taken.Spec)
		if err := strict.Create(ctx, taken); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}

	// What an Installation replaces, and that it never changes.
	const needsType = "expectedPredecessor must be None or ExistingWorkload without a name, or Installation with a nonempty name"
	for name, test := range map[string]struct {
		expects InstallationPredecessor
		want    string
	}{
		"over-none":           {InstallationPredecessor{Type: "None"}, ""},
		"over-none-named":     {InstallationPredecessor{Type: "None", Name: "first"}, needsType},
		"over-one":            {InstallationPredecessor{Type: "Installation", Name: "first"}, ""},
		"over-one-unnamed":    {InstallationPredecessor{Type: "Installation"}, needsType},
		"over-workload":       {InstallationPredecessor{Type: PredecessorExistingWorkload}, ""},
		"over-workload-named": {InstallationPredecessor{Type: PredecessorExistingWorkload, Name: "first"}, needsType},
		"over-another-type":   {InstallationPredecessor{Type: "Workload"}, "Unsupported value"},
	} {
		asked := installation(name)
		asked.Spec.ExpectedPredecessor = test.expects
		err := strict.Create(ctx, asked)
		if test.want == "" && err != nil || test.want != "" && (!apierrors.IsInvalid(err) || !strings.Contains(err.Error(), test.want)) {
			t.Errorf("%s: %v, want %q", name, err, test.want)
		}
	}
	switched := get("over-none")
	switched.Spec.ExpectedPredecessor.Type = PredecessorExistingWorkload
	if err := strict.Update(ctx, switched); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "Installation requests are immutable") {
		t.Errorf("None became ExistingWorkload: %v", err)
	}

	// The keys never change, even to others that are valid. That rests on the
	// CRD's one rule that the whole request is immutable.
	const other = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIEJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJCQkJC"
	if err := strict.Create(ctx, func() *Installation { i := installation("other-key"); i.Spec.SSHAuthorizedKeys[0] = other; return i }()); err != nil {
		t.Fatalf("the other key is not valid: %v", err)
	}
	for name, keys := range map[string][]string{"replaced": {other}, "added": {key, other}} {
		changed := get("keys")
		changed.Spec.SSHAuthorizedKeys = keys
		if err := strict.Update(ctx, changed); !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "Installation requests are immutable") {
			t.Errorf("a key was %s: %v", name, err)
		}
	}
	if stored := get("keys").Spec.SSHAuthorizedKeys; !slices.Equal(stored, []string{key}) {
		t.Fatalf("the stored keys changed: %q", stored)
	}

	// A manager that does not know the key field writes back an object without
	// it. The keys stay, and its refusal is stored.
	older := installation("keys")
	older.ResourceVersion, older.Spec.SSHAuthorizedKeys = get("keys").ResourceVersion, nil
	older.Status = InstallationStatus{Phase: "Failed"}
	if err := api.Status().Update(ctx, older); err != nil {
		t.Fatal(err)
	}
	if stored := get("keys"); stored.Status.Phase != "Failed" || len(stored.Spec.SSHAuthorizedKeys) != 1 {
		t.Fatalf("stored %+v", stored)
	}

	for _, disk := range []string{"NothingSent", "Unchanged", "MayHaveChanged", "Written"} {
		current := get("keys")
		outcome := &InstallationOutcome{Result: InstallResultFailed, StoppedAt: InstallStepWritingDisk, DiskEffect: disk, DiskProof: "None",
			Cause: &InstallationCause{Reason: "Interrupted", Side: InstallSideProviderSide, Message: "The install was interrupted on Datum's side."},
			Retry: InstallationRetry{Safety: "Unsafe", Reason: "The disk may have changed. Reinstall to replace what's on it."}, Next: InstallNextReinstall}
		current.Status = InstallationStatus{Phase: "Ready", Outcome: outcome, Login: &InstallationLogin{User: "debian", Address: "2001:db8::22"}}
		if err := api.Status().Update(ctx, current); err != nil {
			t.Fatalf("%s: %v", disk, err)
		}
		if status := get("keys").Status; status.Outcome == nil || *status.Outcome.Cause != *outcome.Cause || status.Outcome.DiskEffect != disk || status.Login == nil || *status.Login != (InstallationLogin{User: "debian", Address: "2001:db8::22"}) {
			t.Fatalf("stored %+v", status)
		}
	}
	current := get("keys")
	current.Status.Login = &InstallationLogin{User: "debian"}
	if err := api.Status().Update(ctx, current); err != nil {
		t.Fatalf("a login with no address: %v", err)
	}
	if login := get("keys").Status.Login; login == nil || *login != (InstallationLogin{User: "debian"}) {
		t.Fatalf("stored login %+v", login)
	}
	for name, status := range map[string]InstallationStatus{
		"a disk effect of its own": {Outcome: &InstallationOutcome{Result: InstallResultFailed, DiskEffect: "Unknown", Retry: InstallationRetry{Safety: "Safe"}, Next: InstallNextTryAgain}},
		"a result of its own":      {Outcome: &InstallationOutcome{Result: "Succeeded", DiskEffect: "Written", Retry: InstallationRetry{Safety: "Safe"}, Next: InstallNextNone}},
		"a staff next request":     {Outcome: &InstallationOutcome{Result: InstallResultFailed, DiskEffect: "Unchanged", Retry: InstallationRetry{Safety: "Safe"}, Next: "ResetBMC"}},
		"a customer step of none":  {Progress: &InstallationProgress{Steps: []InstallationStep{{Name: "WritingImage", State: InstallStepRunning}}}},
		"a step state of its own":  {Progress: &InstallationProgress{Steps: []InstallationStep{{Name: InstallStepWritingDisk, State: "Stalled"}}}},
		"a login with no user":     {Login: &InstallationLogin{Address: "192.0.2.10"}},
		"a login user too long":    {Login: &InstallationLogin{User: strings.Repeat("a", 33), Address: "192.0.2.10"}},
		"a login user for a shell": {Login: &InstallationLogin{User: "a;b", Address: "192.0.2.10"}},
		"an address for a shell":   {Login: &InstallationLogin{User: "debian", Address: "192.0.2.10;b"}},
		"a login address too long": {Login: &InstallationLogin{User: "debian", Address: strings.Repeat("1", 46)}},
	} {
		current := get("keys")
		current.Status = status
		if err := api.Status().Update(ctx, current); !apierrors.IsInvalid(err) {
			t.Errorf("%s: %v", name, err)
		}
	}

	image := func(name, user string) *MachineImage {
		return &MachineImage{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Spec: MachineImageSpec{Availability: ImageAvailable,
			Definition: &ImageDefinition{DisplayName: "Example Linux 1.2", BuildDate: "2026-12-15", Family: "example-linux", Version: "1.2", Architecture: "amd64", FirmwareModes: []string{FirmwareUEFI}, Digest: "sha256:" + strings.Repeat("ab", 32), LoginUser: user}}}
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
