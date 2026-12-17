package main

import (
	"context"
	"errors"
	"testing"

	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"

	"go.datum.net/fleet/internal/projectdiscovery"
)

type discovered struct {
	projectdiscovery.StaticDiscovery
	synced, expected error
}

func (d discovered) Synced(context.Context) error { return d.synced }

func (d discovered) Expected(ctx context.Context) ([]multicluster.ClusterName, error) {
	names, _ := d.StaticDiscovery.Expected(ctx)
	return names, d.expected
}

// TestCustomersAreKnownOnlyFromAGoodRead reads them, and fails when they
// cannot be read or are none.
func TestCustomersAreKnownOnlyFromAGoodRead(t *testing.T) {
	if customers(projectdiscovery.StaticDiscovery{"project-a"}) != nil {
		t.Error("one fixed project says nothing about the others")
	}
	served := projectdiscovery.StaticDiscovery{"project-a"}
	for name, test := range map[string]struct {
		source discovered
		known  bool
	}{"read": {discovered{StaticDiscovery: served}, true}, "not synced": {discovered{served, errors.New("not synced"), nil}, false}, "not listed": {discovered{served, nil, errors.New("not listed")}, false}, "empty": {}} {
		found, err := customers(test.source)(context.Background())
		if test.known != (err == nil) || test.known != found["project-a"] || len(found) > 1 {
			t.Errorf("%s: customers = %v, %v, want known %v", name, found, err, test.known)
		}
	}
}
