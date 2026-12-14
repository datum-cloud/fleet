package main

import (
	"io"
	"log/slog"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"go.datum.net/fleet/internal/bmcsession/relay"
)

func TestRunRefusesMissingInputs(t *testing.T) {
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	dir := t.TempDir()
	if err := run("127.0.0.1:0", "x", "y", filepath.Join(dir, "absent"), time.Second, &relay.Server{}, logger); err == nil || !strings.Contains(err.Error(), "token directory") {
		t.Fatalf("missing token directory = %v", err)
	}
	if err := run("127.0.0.1:0", filepath.Join(dir, "tls.crt"), filepath.Join(dir, "tls.key"), dir, time.Second, &relay.Server{}, logger); err == nil || !strings.Contains(err.Error(), "certificate") {
		t.Fatalf("missing certificate = %v", err)
	}
}
