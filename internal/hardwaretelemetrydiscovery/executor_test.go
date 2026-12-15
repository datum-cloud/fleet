package hardwaretelemetrydiscovery

import (
	"context"
	"net/http"
	"testing"
)

func TestDiscoveryUsesOnlySelectedExecutor(t *testing.T) {
	fixture := newFixture(t)
	calls := 0
	execute := func(request *http.Request) (*http.Response, error) {
		calls++
		return nil, ErrDiscovery
	}
	if _, _, err := DiscoverUsing(context.Background(), fixture.device, fixture.credential, Ledger{}, execute); err == nil || calls != 1 || fixture.requests.Load() != 0 {
		t.Fatal("discovery bypassed remote executor", err, calls, fixture.requests.Load())
	}
	if _, _, err := DiscoverUsing(context.Background(), fixture.device, fixture.credential, Ledger{}, nil); err == nil || fixture.requests.Load() != 0 {
		t.Fatal("missing executor allowed direct discovery")
	}
}
