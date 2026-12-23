package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"

	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/projectdiscovery"
	"go.datum.net/fleet/internal/serverstatus"
	"go.datum.net/fleet/internal/tenancy"
	resourcemanagerv1alpha1 "go.miloapis.com/milo/pkg/apis/resourcemanager/v1alpha1"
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

// miloProjects resolves a Milo Project from the root control plane, so a
// recovery can tell a project that is gone. A project it cannot read is
// unavailable; only one Milo reports NotFound is gone.
type miloProjects struct {
	reader ctrlclient.Reader
}

func (m miloProjects) Resolve(ctx context.Context, ref fleetv1.TypedReference) (tenancy.Consumer, error) {
	if err := tenancy.Supported(ref); err != nil {
		return tenancy.Consumer{}, err
	}
	if ref.APIGroup != tenancy.ProjectGroup || ref.Kind != tenancy.ProjectKind {
		return tenancy.Consumer{}, fmt.Errorf("%w: the managed mode serves Projects only", tenancy.ErrUnsupportedConsumer)
	}
	project := &resourcemanagerv1alpha1.Project{}
	if err := m.reader.Get(ctx, ctrlclient.ObjectKey{Name: ref.Name}, project); apierrors.IsNotFound(err) {
		return tenancy.Consumer{}, fmt.Errorf("%w: %v", tenancy.ErrConsumerGone, err)
	} else if err != nil {
		return tenancy.Consumer{}, fmt.Errorf("%w: %v", tenancy.ErrConsumerUnavailable, err)
	}
	if project.UID == "" {
		return tenancy.Consumer{}, fmt.Errorf("%w: project %s has no identity", tenancy.ErrConsumerUnavailable, ref.Name)
	}
	return tenancy.Consumer{Ref: ref, UID: project.UID}, nil
}
