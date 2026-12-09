package sealed

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/catalog"
)

const (
	marker     = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIMarkerOnly"
	secretName = "edge-worker-cloud-init"
	operation  = "server-example-install-x7k2p"
)

func testKey(t *testing.T, fill byte) *DigestKey {
	t.Helper()
	key, err := NewDigestKey(bytes.Repeat([]byte{fill}, DigestKeyBytes))
	if err != nil {
		t.Fatal(err)
	}
	return key
}

func cloudInit(uid string, data map[string]string) *corev1.Secret {
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Name: secretName, Namespace: "default", UID: types.UID(uid), ResourceVersion: "41"}, Type: CloudInitSecretType, Data: map[string][]byte{}}
	for key, value := range data {
		secret.Data[key] = []byte(value)
	}
	return secret
}

func TestResolveCloudInitRefusesEverySecretItCannotInstall(t *testing.T) {
	user := "#cloud-config\nusers:\n  - name: ops\n    ssh_authorized_keys:\n      - " + marker + "\n"
	for name, tc := range map[string]struct {
		secret  *corev1.Secret
		message string
	}{
		"another type": {func() *corev1.Secret {
			s := cloudInit("uid-1", map[string]string{KeyCloudInitUserData: user})
			s.Type = corev1.SecretTypeOpaque
			return s
		}(), `Secret "edge-worker-cloud-init" is not of type fleet.datumapis.com/cloud-init; a Secret's type cannot be changed, so create a new one`},
		"the customer type": {func() *corev1.Secret {
			s := cloudInit("uid-1", map[string]string{KeyUserData: user})
			s.Type = SecretType
			return s
		}(), `Secret "edge-worker-cloud-init" is not of type fleet.datumapis.com/cloud-init; a Secret's type cannot be changed, so create a new one`},
		"no user-data key":     {cloudInit("uid-1", map[string]string{"userData": user}), `Secret "edge-worker-cloud-init" has no user-data key`},
		"no keys":              {cloudInit("uid-1", nil), `Secret "edge-worker-cloud-init" has no user-data key`},
		"a network-config key": {cloudInit("uid-1", map[string]string{KeyCloudInitUserData: user, "network-config": marker}), `Secret "edge-worker-cloud-init" holds a key other than user-data`},
		"empty user-data":      {cloudInit("uid-1", map[string]string{KeyCloudInitUserData: ""}), `Secret "edge-worker-cloud-init": user-data is empty`},
		"not UTF-8":            {cloudInit("uid-1", map[string]string{KeyCloudInitUserData: user + "\xff\xfe"}), `Secret "edge-worker-cloud-init": user-data is not UTF-8 text`},
		"over 64 KiB":          {cloudInit("uid-1", map[string]string{KeyCloudInitUserData: marker + strings.Repeat("x", MaxBytes)}), fmt.Sprintf(`Secret "edge-worker-cloud-init": user-data is %d bytes; the limit is 65536`, MaxBytes+len(marker))},
		"too much escaping":    {cloudInit("uid-1", map[string]string{KeyCloudInitUserData: strings.Repeat("\x01", MaxBytes)}), `Secret "edge-worker-cloud-init": user-data holds too many characters that need escaping`},
	} {
		t.Run(name, func(t *testing.T) {
			resolved, err := ResolveCloudInit(tc.secret, testKey(t, 7), operation)
			var refusal *catalog.Refusal
			if resolved != nil || !errors.As(err, &refusal) {
				t.Fatalf("resolved = %v, err = %v", resolved, err)
			}
			if refusal.Reason != ReasonBootstrapInvalid || refusal.Message != tc.message {
				t.Fatalf("refusal = %s: %s\nwant %s", refusal.Reason, refusal.Message, tc.message)
			}
			if strings.Contains(refusal.Message, "AAAA") {
				t.Fatal("the refusal quotes the Secret's content")
			}
		})
	}
}

func TestResolveCloudInitDigestIsKeyedAndPerSecret(t *testing.T) {
	user := "#cloud-config\nhostname: example\n"
	key := testKey(t, 7)
	resolve := func(key *DigestKey, secret *corev1.Secret) *Resolved {
		t.Helper()
		resolved, err := ResolveCloudInit(secret, key, operation)
		if err != nil {
			t.Fatal(err)
		}
		return resolved
	}
	first := resolve(key, cloudInit("uid-1", map[string]string{KeyCloudInitUserData: user}))
	payload := first.Payload
	salt := hmac.New(sha256.New, bytes.Repeat([]byte{7}, DigestKeyBytes))
	salt.Write([]byte("uid-1"))
	if !bytes.Equal(payload.Spec.Salt, salt.Sum(nil)) {
		t.Fatal("the salt is not HMAC-SHA256 of the Secret's UID under the key")
	}
	if want, _ := json.Marshal(Payload{UserData: user}); !bytes.Equal(payload.Spec.Data, want) || payload.Spec.Digest != Digest(payload.Spec.Salt, want) {
		t.Fatal("the digest does not cover the salt and the sealed store's encoding")
	}
	if decoded, err := Decode(payload.Spec.Data); err != nil || decoded.UserData != user || decoded.SSHAuthorizedKeys != "" {
		t.Fatalf("decoded = %+v, %v", decoded, err)
	}
	if payload.Name != Name(operation, payload.Spec.Digest) || payload.Namespace != "default" || payload.Spec.OperationName != operation || payload.Spec.AllocationName != "" {
		t.Fatalf("payload = %s/%s %+v", payload.Namespace, payload.Name, payload.Spec.OperationName)
	}
	if err := Verify(payload, operation, ops.SealedInput{Ref: payload.Name, Digest: payload.Spec.Digest}); err != nil {
		t.Fatal(err)
	}
	sum := sha256.Sum256(bytes.Repeat([]byte{7}, DigestKeyBytes))
	want := ops.ResolvedBootstrap{SecretName: secretName, SecretUID: "uid-1", SecretResourceVersion: "41", Digest: payload.Spec.Digest, DigestKey: hex.EncodeToString(sum[:])[:8]}
	if first.Record != want {
		t.Fatalf("record = %+v, want %+v", first.Record, want)
	}
	if got := RecordFromSnapshot(&ops.DeviceSnapshot{Extra: first.Snapshot()}); got == nil || *got != want {
		t.Fatalf("snapshot round trip = %+v", got)
	}

	again := resolve(key, cloudInit("uid-1", map[string]string{KeyCloudInitUserData: user}))
	edited := resolve(key, cloudInit("uid-1", map[string]string{KeyCloudInitUserData: user + "packages:\n  - chrony\n"}))
	recreated := resolve(key, cloudInit("uid-2", map[string]string{KeyCloudInitUserData: user}))
	rekeyed := resolve(testKey(t, 8), cloudInit("uid-1", map[string]string{KeyCloudInitUserData: user}))
	switch {
	case again.Record.Digest != first.Record.Digest || again.Payload.Name != payload.Name:
		t.Fatal("the same Secret and content resolved to another digest")
	case edited.Record.Digest == first.Record.Digest:
		t.Fatal("an edit kept the digest")
	case recreated.Record.Digest == first.Record.Digest:
		t.Fatal("a Secret created again under the same name kept the digest")
	case rekeyed.Record.Digest == first.Record.Digest || rekeyed.Record.DigestKey == first.Record.DigestKey:
		t.Fatal("another key gave the same digest or key ID")
	}
}

func TestReadDigestKey(t *testing.T) {
	dir := t.TempDir()
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	secretHex := strings.Repeat("0123456789abcdef", 4)
	key, err := ReadDigestKey(write("key", secretHex+"\n"))
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := hex.DecodeString(secretHex)
	direct, _ := NewDigestKey(raw)
	if key.ID() != direct.ID() || len(key.ID()) != 8 {
		t.Fatalf("ID = %q, want %q", key.ID(), direct.ID())
	}
	if _, err := ReadDigestKey(filepath.Join(dir, "absent")); !errors.Is(err, ErrNoDigestKey) {
		t.Fatalf("a missing file: %v", err)
	}
	for name, content := range map[string]string{
		"empty":          "",
		"too short":      secretHex[:62],
		"too long":       secretHex + "00",
		"not hex":        strings.Repeat("zz", 32),
		"raw bytes":      strings.Repeat("k", 32),
		"leading spaces": "  " + secretHex,
	} {
		t.Run(name, func(t *testing.T) {
			_, err := ReadDigestKey(write(name, content))
			if err == nil || errors.Is(err, ErrNoDigestKey) {
				t.Fatalf("err = %v", err)
			}
			if content != "" && strings.Contains(err.Error(), content) {
				t.Fatal("the error quotes the key file")
			}
		})
	}
}

// TestNothingPrintsTheKeyTheSaltOrTheData formats a key and a resolution
// every way a log or an error might, and finds none of the secret bytes.
func TestNothingPrintsTheKeyTheSaltOrTheData(t *testing.T) {
	raw := bytes.Repeat([]byte{0xab}, DigestKeyBytes)
	key, err := NewDigestKey(raw)
	if err != nil {
		t.Fatal(err)
	}
	resolved, err := ResolveCloudInit(cloudInit("uid-1", map[string]string{KeyCloudInitUserData: "#cloud-config\n# " + marker + "\n"}), key, operation)
	if err != nil {
		t.Fatal(err)
	}
	var printed []string
	for _, value := range []any{key, resolved} {
		for _, verb := range []string{"%v", "%+v", "%#v", "%s", "%x", "%q"} {
			printed = append(printed, fmt.Sprintf(verb, value))
		}
		encoded, err := json.Marshal(value)
		if err == nil {
			printed = append(printed, string(encoded))
		}
		var text, structured bytes.Buffer
		slog.New(slog.NewTextHandler(&text, nil)).Info("x", "value", value)
		slog.New(slog.NewJSONHandler(&structured, nil)).Info("x", "value", value)
		printed = append(printed, text.String(), structured.String())
	}
	forbidden := []string{hex.EncodeToString(raw), "abababab", string(raw), marker, "AAAAC3", hex.EncodeToString(resolved.Payload.Spec.Salt), string(resolved.Payload.Spec.Salt),
		base64.StdEncoding.EncodeToString(resolved.Payload.Spec.Salt), base64.StdEncoding.EncodeToString(resolved.Payload.Spec.Data), base64.StdEncoding.EncodeToString(raw)}
	for _, out := range printed {
		for _, secret := range forbidden {
			if strings.Contains(strings.ToLower(out), strings.ToLower(secret)) {
				t.Fatalf("printed %q", out)
			}
		}
	}
	if !strings.Contains(fmt.Sprintf("%v", resolved), resolved.Record.Digest) {
		t.Fatal("a resolution prints without its digest")
	}
}

// TestSweepKeepsOnlyTheCopyCustodyAdmitted covers the rules for copies the
// coordinator seals from a bootstrap Secret.
func TestSweepKeepsOnlyTheCopyCustodyAdmitted(t *testing.T) {
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{ops.AddToScheme, fleetv1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	allocationReads := 0
	api := fake.NewClientBuilder().WithScheme(scheme).WithInterceptorFuncs(interceptor.Funcs{
		Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
			if _, ok := object.(*fleetv1.MachineAllocation); ok {
				allocationReads++
			}
			return c.Get(ctx, key, object, options...)
		},
	}).Build()
	ctx := context.Background()
	key := testKey(t, 7)
	seal := func(operation, content string) *ops.SealedPayload {
		t.Helper()
		resolved, err := ResolveCloudInit(cloudInit("uid-1", map[string]string{KeyCloudInitUserData: content}), key, operation)
		if err != nil {
			t.Fatal(err)
		}
		payload := resolved.Payload
		payload.UID = types.UID("uid-" + payload.Name)
		if err := api.Create(ctx, payload); err != nil {
			t.Fatal(err)
		}
		return payload
	}
	installation := func(name string, phase ops.Phase, admitted *ops.SealedPayload) {
		t.Helper()
		o := &ops.DeviceInstallation{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default"}, Spec: ops.DeviceInstallationSpec{BootstrapSecretRef: &ops.BootstrapSecretReference{Name: secretName}},
			Status: ops.OperationStatus{Phase: phase}}
		if admitted != nil {
			o.Status.Snapshot = &ops.DeviceSnapshot{Extra: map[string]string{SnapshotDigest: admitted.Spec.Digest}}
		}
		if err := api.Create(ctx, o); err != nil {
			t.Fatal(err)
		}
	}
	waiting := seal("op-waiting", "#cloud-config\n")
	installation("op-waiting", ops.PhasePending, nil)
	admitted := seal("op-admitted", "#cloud-config\n")
	stale := seal("op-admitted", "#cloud-config\nhostname: before-the-edit\n")
	installation("op-admitted", ops.PhaseDispatched, admitted)
	ended := seal("op-ended", "#cloud-config\n")
	installation("op-ended", ops.PhaseSucceeded, ended)
	orphan := seal("op-deleted", "#cloud-config\n")

	deleted, err := Sweep(ctx, api, "default")
	if err != nil {
		t.Fatal(err)
	}
	var list ops.SealedPayloadList
	if err := api.List(ctx, &list); err != nil {
		t.Fatal(err)
	}
	kept := map[string]bool{}
	for _, p := range list.Items {
		kept[p.Name] = true
	}
	for name, p := range map[string]*ops.SealedPayload{"not yet admitted": waiting, "admitted": admitted} {
		if !kept[p.Name] {
			t.Errorf("the %s copy was deleted", name)
		}
	}
	for name, p := range map[string]*ops.SealedPayload{"older digest": stale, "ended": ended, "no operation and no allocation": orphan} {
		if kept[p.Name] {
			t.Errorf("the %s copy was kept", name)
		}
	}
	if deleted != 3 || allocationReads != 0 {
		t.Fatalf("deleted %d, allocation reads %d", deleted, allocationReads)
	}
}
