package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.datum.net/fleet/internal/bmcsession/connector"
)

// pluginEnv clears the environment datumctl passes to plugins, so a
// developer's own datumctl settings do not reach the tests.
func pluginEnv(t *testing.T, env map[string]string) {
	t.Helper()
	for _, key := range []string{"DATUM_ORG", "DATUM_PROJECT", "DATUM_API_HOST", "DATUM_PLUGIN_API_VERSION", "DATUM_CREDENTIALS_HELPER", "DATUM_SESSION"} {
		t.Setenv(key, env[key])
	}
}

// execute runs the plugin's command line.
func execute(args ...string) (code int, stdout, stderr string) {
	var out, errOut bytes.Buffer
	code = run(context.Background(), args, strings.NewReader(""), &out, &errOut)
	return code, out.String(), errOut.String()
}

func TestUsage(t *testing.T) {
	pluginEnv(t, nil)
	cases := [][]string{
		{"bmc"},
		{"bmc", "a", "b"},
		{"bmc", "--profile", "Admin", "machine-a"},
		{"bmc", "--ttl", "2h", "machine-a"},
		{"bmc", "--ttl", "10s", "machine-a"},
		{"bmc", "--no-such-flag", "machine-a"},
		{"bmc", "--relay-ca-file", "/nonexistent/ca.pem", "machine-a"},
		{"bmc", "-o", "json", "machine-a"},
		{"power", "restart"},
		{"power", "on", "--ttl", "2h", "machine-a"},
		{"power", "on", "--profile", "Observe", "machine-a"},
		{"boot", "pxe", "--timeout", "0s", "machine-a"},
		{"power", "status", "-o", "xml", "machine-a"},
	}
	for _, args := range cases {
		if code, _, stderr := execute(args...); code != exitUsage {
			t.Errorf("run(%q) = %d, want %d: %s", args, code, exitUsage, stderr)
		}
	}
}

func TestNoSessionAPI(t *testing.T) {
	pluginEnv(t, nil)
	code, _, stderr := execute("bmc", "--kubeconfig", filepath.Join(t.TempDir(), "missing"), "machine-a")
	if code != exitError || !strings.Contains(stderr, "MachineManagementSession") {
		t.Fatalf("run = %d %q", code, stderr)
	}
}

func TestAnnounceKeepsPasswordOffTheTerminal(t *testing.T) {
	dir := t.TempDir()
	var out bytes.Buffer
	local := connector.Local{Endpoint: "https://127.0.0.1:8443/redfish/v1/", Username: "fleet", Password: "synthetic-password", CA: []byte("ca"), Session: "session-a", ExpiresAt: time.Unix(1_800_000_000, 0)}
	if err := announce(&out, dir, local); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), local.Password) {
		t.Fatal("password printed")
	}
	path := filepath.Join(dir, "credentials.json")
	info, err := os.Stat(path)
	if err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("credentials file = %v %v", info, err)
	}
	data, _ := os.ReadFile(path)
	var got map[string]string
	if err := json.Unmarshal(data, &got); err != nil || got["password"] != local.Password || got["endpoint"] != local.Endpoint {
		t.Fatalf("credentials = %s", data)
	}
}
