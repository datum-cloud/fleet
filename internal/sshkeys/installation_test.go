package sshkeys

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	extensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	"sigs.k8s.io/yaml"

	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
)

// TestKeysAndTheFixedNameGoTogether refuses each without the other.
func TestKeysAndTheFixedNameGoTogether(t *testing.T) {
	key := newKey(t)
	named := &fleetv1.LocalReference{Name: fleetv1.SSHKeysBootstrapName}
	for name, test := range map[string]struct {
		spec fleetv1.InstallationSpec
		want string
	}{
		"both":                       {fleetv1.InstallationSpec{BootstrapConfigRef: named, SSHAuthorizedKeys: []string{key}}, ""},
		"neither":                    {fleetv1.InstallationSpec{}, ""},
		"an empty list":              {fleetv1.InstallationSpec{SSHAuthorizedKeys: []string{}}, ""},
		"keys alone":                 {fleetv1.InstallationSpec{SSHAuthorizedKeys: []string{key}}, "needs spec.bootstrapConfigRef.name to be ssh-authorized-keys"},
		"keys and a Secret":          {fleetv1.InstallationSpec{BootstrapConfigRef: &fleetv1.LocalReference{Name: "example-bootstrap"}, SSHAuthorizedKeys: []string{key}}, "needs spec.bootstrapConfigRef.name to be ssh-authorized-keys"},
		"the name alone":             {fleetv1.InstallationSpec{BootstrapConfigRef: named}, "spec.sshAuthorizedKeys has no keys"},
		"the name and an empty list": {fleetv1.InstallationSpec{BootstrapConfigRef: named, SSHAuthorizedKeys: []string{}}, "spec.sshAuthorizedKeys has no keys"},
	} {
		text, err := ForInstallation(&test.spec)
		if test.want == "" {
			if err != nil || (text != "") != (name == "both") {
				t.Errorf("%s: %q, %v", name, text, err)
			}
		} else if err == nil || text != "" || !strings.Contains(err.Error(), test.want) || !strings.Contains(err.Error(), "Nothing was installed.") {
			t.Errorf("%s: %q, %v", name, text, err)
		}
	}
}

// TestAnEntryHasALimit counts characters, as the CRD does, and takes the
// largest key OpenSSH does.
func TestAnEntryHasALimit(t *testing.T) {
	key := rsaKey(t, maxRSABits) + " "
	longest := key + strings.Repeat("é", MaxKeyLength-len(key))
	if _, err := UserData([]string{longest}); err != nil {
		t.Fatal(err)
	}
	if _, err := UserData([]string{newKey(t), longest + "é"}); err == nil || err.Error() != "Entry 2 of spec.sshAuthorizedKeys has 4097 characters, and Fleet takes at most 4096. Nothing was installed." {
		t.Fatal(err)
	}
}

// TestTheCRDHasTheSameLimits keeps the schema and this package in step.
func TestTheCRDHasTheSameLimits(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "config", "base", "crd", "metal.datumapis.com.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, document := range strings.Split(string(data), "\n---\n") {
		var crd extensionsv1.CustomResourceDefinition
		if err := yaml.Unmarshal([]byte(document), &crd); err != nil {
			t.Fatal(err)
		}
		if crd.Name != "installations.metal.datumapis.com" {
			continue
		}
		spec := crd.Spec.Versions[0].Schema.OpenAPIV3Schema.Properties["spec"]
		keys := spec.Properties["sshAuthorizedKeys"]
		if keys.MaxItems == nil || *keys.MaxItems != MaxKeys || keys.Items == nil || keys.Items.Schema.MaxLength == nil || *keys.Items.Schema.MaxLength != MaxKeyLength {
			t.Fatalf("sshAuthorizedKeys = %+v", keys)
		}
		return
	}
	t.Fatal("no Installation CRD")
}
