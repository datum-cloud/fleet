package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/go-logr/logr/funcr"
	ctrl "sigs.k8s.io/controller-runtime"
)

func TestStartLogsThatDiscoveryIsUnrestricted(t *testing.T) {
	var logged strings.Builder
	ctrl.SetLogger(funcr.New(func(_, args string) { logged.WriteString(args) }, funcr.Options{}))
	for name, tc := range map[string]struct {
		line string
		logs bool
	}{
		"unset": {logs: true},
		"set":   {line: "bmcNetworks: [192.0.2.0/24]"},
	} {
		t.Run(name, func(t *testing.T) {
			logged.Reset()
			dir := t.TempDir()
			path := filepath.Join(dir, "config.yaml")
			content := "project: project-a\nmiloKubeconfig: " + filepath.Join(dir, "absent") + "\ndeviceNamespaces: [default]\ncredentialNamespace: bmc\n" + tc.line + "\n"
			if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := run(context.Background(), path, "", false); err == nil || !strings.Contains(err.Error(), "Milo project kubeconfig") {
				t.Fatalf("run = %v", err)
			}
			if got := strings.Contains(logged.String(), "discovery is unrestricted"); got != tc.logs {
				t.Fatalf("logged %q", logged.String())
			}
		})
	}
}
