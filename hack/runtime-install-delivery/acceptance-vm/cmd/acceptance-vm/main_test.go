package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCLIRejectsInvalidInputWithoutDisclosure(t *testing.T) {
	for _, raw := range []string{
		`{"secret":"sensitive-value"}`,
		`{"proofNonce":"sensitive-value","proofNonce":"duplicate"}`,
		`{} {"secret":"sensitive-value"}`,
		strings.Repeat("sensitive-value", 100000),
	} {
		file := filepath.Join(t.TempDir(), "manifest.json")
		if err := os.WriteFile(file, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
		var output bytes.Buffer
		err := run([]string{"--config", file}, &output)
		if err == nil || strings.Contains(err.Error(), "sensitive-value") || output.Len() != 0 {
			t.Fatalf("invalid manifest leaked or accepted: %v", err)
		}
	}
	for _, args := range [][]string{nil, {"--sensitive-value"}, {"--config", "/missing/sensitive-value"}, {"--config", "file", "sensitive-value"}} {
		var output bytes.Buffer
		err := run(args, &output)
		if err == nil || strings.Contains(err.Error(), "sensitive-value") || output.Len() != 0 {
			t.Fatalf("invalid arguments leaked or accepted: %v", err)
		}
	}
}
