// Package systemreads is a test harness that counts how often an operation
// reads a server's ComputerSystem. Some BMC firmware stops serving that page
// after a fixed number of reads since the BMC last restarted.
package systemreads

import (
	"context"
	"crypto/tls"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"go.datum.net/fleet/internal/redfish"
	"go.datum.net/fleet/internal/site"
)

// Limit is about how many reads of the System one AMI MegaRAC build serves
// between two restarts of the BMC.
const Limit = 780

// BMC is a fake BMC on an in-memory network that counts its System reads.
// Inside a synctest bubble, an operation against it runs at its production
// intervals without waiting for them.
type BMC struct {
	reads atomic.Int64
	dial  redfish.Dial
}

// Serve takes the handler and certificate of a started loopback server,
// closes that server, and serves them in memory instead. systemPath is the
// page to count.
func Serve(t testing.TB, loopback *httptest.Server, systemPath string) *BMC {
	t.Helper()
	handler, config := loopback.Config.Handler, loopback.TLS
	loopback.Close()
	b := &BMC{}
	server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.TrimSuffix(r.URL.Path, "/") == systemPath {
			b.reads.Add(1)
		}
		handler.ServeHTTP(w, r)
	}))
	server.TLS = config
	memory := server.Client().Transport.(*http.Transport).DialTLSContext
	b.dial = func(ctx context.Context, network, address string) (net.Conn, error) {
		conn, err := memory(ctx, network, address)
		if err != nil {
			return nil, err
		}
		return conn.(*tls.Conn).NetConn(), nil
	}
	return b
}

// Dial opens a pinned client to the BMC with the site's own request timeout.
func (b *BMC) Dial(endpoint, username, password, pin string) (*redfish.Client, error) {
	return redfish.NewPinnedClientDial(endpoint, username, password, pin, site.BMCRequestTimeout, b.dial)
}

// Reads is how many times the System was read since the last Reads.
func (b *BMC) Reads() int { return int(b.reads.Swap(0)) }

// Within fails the test when an operation read the System more often than
// its budget allows.
func Within(t testing.TB, operation string, reads, budget int) {
	t.Helper()
	if reads > budget {
		t.Errorf("%s read the System %d times, over its budget of %d (the BMC stops serving it after about %d)", operation, reads, budget, Limit)
		return
	}
	t.Logf("%s read the System %d times, %.0f%% of %d; budget %d", operation, reads, 100*float64(reads)/Limit, Limit, budget)
}
