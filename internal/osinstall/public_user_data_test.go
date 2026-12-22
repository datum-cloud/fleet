package osinstall

import (
	"testing"

	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/sealed"
)

// TestTheInstallerTakesPublicUserData: what sealed.PublicUserData derives
// passes the config contract and the installer's own decoding, and the
// installed root holds exactly the text.
func TestTheInstallerTakesPublicUserData(t *testing.T) {
	for name, text := range map[string]string{
		"cloud-config":            bootstrapUserDataText,
		"characters JSON escapes": "#!/bin/sh\necho \"<a> & 'b' \\ \u2028\"\r\n\t# " + bootstrapMarker + "\n",
	} {
		t.Run(name, func(t *testing.T) {
			salt, data, digest := sealed.PublicUserData(operation, text)
			bootstrap := &httpsboot.BootstrapConfig{Digest: digest, Salt: salt, Data: data}
			got, err := bootstrapUserData(bootstrap)
			if err != nil || string(got) != text {
				t.Fatalf("the installer decoded %q (%v), want %q", got, err, text)
			}
			f := newFixture(t)
			// Validates the config as the installer receives it.
			f.withBootstrap(bootstrap)
			if err := f.run(); err != nil {
				t.Fatalf("install: %v", err)
			}
			if got, _ := f.readSeed(userDataPath); got != text {
				t.Fatalf("installed user-data %q, want %q", got, text)
			}
		})
	}
}
