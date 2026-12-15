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

func TestUsage(t *testing.T) {
	cases := [][]string{
		{},
		{"a", "b"},
		{"--profile", "Admin", "machine-a"},
		{"--ttl", "2h", "machine-a"},
		{"--ttl", "10s", "machine-a"},
		{"--relay-ca-file", "/nonexistent/ca.pem", "machine-a"},
	}
	for _, args := range cases {
		var out, errOut bytes.Buffer
		if code := run(context.Background(), args, &out, &errOut); code != exitUsage {
			t.Errorf("run(%q) = %d, want %d", args, code, exitUsage)
		}
	}
}

func TestNoSessionAPI(t *testing.T) {
	t.Setenv(envAPIHost, "")
	var out, errOut bytes.Buffer
	if code := run(context.Background(), []string{"--kubeconfig", filepath.Join(t.TempDir(), "missing"), "machine-a"}, &out, &errOut); code != exitError || !strings.Contains(errOut.String(), "MachineManagementSession") {
		t.Fatalf("run = %d %q", code, errOut.String())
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
