package main

import (
	"context"
	"errors"
	"testing"
	"time"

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

// TestCustomersDoNotFlap keeps the last customers for a while when they cannot
// be read, are none, or come too late, and knows nothing before the first read.
func TestCustomersDoNotFlap(t *testing.T) {
	now := time.Unix(1, 0)
	if customers(projectdiscovery.StaticDiscovery{"project-a"}, nil) != nil {
		t.Error("one fixed project says nothing about the others")
	}
	served := projectdiscovery.StaticDiscovery{"project-a"}
	failures := map[string]discovered{"not synced": {served, errors.New("not synced"), nil}, "not listed": {served, nil, errors.New("not listed")}, "empty": {}}
	source := &discovered{}
	read := customers(source, func() time.Time { return now })
	check := func(when string, known bool) {
		t.Helper()
		found, err := read(context.Background())
		if known != (err == nil) || known != found["project-a"] || len(found) > 1 {
			t.Errorf("%s: customers = %v, %v, want known %v", when, found, err, known)
		}
	}
	for name, failure := range failures {
		*source = failure
		check("before the first read, "+name, false)
	}
	for name, failure := range failures {
		*source = discovered{StaticDiscovery: served}
		check("read", true)
		*source = failure
		now = now.Add(customersKept - time.Second)
		check(name+", soon after", true)
		now = now.Add(time.Second)
		check(name+", too long after", false)
	}
}
