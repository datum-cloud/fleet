package httpsboot_test

import (
	"testing"

	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/httpsboot/storetest"
)

// The in-memory store passes the suite every store runs.
func TestMemoryWindowStore(t *testing.T) {
	storetest.Run(t, func(*testing.T) httpsboot.WindowStore { return httpsboot.NewMemoryWindowStore() }, storetest.Options{})
}
