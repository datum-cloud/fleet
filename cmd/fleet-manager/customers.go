package main

import (
	"context"
	"errors"
	"time"

	"go.datum.net/fleet/internal/projectdiscovery"
	"go.datum.net/fleet/internal/serverstatus"
)

// customersBudget bounds how long one status pass waits for the customers.
const customersBudget = time.Second

// customers is the manager's own customer set, as readiness reads it, for the
// server summaries. It is nil in single mode, whose one fixed project says
// nothing about the others. An empty set is not told from a failed read, so it
// is an error too.
func customers(discovery projectdiscovery.Discovery) serverstatus.Customers {
	if _, fixed := discovery.(projectdiscovery.StaticDiscovery); fixed || discovery == nil {
		return nil
	}
	return func(ctx context.Context) (map[string]bool, error) { return readCustomers(ctx, discovery) }
}

func readCustomers(ctx context.Context, discovery projectdiscovery.Discovery) (map[string]bool, error) {
	ctx, cancel := context.WithTimeout(ctx, customersBudget)
	defer cancel()
	if err := discovery.Synced(ctx); err != nil {
		return nil, err
	}
	names, err := discovery.Expected(ctx)
	if err != nil {
		return nil, err
	}
	if len(names) == 0 {
		return nil, errors.New("no project is a customer")
	}
	projects := make(map[string]bool, len(names))
	for _, name := range names {
		projects[string(name)] = true
	}
	return projects, nil
}
