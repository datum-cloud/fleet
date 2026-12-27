package sshkeys

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json"
	"encoding/pem"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/envteststart"
)

// TestTheAPIServerRefusesPrivateKeysAndStoresPublicOnes installs the packaged
// CRD. A private key must be refused before it is stored, and no error may
// repeat it. Every entry the manager accepts must pass.
func TestTheAPIServerRefusesPrivateKeysAndStoresPublicOnes(t *testing.T) {
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS required")
	}
	environment := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join("..", "..", "config", "base", "crd")}, ErrorIfCRDPathMissing: true}
	config, err := envteststart.Start(environment)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = environment.Stop() })
	scheme := runtime.NewScheme()
	if err := fleetv1.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	api, err := client.New(config, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	installation := func(name string, keys ...string) *fleetv1.Installation {
		return &fleetv1.Installation{TypeMeta: metav1.TypeMeta{APIVersion: fleetv1.GroupVersion.String(), Kind: "Installation"}, ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Spec: fleetv1.InstallationSpec{
			MachineRef: fleetv1.MachineReference{Name: "machine"}, ImageRef: fleetv1.LocalReference{Name: "image"}, ExpectedPredecessor: fleetv1.InstallationPredecessor{Type: "None"},
			BootstrapConfigRef: &fleetv1.LocalReference{Name: fleetv1.SSHKeysBootstrapName}, SSHAuthorizedKeys: keys}}
	}

	// Every type, with everything the manager lets stand around a key.
	accepted, seen := acceptedKeys(t), map[string]bool{}
	for name, key := range accepted {
		seen[strings.Fields(key)[0]] = true
		for how, change := range spacing {
			if err := api.Create(ctx, installation("accepted", change(key)), client.DryRunAll); err != nil {
				t.Errorf("%s, %s: %v", name, how, err)
			}
		}
	}
	for _, kind := range keyTypes {
		if !seen[kind] {
			t.Errorf("no %s key was tried", kind)
		}
	}
	stored := installation("stored", accepted["ed25519"], accepted["rsa 16384"], accepted["ecdsa 521"], accepted["sk ed25519"], accepted["sk ecdsa"])
	if err := api.Create(ctx, stored); err != nil {
		t.Fatal(err)
	}

	_, edKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	rsaPrivate, err := rsa.GenerateKey(rand.Reader, 2048)
	if err != nil {
		t.Fatal(err)
	}
	encoded := func(block *pem.Block, err error) string {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		return string(pem.EncodeToMemory(block))
	}
	openSSH := encoded(ssh.MarshalPrivateKey(edKey, "alice@example.com"))
	pkcs1 := encoded(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(rsaPrivate)}, nil)
	joined := func(private string) string { return strings.ReplaceAll(private, "\n", "") }
	body := func(private string) string {
		lines := strings.Split(strings.TrimSpace(private), "\n")
		return strings.Join(lines[1:len(lines)-1], "")
	}
	good := newKey(t)
	const isPrivate, notPublic = "This entry holds a private key.", "If you sent a private key, replace it."
	refused := map[string]struct{ entry, want string }{
		"openssh":                  {openSSH, isPrivate},
		"openssh-one-line":         {joined(openSSH), isPrivate},
		"openssh-spaces":           {strings.ReplaceAll(openSSH, "\n", " "), isPrivate},
		"rsa":                      {pkcs1, isPrivate},
		"rsa-one-line":             {joined(pkcs1), isPrivate},
		"over-the-length":          {strings.Repeat(pkcs1, 3), "Too long"},
		"after-a-public-key":       {good + " " + joined(openSSH), isPrivate},
		"on-the-line-after-a-key":  {good + "\n" + openSSH, isPrivate},
		"no-header":                {body(openSSH), notPublic},
		"no-header-rsa":            {body(pkcs1), notPublic},
		"no-header-under-a-type":   {"ssh-ed25519 " + body(openSSH), notPublic},
		"no-header-on-second-line": {good + "\n" + body(openSSH), notPublic},
		"putty":                    {"PuTTY-User-Key-File-3: ssh-ed25519\nPrivate-Lines: 1\n" + body(openSSH), notPublic},
		"carriage-return":          {good + "\r", notPublic},
		"line-feed":                {good + "\n", notPublic},
		"options":                  {"restrict " + good, notPublic},
		"certificate":              {"ssh-ed25519-cert-v01@openssh.com " + strings.Fields(good)[1], notPublic},
		"dsa":                      {"ssh-dss AAAA", notPublic},
		"empty":                    {"", notPublic},
	}
	secrets := []string{body(openSSH)[60:100], body(pkcs1)[60:100], "BEGIN", "b3BlbnNzaC1rZXkt", strings.Fields(good)[1]}
	check := func(name, want string, err error) {
		t.Helper()
		if !apierrors.IsInvalid(err) || !strings.Contains(err.Error(), "spec.sshAuthorizedKeys[1]: ") || !strings.Contains(err.Error(), want) {
			t.Errorf("%s: %.300v", name, err)
			return
		}
		// The whole answer, which audit logs can hold, not only its message.
		status := apierrors.APIStatus(nil)
		if s, ok := err.(apierrors.APIStatus); ok {
			status = s
		}
		answer, marshalErr := json.Marshal(status.Status())
		if marshalErr != nil {
			t.Fatal(marshalErr)
		}
		for _, secret := range secrets {
			if strings.Contains(string(answer), secret) {
				t.Errorf("%s: the answer repeats the entry", name)
			}
		}
	}
	for name, test := range refused {
		check(name, test.want, api.Create(ctx, installation(name, good, test.entry)))
		if err := api.Get(ctx, client.ObjectKey{Namespace: "default", Name: name}, &fleetv1.Installation{}); !apierrors.IsNotFound(err) {
			t.Errorf("%s was stored: %v", name, err)
		}
		// The manager refuses all of it too.
		if _, err := UserData([]string{good, test.entry}); err == nil {
			t.Errorf("%s: the manager accepted it", name)
		}

		var current fleetv1.Installation
		if err := api.Get(ctx, client.ObjectKeyFromObject(stored), &current); err != nil {
			t.Fatal(err)
		}
		updated := current.DeepCopyObject().(*fleetv1.Installation)
		updated.Spec.SSHAuthorizedKeys = []string{good, test.entry}
		check(name+", update", test.want, api.Update(ctx, updated))
		patch, err := json.Marshal(map[string]any{"spec": map[string]any{"sshAuthorizedKeys": []string{good, test.entry}}})
		if err != nil {
			t.Fatal(err)
		}
		check(name+", patch", test.want, api.Patch(ctx, current.DeepCopyObject().(*fleetv1.Installation), client.RawPatch(types.MergePatchType, patch)))
		apply, err := json.Marshal(installation("stored", good, test.entry))
		if err != nil {
			t.Fatal(err)
		}
		check(name+", apply", test.want, api.Patch(ctx, installation("stored"), client.RawPatch(types.ApplyPatchType, apply), client.ForceOwnership, client.FieldOwner("test")))
	}
	// A string where the list belongs.
	patch, err := json.Marshal(map[string]any{"spec": map[string]any{"sshAuthorizedKeys": openSSH}})
	if err != nil {
		t.Fatal(err)
	}
	if err := api.Patch(ctx, stored.DeepCopyObject().(*fleetv1.Installation), client.RawPatch(types.MergePatchType, patch)); err == nil || slices.ContainsFunc(secrets, func(secret string) bool { return strings.Contains(err.Error(), secret) }) {
		t.Errorf("a private key in place of the list: %v", err)
	}

	var after fleetv1.Installation
	if err := api.Get(ctx, client.ObjectKeyFromObject(stored), &after); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(after.Spec.SSHAuthorizedKeys, stored.Spec.SSHAuthorizedKeys) {
		t.Fatalf("the stored keys changed: %d keys", len(after.Spec.SSHAuthorizedKeys))
	}
	after.Status.Phase = "Ready"
	if err := api.Status().Update(ctx, &after); err != nil {
		t.Fatalf("a status update beside stored keys: %v", err)
	}
}
