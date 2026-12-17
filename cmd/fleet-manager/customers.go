package main

import (
	"context"
	"errors"
	"time"

	"go.datum.net/fleet/internal/projectdiscovery"
	"go.datum.net/fleet/internal/serverstatus"
)

const (
	// customersBudget bounds how long one status pass waits for the customers.
	customersBudget = time.Second
	// customersKept is how long the last customers stand in while the current
	// ones cannot be read.
	customersKept = 10 * time.Minute
)

// customers is the manager's own customer set, as readiness reads it, for the
// server summaries. It is nil in single mode, whose one fixed project says
// nothing about the others. An empty set is not told from a failed read, so
// neither makes a project read as gone. The status pass alone calls it.
func customers(discovery projectdiscovery.Discovery, now func() time.Time) serverstatus.Customers {
	if _, fixed := discovery.(projectdiscovery.StaticDiscovery); fixed || discovery == nil {
		return nil
	}
	var last map[string]bool
	var at time.Time
	return func(ctx context.Context) (map[string]bool, error) {
		projects, err := readCustomers(ctx, discovery)
		if err == nil {
			last, at = projects, now()
			return projects, nil
		}
		if last != nil && now().Sub(at) < customersKept {
			return last, nil
		}
		return nil, err
	}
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
