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

func TestCustomersAreKnownOnlyFromASyncedConsumerList(t *testing.T) {
	if customers(projectdiscovery.StaticDiscovery{"project-a"}) != nil {
		t.Error("one fixed project says nothing about the others")
	}
	served := projectdiscovery.StaticDiscovery{"project-a"}
	found, err := customers(discovered{StaticDiscovery: served})(context.Background())
	if err != nil || len(found) != 1 || !found["project-a"] {
		t.Errorf("customers = %v, %v", found, err)
	}
	for _, unknown := range []discovered{{served, errors.New("not synced"), nil}, {served, nil, errors.New("not listed")}} {
		if found, err := customers(unknown)(context.Background()); err == nil || found != nil {
			t.Errorf("customers = %v, %v, want unknown", found, err)
		}
	}
}
