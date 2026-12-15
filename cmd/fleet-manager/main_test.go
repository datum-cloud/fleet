package main

import (
	"errors"
	"flag"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"
	appsv1 "k8s.io/api/apps/v1"
	"sigs.k8s.io/yaml"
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

func TestHardwareTelemetryFlagIsExplicitOptIn(t *testing.T) {
	flags := flag.NewFlagSet("fleet-manager", flag.ContinueOnError)
	options := bindFlags(flags)
	if options.hardwareTelemetryConfigPath != "" {
		t.Fatal("telemetry enabled by default")
	}
	if err := flags.Parse([]string{"--hardware-telemetry-config=/etc/fleet/telemetry.json"}); err != nil {
		t.Fatal(err)
	}
	if options.hardwareTelemetryConfigPath != "/etc/fleet/telemetry.json" {
		t.Fatal("telemetry configuration flag ignored")
	}
}

func TestMetricsServeOnTheDeclaredPortByDefault(t *testing.T) {
	flags := flag.NewFlagSet("fleet-manager", flag.ContinueOnError)
	options := bindFlags(flags)
	if options.metricsAddress != ":8080" {
		t.Fatalf("default metrics address = %q, want :8080", options.metricsAddress)
	}
	if err := flags.Parse([]string{"--metrics-bind-address=0"}); err != nil {
		t.Fatal(err)
	}
	if options.metricsAddress != "0" {
		t.Fatal("metrics address flag ignored")
	}
	raw, err := os.ReadFile(filepath.Join("..", "..", "config", "base", "manager", "deployment.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var deployment appsv1.Deployment
	if err := yaml.Unmarshal(raw, &deployment); err != nil {
		t.Fatal(err)
	}
	for _, container := range deployment.Spec.Template.Spec.Containers {
		for _, port := range container.Ports {
			if port.Name == "metrics" && port.ContainerPort == 8080 {
				return
			}
		}
	}
	t.Fatal("the manager Deployment declares no metrics port 8080")
}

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

func TestPhysicalCustomerLifecycleFlagsNeedTheirPrerequisites(t *testing.T) {
	catalog := []string{"--physical-site-config=route.yaml", "--physical-catalog-publication"}
	lifecycle := append(append([]string{}, catalog...), "--physical-customer-lifecycle")
	for _, valid := range [][]string{lifecycle, append(append([]string{}, lifecycle...), "--physical-unverified-handoff"), append(append([]string{}, lifecycle...), "--management-sessions")} {
		if err := parse(t, append(append([]string{}, required...), valid...)...); err != nil {
			t.Fatalf("%v: %v", valid, err)
		}
	}
	synthetic := []string{"--synthetic-staging", "--synthetic-provider-project-name=provider", "--synthetic-provider-token-file=/t", "--synthetic-site-enrollment-file=/e",
		"--synthetic-coordinator-client-cert-dir=/c", "--synthetic-projector-client-cert-dir=/p", "--synthetic-release-client-cert-dir=/r"}
	for name, invalid := range map[string][]string{
		"lifecycle without catalog publication": {"--physical-site-config=route.yaml", "--physical-customer-lifecycle"},
		"lifecycle alone":                       {"--physical-customer-lifecycle"},
		"lifecycle with synthetic staging":      append(append([]string{"--physical-customer-lifecycle"}, catalog...), synthetic...),
		"unverified handoff alone":              {"--physical-unverified-handoff"},
		"unverified handoff without lifecycle":  append(append([]string{}, catalog...), "--physical-unverified-handoff"),
		"management sessions alone":             {"--management-sessions"},
		"management sessions without lifecycle": append(append([]string{}, catalog...), "--management-sessions"),
	} {
		if err := parse(t, append(append([]string{}, required...), invalid...)...); !errors.Is(err, errFlags) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Synthetic staging's simulator site serves sessions too.
	if err := parse(t, append(append(append([]string{}, required...), synthetic...), "--management-sessions")...); err != nil {
		t.Fatalf("management sessions with synthetic staging: %v", err)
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

// TestBootstrapDigestKeyFailsClosedAndNeverLogsTheKey: the manager starts
// with no key, a missing key or an unusable one, and uses none of them; a
// usable key is logged by its ID only.
func TestBootstrapDigestKeyFailsClosedAndNeverLogsTheKey(t *testing.T) {
	if err := parse(t, append(required, "--bootstrap-digest-key-file=/var/run/fleet/bootstrap-digest-key/key")...); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	keyHex := strings.Repeat("c0ffee", 10) + "beef"
	write := func(name, content string) string {
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	for name, tc := range map[string]struct {
		path string
		ok   bool
	}{
		"not configured": {"", false},
		"missing":        {filepath.Join(dir, "absent"), false},
		"unusable":       {write("short", keyHex[:40]), false},
		"usable":         {write("key", keyHex+"\n"), true},
	} {
		t.Run(name, func(t *testing.T) {
			var logged strings.Builder
			log := funcr.New(func(prefix, args string) { logged.WriteString(prefix + args + "\n") }, funcr.Options{})
			key := bootstrapDigestKey(tc.path, log)
			if (key != nil) != tc.ok {
				t.Fatalf("key = %v, want one %v", key, tc.ok)
			}
			if strings.Contains(logged.String(), keyHex[:40]) {
				t.Fatalf("logged the key: %s", logged.String())
			}
			if tc.ok && !strings.Contains(logged.String(), key.ID()) {
				t.Fatalf("the key ID was not logged: %s", logged.String())
			}
		})
	}
}

// TestTheDigestKeyMountIsOptional: the manager names the key file inside an
// optional Secret volume, so an environment without the Secret still starts.
func TestTheDigestKeyMountIsOptional(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "config", "base", "manager", "deployment.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var deployment appsv1.Deployment
	if err := yaml.UnmarshalStrict(data, &deployment); err != nil {
		t.Fatal(err)
	}
	pod := deployment.Spec.Template.Spec
	var file string
	for _, arg := range pod.Containers[0].Args {
		if value, ok := strings.CutPrefix(arg, "--bootstrap-digest-key-file="); ok {
			file = value
		}
	}
	var mounted bool
	for _, mount := range pod.Containers[0].VolumeMounts {
		if mount.Name == "bootstrap-digest-key" && mount.ReadOnly && filepath.Join(mount.MountPath, "key") == file {
			mounted = true
		}
	}
	var optional bool
	for _, volume := range pod.Volumes {
		if source := volume.Secret; volume.Name == "bootstrap-digest-key" && source != nil && source.Optional != nil && *source.Optional &&
			len(source.Items) == 1 && source.Items[0].Key == "key" && source.Items[0].Path == "key" {
			optional = true
		}
	}
	if file == "" || !mounted || !optional {
		t.Fatalf("key file %q, mounted %v, optional Secret %v", file, mounted, optional)
	}
}

// TestBootstrapPayloadsAreOffUnlessSet: the base Deployment does not set the
// switch, and the flag is off by default.
func TestBootstrapPayloadsAreOffUnlessSet(t *testing.T) {
	for args, want := range map[string]bool{"": false, "--bootstrap-payloads": true, "--bootstrap-payloads=false": false} {
		flags := flag.NewFlagSet("fleet-manager", flag.ContinueOnError)
		f := bindFlags(flags)
		parsed := append([]string(nil), required...)
		if args != "" {
			parsed = append(parsed, args)
		}
		if err := flags.Parse(parsed); err != nil || f.validate() != nil || f.bootstrapPayloads != want {
			t.Fatalf("%q: %v, bootstrap payloads %v", args, err, f.bootstrapPayloads)
		}
	}
	data, err := os.ReadFile(filepath.Join("..", "..", "config", "base", "manager", "deployment.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "bootstrap-payloads") {
		t.Fatal("the base Deployment sets --bootstrap-payloads")
	}
}

func TestUUIDCompleterFlags(t *testing.T) {
	for args, ok := range map[string]bool{
		"":                                       true,
		"--uuid-completer-kubeconfig=/completer": false,
		"--uuid-completer-project=project-a":     false,
		"--uuid-completer-kubeconfig=/completer --uuid-completer-project=project-a": true,
		"--uuid-completer-kubeconfig=/completer --uuid-completer-project=../other":  false,
		"--uuid-completer-kubeconfig=/completer --uuid-completer-project=Project_A": false,
	} {
		if err := parse(t, append(slices.Clone(required), strings.Fields(args)...)...); (err == nil) != ok {
			t.Fatalf("%q: %v", args, err)
		}
	}
}
