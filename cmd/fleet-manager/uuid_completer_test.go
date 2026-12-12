package main

import (
	"context"
	"errors"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/go-logr/logr/funcr"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/manager"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	"go.datum.net/fleet/internal/projectdiscovery"
)

const usableKubeconfig = "{apiVersion: v1, kind: Config, clusters: [{name: milo, cluster: {server: 'https://127.0.0.1:1'}}], users: [{name: completer, user: {token: synthetic-token}}], contexts: [{name: milo, context: {cluster: milo, user: completer}}], current-context: milo}"

type countingManager struct {
	manager.Manager
	added int
}

func (m *countingManager) Add(runnable manager.Runnable) error {
	m.added++
	return m.Manager.Add(runnable)
}

func completerManager(t *testing.T, lines *[]string) *countingManager {
	t.Helper()
	scheme := runtime.NewScheme()
	if err := inventory.AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	mgr, err := ctrl.NewManager(&rest.Config{Host: "https://127.0.0.1:1"}, ctrl.Options{Scheme: scheme, Metrics: metricsserver.Options{BindAddress: "0"}})
	if err != nil {
		t.Fatal(err)
	}
	previous := ctrl.Log
	ctrl.Log = funcr.New(func(_, line string) { *lines = append(*lines, line) }, funcr.Options{})
	t.Cleanup(func() { ctrl.Log = previous })
	return &countingManager{Manager: mgr}
}

func completerConfigured(t *testing.T) float64 {
	t.Helper()
	families, err := metrics.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	for _, family := range families {
		if family.GetName() == "fleet_device_uuid_completer_configured" {
			return family.GetMetric()[0].GetGauge().GetValue()
		}
	}
	t.Fatal("the completer exports no configured metric")
	return 0
}

func TestUnusableCompleterKubeconfigLeavesTheManagerUp(t *testing.T) {
	const secret = "synthetic-secret-token"
	inCluster := func(field string) string { return strings.Replace(usableKubeconfig, "server:", field+", server:", 1) }
	asUser := func(fields string) string {
		return strings.Replace(usableKubeconfig, "token: synthetic-token", "token: "+secret+", "+fields, 1)
	}
	for name, test := range map[string]struct{ content, category string }{
		"missing":               {"", "not found"},
		"empty":                 {" ", "other"},
		"not YAML":              {"{" + secret, "parse"},
		"an unknown field":      {"{apiVersion: v1, kind: Config, clusters: " + secret + "}", "parse"},
		"no cluster":            {"{apiVersion: v1, kind: Config, users: [{name: completer, user: {token: " + secret + "}}]}", "other"},
		"a bad CA":              {inCluster("certificate-authority-data: bm90LWEtY2VydA=="), "CA"},
		"an absent CA":          {inCluster("certificate-authority: absent.crt"), "CA"},
		"a bad client cert":     {asUser("client-certificate-data: bm90LWEtY2VydA==, client-key-data: bm90LWEtY2VydA=="), "client certificate"},
		"an absent client cert": {asUser("client-certificate: absent.crt, client-key: absent.key"), "client certificate"},
		"a client cert, no key": {asUser("client-certificate-data: bm90LWEtY2VydA=="), "client certificate"},
	} {
		t.Run(name, func(t *testing.T) {
			content := test.content
			path := filepath.Join(t.TempDir(), "kubeconfig")
			if content != "" {
				if err := os.WriteFile(path, []byte(content), 0600); err != nil {
					t.Fatal(err)
				}
			}
			var lines []string
			mgr := completerManager(t, &lines)
			flags := &managerFlags{uuidCompleterKubeconfig: path, uuidCompleterProject: "project-a"}
			if err := startUUIDCompleter(mgr, flags, projectdiscovery.Config{}); err != nil {
				t.Fatalf("stops the manager: %v", err)
			}
			if mgr.added != 0 || completerConfigured(t) != 0 {
				t.Fatalf("%d runnables added, configured %v", mgr.added, completerConfigured(t))
			}
			if len(lines) != 1 || !strings.Contains(lines[0], "missing or malformed") || !strings.Contains(lines[0], fmt.Sprintf(`"category"=%q`, test.category)) || strings.Contains(lines[0], secret) {
				t.Fatalf("logged %v", lines)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
			defer cancel()
			if err := mgr.Start(ctx); err != nil {
				t.Fatal(err)
			}
		})
	}
}

func TestCompleterStartsOnlyWithItsOwnKubeconfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "kubeconfig")
	if err := os.WriteFile(path, []byte(usableKubeconfig), 0600); err != nil {
		t.Fatal(err)
	}
	var lines []string
	flags := &managerFlags{uuidCompleterKubeconfig: path, uuidCompleterProject: "project-a"}
	var discovery, projects projectdiscovery.Config
	discovery.Discovery.DiscoveryKubeconfigPath, projects.Discovery.ProjectKubeconfigPath = path, path
	for _, shared := range []projectdiscovery.Config{discovery, projects} {
		if err := startUUIDCompleter(completerManager(t, &lines), flags, shared); !errors.Is(err, errFlags) {
			t.Fatalf("the manager's own kubeconfig was accepted: %v", err)
		}
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(path, link); err != nil {
		t.Fatal(err)
	}
	for _, spelled := range []string{filepath.Dir(path) + "/./kubeconfig", filepath.Dir(path) + "//kubeconfig", link} {
		if err := startUUIDCompleter(completerManager(t, &lines), &managerFlags{uuidCompleterKubeconfig: spelled, uuidCompleterProject: "project-a"}, discovery); !errors.Is(err, errFlags) {
			t.Fatalf("the manager's own kubeconfig was accepted as %s: %v", spelled, err)
		}
	}
	var absent projectdiscovery.Config
	absent.Discovery.DiscoveryKubeconfigPath = "/absent/kubeconfig"
	if err := startUUIDCompleter(completerManager(t, &lines), &managerFlags{uuidCompleterKubeconfig: "/absent/./kubeconfig", uuidCompleterProject: "project-a"}, absent); !errors.Is(err, errFlags) {
		t.Fatalf("the manager's own absent kubeconfig was accepted: %v", err)
	}
	off := completerManager(t, &lines)
	if err := startUUIDCompleter(off, &managerFlags{}, projectdiscovery.Config{}); err != nil || off.added != 0 {
		t.Fatalf("not off by default: %v, %d runnables", err, off.added)
	}
	config, problem := uuidCompleterConfig(path, "project-a")
	if problem != "" || !strings.Contains(config.Host, "project-a") || config.BearerToken != "synthetic-token" {
		t.Fatalf("project config: %s", problem)
	}
	on := completerManager(t, &lines)
	if err := startUUIDCompleter(on, flags, projectdiscovery.Config{}); err != nil || on.added == 0 || completerConfigured(t) != 1 {
		t.Fatalf("did not start: %v, %d runnables, configured %v", err, on.added, completerConfigured(t))
	}
}

func TestMainStartsTheCompleter(t *testing.T) {
	file, err := parser.ParseFile(token.NewFileSet(), "main.go", nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	called := false
	for _, declaration := range file.Decls {
		function, ok := declaration.(*ast.FuncDecl)
		if !ok || function.Name.Name != "main" {
			continue
		}
		ast.Inspect(function.Body, func(node ast.Node) bool {
			if call, ok := node.(*ast.CallExpr); ok {
				if name, ok := call.Fun.(*ast.Ident); ok && name.Name == "startUUIDCompleter" {
					called = true
				}
			}
			return true
		})
	}
	if !called {
		t.Fatal("main never starts the UUID completer")
	}
}
