// Package sessionclient implements the connector's session API against the
// Metal API: it creates, waits for and deletes MachineManagementSessions in
// one consumer project.
package sessionclient

import (
	"context"
	"errors"
	"fmt"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/bmcsession/connector"
)

// Client is a connector.Sessions for one consumer project's API.
type Client struct {
	API client.WithWatch
}

var _ connector.Sessions = (*Client)(nil)

// New returns a Client for the project's API at config.
func New(config *rest.Config) (*Client, error) {
	scheme := runtime.NewScheme()
	if err := fleetv1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	// The client reads one kind, so it needs no discovery.
	mapper := meta.NewDefaultRESTMapper([]schema.GroupVersion{fleetv1.GroupVersion})
	mapper.Add(fleetv1.GroupVersion.WithKind("MachineManagementSession"), meta.RESTScopeNamespace)
	api, err := client.NewWithWatch(config, client.Options{Scheme: scheme, Mapper: mapper})
	if err != nil {
		return nil, err
	}
	return &Client{API: api}, nil
}

// Create creates a session for the request's Machine, named after it.
func (c *Client) Create(ctx context.Context, req connector.Request) (string, error) {
	session := &fleetv1.MachineManagementSession{
		ObjectMeta: metav1.ObjectMeta{Namespace: req.Namespace, GenerateName: req.Machine + "-bmc-"},
		Spec: fleetv1.MachineManagementSessionSpec{
			MachineRef:      fleetv1.MachineReference{Name: req.Machine},
			Profile:         ops.ManagementProfile(req.Profile),
			ClientPublicKey: req.PublicKey,
		},
	}
	if req.TTL > 0 {
		session.Spec.TTL = &metav1.Duration{Duration: req.TTL}
	}
	if err := c.API.Create(ctx, session); err != nil {
		return "", err
	}
	return session.Name, nil
}

// ErrEnded is returned when a session ends before it is ready.
var ErrEnded = errors.New("the session ended before it was ready")

// WaitReady watches the session until it is Ready, and fails once it has
// ended or is gone. A watch the server closes is opened again from the last
// version seen.
func (c *Client) WaitReady(ctx context.Context, namespace, name string) (connector.Session, error) {
	ctx, cancel := context.WithTimeoutCause(ctx, Timeout, fmt.Errorf("the session %s was not ready within %s", name, Timeout))
	defer cancel()
	for {
		current := &fleetv1.MachineManagementSession{}
		if err := c.API.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, current); err != nil {
			return connector.Session{}, err
		}
		if session, done, err := ready(current); done {
			return session, err
		}
		var list fleetv1.MachineManagementSessionList
		watcher, err := c.API.Watch(ctx, &list, client.InNamespace(namespace), client.MatchingFields{"metadata.name": name},
			&client.ListOptions{Raw: &metav1.ListOptions{ResourceVersion: current.ResourceVersion, AllowWatchBookmarks: true}})
		if err != nil {
			return connector.Session{}, err
		}
		session, done, err := c.follow(ctx, watcher, name)
		watcher.Stop()
		if done {
			return session, err
		}
	}
}

// follow reads one watch until the session is decided or the watch ends.
func (c *Client) follow(ctx context.Context, watcher watch.Interface, name string) (connector.Session, bool, error) {
	for {
		select {
		case <-ctx.Done():
			return connector.Session{}, true, context.Cause(ctx)
		case event, open := <-watcher.ResultChan():
			if !open {
				return connector.Session{}, false, nil
			}
			switch event.Type {
			case watch.Deleted:
				return connector.Session{}, true, fmt.Errorf("the session %s was deleted", name)
			case watch.Error:
				// An expired version reads the session again.
				return connector.Session{}, false, nil
			case watch.Added, watch.Modified:
				if current, ok := event.Object.(*fleetv1.MachineManagementSession); ok && current.Name == name {
					if session, done, err := ready(current); done {
						return session, true, err
					}
				}
			}
		}
	}
}

// ready decides a session: Ready with a connection, or Ended.
func ready(current *fleetv1.MachineManagementSession) (connector.Session, bool, error) {
	status := current.Status
	switch {
	case status.Phase == fleetv1.SessionReady && status.Connection != nil:
		session := connector.Session{
			Name:       current.Name,
			RelayURLs:  append([]string(nil), status.Connection.RelayURLs...),
			RouteID:    status.Connection.RouteID,
			GatewayPin: status.Connection.GatewayPin,
		}
		if status.ExpiresAt != nil {
			session.ExpiresAt = status.ExpiresAt.Time
		}
		return session, true, nil
	case status.Phase == fleetv1.SessionEnded || status.Phase == fleetv1.SessionEnding || current.DeletionTimestamp != nil:
		if result := status.Result; result != nil {
			return connector.Session{}, true, fmt.Errorf("%w: %s, %s: %s", ErrEnded, result.Outcome, result.Reason, result.Message)
		}
		return connector.Session{}, true, ErrEnded
	}
	return connector.Session{}, false, nil
}

// ErrNoResult is returned when a session is gone and its result was not
// seen.
var ErrNoResult = errors.New("the session is gone, and its result was not seen")

// Follow reads the session and starts watching it. The function it returns
// waits until the session's result is recorded. Call Follow before deleting
// the session: the Fleet provider for Metal records the result, then lets
// the object go, and the watch sees that last version.
func (c *Client) Follow(ctx context.Context, namespace, name string) (func(context.Context) (*fleetv1.SessionResult, error), error) {
	key := client.ObjectKey{Namespace: namespace, Name: name}
	current := &fleetv1.MachineManagementSession{}
	if err := c.API.Get(ctx, key, current); err != nil {
		return nil, err
	}
	if result := recorded(current); result != nil {
		return func(context.Context) (*fleetv1.SessionResult, error) { return result, nil }, nil
	}
	watcher, err := c.watch(ctx, namespace, name, current.ResourceVersion)
	if err != nil {
		return nil, err
	}
	return func(ctx context.Context) (*fleetv1.SessionResult, error) {
		for {
			result, gone, done := followResult(ctx, watcher, name)
			watcher.Stop()
			if result != nil {
				return result, nil
			}
			if gone {
				return nil, ErrNoResult
			}
			if done {
				return nil, context.Cause(ctx)
			}
			// The watch closed or expired: read the session again.
			current := &fleetv1.MachineManagementSession{}
			if err := c.API.Get(ctx, key, current); apierrors.IsNotFound(err) {
				return nil, ErrNoResult
			} else if err != nil {
				return nil, err
			}
			if result := recorded(current); result != nil {
				return result, nil
			}
			if watcher, err = c.watch(ctx, namespace, name, current.ResourceVersion); err != nil {
				return nil, err
			}
		}
	}, nil
}

func (c *Client) watch(ctx context.Context, namespace, name, resourceVersion string) (watch.Interface, error) {
	var list fleetv1.MachineManagementSessionList
	return c.API.Watch(ctx, &list, client.InNamespace(namespace), client.MatchingFields{"metadata.name": name},
		&client.ListOptions{Raw: &metav1.ListOptions{ResourceVersion: resourceVersion, AllowWatchBookmarks: true}})
}

// followResult reads one watch until the session's result is recorded, the
// session is gone, ctx ends (done) or the watch ends (none of them).
func followResult(ctx context.Context, watcher watch.Interface, name string) (result *fleetv1.SessionResult, gone, done bool) {
	for {
		select {
		case <-ctx.Done():
			return nil, false, true
		case event, open := <-watcher.ResultChan():
			if !open || event.Type == watch.Error {
				return nil, false, false
			}
			current, ok := event.Object.(*fleetv1.MachineManagementSession)
			if !ok || current.Name != name {
				continue
			}
			if result := recorded(current); result != nil {
				return result, false, false
			}
			if event.Type == watch.Deleted {
				return nil, true, false
			}
		}
	}
}

// recorded is the session's result once it has ended.
func recorded(session *fleetv1.MachineManagementSession) *fleetv1.SessionResult {
	if session.Status.Phase == fleetv1.SessionEnded && session.Status.Result != nil {
		return session.Status.Result
	}
	return nil
}

// Delete deletes the session. One already gone is not an error.
func (c *Client) Delete(ctx context.Context, namespace, name string) error {
	session := &fleetv1.MachineManagementSession{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}
	if err := c.API.Delete(ctx, session); err != nil && !apierrors.IsNotFound(err) {
		return err
	}
	return nil
}

// Timeout bounds WaitReady: a session waits up to five minutes for
// admission, and a little longer for the site's gateway.
const Timeout = 7 * time.Minute
