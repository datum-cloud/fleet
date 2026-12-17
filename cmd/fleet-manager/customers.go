package main

import (
	"context"
	"time"

	"go.datum.net/fleet/internal/projectdiscovery"
	"go.datum.net/fleet/internal/serverstatus"
)

const customersBudget = 5 * time.Second

// customers is the manager's own customer set, as readiness reads it, for the
// server summaries. It is nil in single mode, whose one fixed project says
// nothing about the others.
func customers(discovery projectdiscovery.Discovery) serverstatus.Customers {
	if _, fixed := discovery.(projectdiscovery.StaticDiscovery); fixed || discovery == nil {
		return nil
	}
	return func(ctx context.Context) (map[string]bool, error) {
		ctx, cancel := context.WithTimeout(ctx, customersBudget)
		defer cancel()
		if err := discovery.Synced(ctx); err != nil {
			return nil, err
		}
		names, err := discovery.Expected(ctx)
		if err != nil {
			return nil, err
		}
		projects := make(map[string]bool, len(names))
		for _, name := range names {
			projects[string(name)] = true
		}
		return projects, nil
	}
}
