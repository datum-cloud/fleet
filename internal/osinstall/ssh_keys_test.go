package osinstall

import (
	"crypto/ed25519"
	"crypto/rand"
	"strings"
	"testing"

	"golang.org/x/crypto/ssh"

	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/sealed"
	"go.datum.net/fleet/internal/sshkeys"
)

// TestTheInstallerWritesTheSSHKeysFleetRenders takes keys through what the
// manager writes on the operation, what the site derives from it, and the
// installer's own decoding, to the installed root.
func TestTheInstallerWritesTheSSHKeysFleetRenders(t *testing.T) {
	var keys, pasted []string
	for range sshkeys.MaxKeys {
		public, _, err := ed25519.GenerateKey(rand.Reader)
		if err != nil {
			t.Fatal(err)
		}
		key, err := ssh.NewPublicKey(public)
		if err != nil {
			t.Fatal(err)
		}
		canonical := strings.TrimSpace(string(ssh.MarshalAuthorizedKey(key)))
		keys, pasted = append(keys, canonical), append(pasted, canonical+" alice@example.com runcmd: [INJECT]")
	}
	text, err := sshkeys.UserData(pasted)
	if err != nil {
		t.Fatal(err)
	}
	salt, data, digest := sealed.PublicUserData(operation, text)
	bootstrap := &httpsboot.BootstrapConfig{Digest: digest, Salt: salt, Data: data}
	decoded, err := bootstrapUserData(bootstrap)
	if err != nil || string(decoded) != text {
		t.Fatalf("the installer decoded %q (%v), want %q", decoded, err, text)
	}
	f := newFixture(t)
	f.withBootstrap(bootstrap)
	if err := f.run(); err != nil {
		t.Fatalf("install: %v", err)
	}
	installed, _ := f.readSeed(userDataPath)
	if want := "#cloud-config\nssh_authorized_keys:\n    - " + strings.Join(keys, "\n    - ") + "\n"; installed != want {
		t.Fatalf("installed user-data %q, want %q", installed, want)
	}
}
