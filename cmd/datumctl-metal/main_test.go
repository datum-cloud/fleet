package main

import (
	"os"
	"path/filepath"
	"testing"
)

// TestMain points the kubeconfig at a file that does not exist, so a test
// that reaches the real session API fails at once instead of reaching the
// developer's own cluster.
func TestMain(m *testing.M) {
	dir, err := os.MkdirTemp("", "datumctl-metal-test-")
	if err != nil {
		panic(err)
	}
	os.Setenv("KUBECONFIG", filepath.Join(dir, "no-kubeconfig"))
	os.Setenv("HOME", dir)
	code := m.Run()
	os.RemoveAll(dir)
	os.Exit(code)
}
