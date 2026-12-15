package burnin

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

// The boot log records whole seconds, so a file logged at 10:00:05 may have
// finished at any point up to 10:00:06. Burn-in is timed from the next whole
// second after the last file, so the log's truncation can never shorten the
// time an image must run.
func TestDeliveryIsRoundedUpToTheNextSecond(t *testing.T) {
	path := filepath.Join(t.TempDir(), "boot-delivery.log")
	log := "2026-01-02T10:00:00Z admitted boot.ipxe bytes=1\n" +
		"2026-01-02T10:00:00Z write-complete boot.ipxe bytes=1\n" +
		"2026-01-02T10:00:05Z write-complete installer.gz bytes=1\n" +
		"2026-01-02T10:00:03Z write-complete kernel bytes=1\n"
	if err := os.WriteFile(path, []byte(log), 0o600); err != nil {
		t.Fatal(err)
	}
	at, ok := DeliveredAt(path)
	if want := time.Date(2026, 1, 2, 10, 0, 6, 0, time.UTC); !ok || !at.Equal(want) {
		t.Fatalf("DeliveredAt = %v, %v; want %v", at, ok, want)
	}
	if _, ok := DeliveredAt(filepath.Join(t.TempDir(), "missing.log")); ok {
		t.Fatal("a missing log records a delivery")
	}
}
