package main

import (
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func parse(t *testing.T, args ...string) error {
	t.Helper()
	flags := flag.NewFlagSet("fleet-manager", flag.ContinueOnError)
	flags.SetOutput(io.Discard)
	f := bindFlags(flags)
	if err := flags.Parse(args); err != nil {
		return err
	}
	return f.validate()
}

var required = []string{"--config=/etc/fleet/manager/config.yaml", "--leader-election-namespace=fleet-system"}

func TestDefaultConfigurationHasNoSyntheticIntegration(t *testing.T) {
	if err := parse(t, required...); err != nil {
		t.Fatal(err)
	}
	for _, missing := range required {
		var args []string
		for _, arg := range required {
			if arg != missing {
				args = append(args, arg)
			}
		}
		if err := parse(t, args...); !errors.Is(err, errFlags) {
			t.Fatalf("without %s: err = %v", missing, err)
		}
	}
}

func TestRemovedSingleProjectFlagsAreRejected(t *testing.T) {
	for _, removed := range []string{"--project-name=consumer", "--authority-id=milo", "--project-kubeconfig=/k", "--enable-requested-hardware-projector=false", "--private-namespace=fleet-system-private"} {
		if err := parse(t, append(required, removed)...); err == nil {
			t.Fatalf("%s was accepted", removed)
		}
	}
}

func TestPhysicalCatalogRequiresPhysicalRouteWithoutSyntheticIntegration(t *testing.T) {
	physical := []string{"--physical-site-config=route.yaml", "--physical-catalog-publication"}
	if err := parse(t, append(required, physical...)...); err != nil {
		t.Fatal(err)
	}
	for _, invalid := range [][]string{
		{"--physical-catalog-publication"},
		append(physical, "--synthetic-provider-project-name=elsewhere"),
		append(physical, "--synthetic-staging", "--synthetic-provider-project-name=provider",
			"--synthetic-provider-token-file=/t", "--synthetic-site-enrollment-file=/e",
			"--synthetic-coordinator-client-cert-dir=/c", "--synthetic-projector-client-cert-dir=/p", "--synthetic-release-client-cert-dir=/r"),
	} {
		if err := parse(t, append(required, invalid...)...); !errors.Is(err, errFlags) {
			t.Fatalf("accepted ambiguous catalog flags %v: %v", invalid, err)
		}
	}
}

func TestSyntheticFlagsRequireAndScopeStaging(t *testing.T) {
	if err := parse(t, append(required, "--synthetic-provider-project-name=provider-project")...); !errors.Is(err, errFlags) {
		t.Fatalf("synthetic flag without --synthetic-staging: %v", err)
	}
	components := []string{"--synthetic-provider-project-name=provider-project", "--synthetic-coordinator-client-cert-dir=/c", "--synthetic-release-client-cert-dir=/r", "--synthetic-projector-client-cert-dir=/p", "--synthetic-site-enrollment-file=/e"}
	staging := append(append(required, "--synthetic-staging", "--synthetic-provider-token-file=/t"), components...)
	if err := parse(t, staging...); err != nil {
		t.Fatal(err)
	}
	if err := parse(t, append(staging, "--physical-site-config=route.yaml")...); !errors.Is(err, errFlags) {
		t.Fatalf("physical route accepted synthetic decisions: %v", err)
	}
	// Each component authenticates as itself, the site's Devices are
	// configuration, and the provider project is named: staging refuses to
	// start without any of them.
	for _, missing := range components {
		var args []string
		for _, arg := range staging {
			if arg != missing {
				args = append(args, arg)
			}
		}
		if err := parse(t, args...); !errors.Is(err, errFlags) {
			t.Fatalf("staging without %s: %v", missing, err)
		}
		if err := parse(t, append(required, missing)...); !errors.Is(err, errFlags) {
			t.Fatalf("%s without --synthetic-staging: %v", missing, err)
		}
	}
}

func TestReadEnrollmentAcceptsASiteThatEnrollsNoDevice(t *testing.T) {
	dir := t.TempDir()
	empty := filepath.Join(dir, "empty.json")
	if err := os.WriteFile(empty, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if enrollment, err := readEnrollment(empty); err != nil || len(enrollment) != 0 {
		t.Fatalf("empty enrollment = %v, %v", enrollment, err)
	}
	unknown := filepath.Join(dir, "unknown.json")
	if err := os.WriteFile(unknown, []byte(`{"default/device-a": {"unknown": true}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := readEnrollment(unknown); err == nil {
		t.Fatal("an enrollment with an unknown field was accepted")
	}
	if _, err := readEnrollment(filepath.Join(dir, "missing.json")); err == nil {
		t.Fatal("a missing enrollment file was accepted")
	}
}
