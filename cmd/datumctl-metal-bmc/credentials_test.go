package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.datum.net/fleet/internal/bmcsession/connector"
	"go.datum.net/fleet/internal/bmcsession/sessionclient"
)

// TestPluginCredentials: run by datumctl, the connector reaches the project
// control plane datumctl selected, with a token from datumctl's credentials
// helper for the active datumctl session.
func TestPluginCredentials(t *testing.T) {
	dir := t.TempDir()
	helper := filepath.Join(dir, "datumctl")
	calls := filepath.Join(dir, "calls")
	script := "#!/bin/sh\necho \"$@\" >> " + calls + "\necho synthetic-token\n"
	if err := os.WriteFile(helper, []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	var created atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const want = "/apis/resourcemanager.miloapis.com/v1alpha1/projects/project-a/control-plane/apis/metal.datumapis.com/v1alpha1/namespaces/default/machinemanagementsessions"
		if r.Method != http.MethodPost || r.URL.Path != want || r.Header.Get("Authorization") != "Bearer synthetic-token" {
			t.Errorf("request %s %s, authorization %q", r.Method, r.URL.Path, r.Header.Get("Authorization"))
			http.Error(w, "unexpected", http.StatusBadRequest)
			return
		}
		body, _ := io.ReadAll(r.Body)
		var object map[string]any
		if err := json.Unmarshal(body, &object); err != nil {
			t.Error(err)
		}
		created.Store(object)
		metadata := object["metadata"].(map[string]any)
		metadata["name"] = metadata["generateName"].(string) + "x7k2p"
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusCreated)
		_ = json.NewEncoder(w).Encode(object)
	}))
	defer server.Close()
	env := map[string]string{envAPIHost: server.URL, envProject: "project-a", envCredentialsHelper: helper, envSession: "session-a"}
	config, err := credentials{Getenv: func(key string) string { return env[key] }}.restConfig()
	if err != nil {
		t.Fatal(err)
	}
	sessions, err := sessionclient.New(config)
	if err != nil {
		t.Fatal(err)
	}
	name, err := sessions.Create(context.Background(), connector.Request{Namespace: "default", Machine: "web-1", Profile: "Boot", PublicKey: "ed25519:" + strings.Repeat("A", 43) + "=", TTL: 20 * time.Minute})
	if err != nil {
		t.Fatal(err)
	}
	if name != "web-1-bmc-x7k2p" {
		t.Fatalf("name = %q", name)
	}
	spec := created.Load().(map[string]any)["spec"].(map[string]any)
	if spec["profile"] != "Boot" || spec["ttl"] != "20m0s" || spec["machineRef"].(map[string]any)["name"] != "web-1" {
		t.Fatalf("spec = %v", spec)
	}
	data, err := os.ReadFile(calls)
	if err != nil || strings.TrimSpace(string(data)) != "auth get-token --session session-a" {
		t.Fatalf("helper calls = %q, %v", data, err)
	}
}

func TestPluginCredentialsNeedAProject(t *testing.T) {
	env := map[string]string{envAPIHost: "api.example.com", envCredentialsHelper: "/bin/false"}
	if _, err := (credentials{Getenv: func(key string) string { return env[key] }}).restConfig(); err == nil || !strings.Contains(err.Error(), "project") {
		t.Fatalf("err = %v", err)
	}
	// A kubeconfig flag wins over the plugin environment.
	if _, err := (credentials{Kubeconfig: filepath.Join(t.TempDir(), "missing"), Getenv: func(key string) string { return env[key] }}).restConfig(); err == nil || !strings.Contains(err.Error(), "--kubeconfig") {
		t.Fatalf("err = %v", err)
	}
}
