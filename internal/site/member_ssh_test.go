package site

import (
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/json"
	"encoding/pem"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"

	"go.datum.net/fleet/internal/redfish"
	"golang.org/x/crypto/ssh"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	dynamicfake "k8s.io/client-go/dynamic/fake"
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

func TestSSHOwnerLedgerGuards(t *testing.T) {
	first := sshExample()
	first.JournalUID = "journal-1"
	second := first
	second.Binding.Device, second.Binding.UID = "assets/other", "other-device"
	second.Target.Device, second.Target.SystemID, second.Target.SystemUUID = second.Binding.Device, "B", "00000000-0000-4000-8000-000000000002"
	second.CredentialUID, second.JournalUID = "other-bmc", "journal-2"
	second.SSH.Name, second.SSH.UID, second.SSH.Endpoint = "other", "other-ssh", "192.0.2.2:22"
	second.SSH.HostFingerprint = "SHA256:" + strings.Repeat("B", 42) + "A"
	second.SSH.KeyFingerprint = "SHA256:" + strings.Repeat("C", 42) + "A"
	if err := validateLedgerEntries([]MemberEnrollment{first, second}); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name string
		edit func(*MemberEnrollment)
		want string
	}{
		{"name", func(other *MemberEnrollment) { other.SSH.Name = first.SSH.Name }, "conflicting owner enrollment"},
		{"uid", func(other *MemberEnrollment) { other.SSH.UID = first.SSH.UID }, "conflicting owner enrollment"},
		{"endpoint", func(other *MemberEnrollment) { other.SSH.Endpoint = first.SSH.Endpoint }, "conflicting owner enrollment"},
		{"client key", func(other *MemberEnrollment) { other.SSH.KeyFingerprint = first.SSH.KeyFingerprint }, "conflicting owner enrollment"},
		{"host key", func(other *MemberEnrollment) { other.SSH.HostFingerprint = first.SSH.HostFingerprint }, "conflicting owner enrollment"},
		{"BMC in SSH namespace", func(other *MemberEnrollment) { other.SSH = SSHEnrollment{}; other.CredentialNamespace = SSHNamespace }, "SSH credentials require a separate namespace"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			other := second
			tc.edit(&other)
			for _, entries := range [][]MemberEnrollment{{first, other}, {other, first}} {
				if err := validateLedgerEntries(entries); err == nil || err.Error() != tc.want {
					t.Fatalf("ledger: got %v, want %s", err, tc.want)
				}
				owner, root := t.TempDir(), t.TempDir()
				if err := os.Chmod(owner, 0700); err != nil {
					t.Fatal(err)
				}
				if err := writeAtomic(owner, "confirmed.json", entries[:1]); err != nil {
					t.Fatal(err)
				}
				candidate := entries[1]
				candidate.JournalUID = ""
				api := dynamicfake.NewSimpleDynamicClient(runtime.NewScheme())
				err := ConfirmJournalMember(t.Context(), api.Resource(JournalResource).Namespace("site"), owner, root, candidate)
				if err == nil || err.Error() != "conflicting SSH enrollment" {
					t.Fatalf("confirm: %v", err)
				}
				got, err := readLedger(owner)
				if err != nil || !reflect.DeepEqual(got, entries[:1]) || len(api.Actions()) != 0 {
					t.Fatal("conflict touched retained decision or journal", err)
				}
			}
		})
	}
	first.JournalUID = ""
	if err := validateLedgerEntries([]MemberEnrollment{first}); err == nil || err.Error() != "SSH enrollment requires pinned journal" {
		t.Fatalf("unpinned ledger: %v", err)
	}
	if err := ConfirmMember(t.TempDir(), t.TempDir(), first); err == nil || err.Error() != "SSH requires Kubernetes journal enrollment" {
		t.Fatalf("filesystem confirmation: %v", err)
	}
}
