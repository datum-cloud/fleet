package site

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"strings"
	"testing"

	"go.datum.net/fleet/internal/redfish"
	"golang.org/x/crypto/ssh"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
)

func sshExample() MemberEnrollment {
	return MemberEnrollment{Binding: MemberBinding{Device: "assets/server", UID: "device", Cell: "cell", Project: "project"}, Target: redfish.Target{Device: "assets/server", Endpoint: "https://192.0.2.1:443", SystemID: "A", SystemUUID: "00000000-0000-4000-8000-000000000001"}, CredentialNamespace: "bmc", CredentialUID: "bmc", Pin: strings.Repeat("a", 64), JournalSHA256: strings.Repeat("b", 64), SSH: SSHEnrollment{Endpoint: "192.0.2.1:22", HostFingerprint: "SHA256:" + strings.Repeat("A", 43), Namespace: SSHNamespace, Name: "server", UID: "ssh-uid", KeyFingerprint: "SHA256:" + strings.Repeat("A", 43)}}
}

func TestSSHSignerBinding(t *testing.T) {
	entry := sshExample()
	entry.JournalUID = "journal"
	_, priv, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.MarshalPrivateKey(priv, "")
	if err != nil {
		t.Fatal(err)
	}
	signer, err := ssh.NewSignerFromKey(priv)
	if err != nil {
		t.Fatal(err)
	}
	entry.SSH.KeyFingerprint = ssh.FingerprintSHA256(signer.PublicKey())
	for _, mode := range []string{"valid", "replacement", "pin", "revoked-before", "revoked-after", "legacy", "bmc-namespace"} {
		t.Run(mode, func(t *testing.T) {
			selected := entry
			secret := &core.Secret{ObjectMeta: metav1.ObjectMeta{Name: entry.SSH.Name, Namespace: entry.SSH.Namespace, UID: "ssh-uid"}, Type: core.SecretTypeSSHAuth, Data: map[string][]byte{core.SSHAuthPrivateKey: pem.EncodeToMemory(key)}}
			switch mode {
			case "replacement":
				secret.UID = "replaced"
			case "pin":
				selected.SSH.KeyFingerprint = selected.SSH.HostFingerprint
			case "legacy":
				selected.SSH = SSHEnrollment{}
			case "bmc-namespace":
				selected.SSH.Namespace = selected.CredentialNamespace
			}
			calls := 0
			current := func(context.Context) error {
				calls++
				if mode == "revoked-before" || mode == "revoked-after" && calls == 2 {
					return errors.New("revoked")
				}
				return nil
			}
			got, err := selected.SSHSigner(t.Context(), fake.NewClientBuilder().WithObjects(secret).Build(), current)
			if (err == nil) != (mode == "valid") || (got != nil) != (mode == "valid") {
				t.Fatal(mode, err)
			}
		})
	}
}

func TestSSHDecisionDigest(t *testing.T) {
	entry := sshExample()
	legacy := entry
	legacy.SSH = SSHEnrollment{}
	encoded, err := json.Marshal(legacy)
	if err != nil || strings.Contains(string(encoded), `"ssh"`) {
		t.Fatal("SSH changed legacy decision encoding", err)
	}
	for _, modify := range []func(*SSHEnrollment){func(route *SSHEnrollment) { route.Endpoint = "192.0.2.2:22" }, func(route *SSHEnrollment) { route.HostFingerprint += "X" }, func(route *SSHEnrollment) { route.UID += "new" }, func(route *SSHEnrollment) { route.Name += "-new" }, func(route *SSHEnrollment) { route.Namespace += "-new" }, func(route *SSHEnrollment) { route.KeyFingerprint += "X" }} {
		changed := entry
		modify(&changed.SSH)
		if changed.RetainedBinding() == entry.RetainedBinding() {
			t.Fatal("changed SSH authority did not change decision digest")
		}
	}
}
