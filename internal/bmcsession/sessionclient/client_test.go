package sessionclient

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"

	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/bmcsession/connector"
	"go.datum.net/fleet/internal/envteststart"
)

func start(t *testing.T) *Client {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS required")
	}
	environment := &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join("..", "..", "..", "config", "base", "crd")}, ErrorIfCRDPathMissing: true}
	config, err := envteststart.Start(environment)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = environment.Stop() })
	sessions, err := New(config)
	if err != nil {
		t.Fatal(err)
	}
	return sessions
}

var request = connector.Request{Namespace: "default", Machine: "web-1", Profile: "Boot", PublicKey: "ed25519:" + strings.Repeat("A", 43) + "=", TTL: 20 * time.Minute}

// later writes the session's status after the client starts waiting, as
// the Fleet provider for Metal does.
func later(t *testing.T, c *Client, name string, status fleetv1.MachineManagementSessionStatus) {
	go func() {
		time.Sleep(300 * time.Millisecond)
		session := &fleetv1.MachineManagementSession{}
		if err := c.API.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: name}, session); err != nil {
			t.Error(err)
			return
		}
		session.Status = status
		if err := c.API.Status().Update(context.Background(), session); err != nil {
			t.Error(err)
		}
	}()
}

func TestTheConnectorsSessionAPI(t *testing.T) {
	c := start(t)
	ctx := context.Background()

	name, err := c.Create(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	created := &fleetv1.MachineManagementSession{}
	if err := c.API.Get(ctx, client.ObjectKey{Namespace: "default", Name: name}, created); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(name, "web-1-bmc-") || created.Spec.MachineRef.Name != "web-1" || created.Spec.Profile != "Boot" || created.Spec.Lifetime() != 20*time.Minute || created.Spec.ClientPublicKey != request.PublicKey {
		t.Fatalf("created %s %+v", name, created.Spec)
	}

	expires := metav1.NewTime(time.Now().Add(20 * time.Minute).Truncate(time.Second))
	connection := &fleetv1.SessionConnection{RelayURLs: []string{"https://relay.example.invalid"}, RouteID: "route-example-0123456789", GatewayPin: strings.Repeat("ab", 32)}
	later(t, c, name, fleetv1.MachineManagementSessionStatus{Phase: fleetv1.SessionReady, ExpiresAt: &expires, Connection: connection})
	session, err := c.WaitReady(ctx, "default", name)
	if err != nil {
		t.Fatal(err)
	}
	if session.Name != name || session.RouteID != connection.RouteID || session.GatewayPin != connection.GatewayPin || len(session.RelayURLs) != 1 || !session.ExpiresAt.Equal(expires.Time) {
		t.Fatalf("session = %+v", session)
	}

	if err := c.Delete(ctx, "default", name); err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, "default", name); err != nil {
		t.Fatalf("a second delete: %v", err)
	}
}

func TestWaitReadyFailsOnceTheSessionEnds(t *testing.T) {
	c := start(t)
	ctx := context.Background()
	name, err := c.Create(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	later(t, c, name, fleetv1.MachineManagementSessionStatus{Phase: fleetv1.SessionEnded, Result: &fleetv1.SessionResult{Outcome: fleetv1.SessionCancelled, Reason: "ProfileNotOffered", Message: "The Machine's offering does not allow this session profile."}})
	if _, err := c.WaitReady(ctx, "default", name); !errors.Is(err, ErrEnded) || !strings.Contains(err.Error(), "ProfileNotOffered") {
		t.Fatalf("err = %v", err)
	}
	// A session deleted while the connector waits ends the wait.
	other, err := c.Create(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		time.Sleep(300 * time.Millisecond)
		_ = c.Delete(ctx, "default", other)
	}()
	if _, err := c.WaitReady(ctx, "default", other); err == nil {
		t.Fatal("waiting on a deleted session succeeded")
	}
}

// TestFollowSeesTheResultBeforeTheSessionGoes: the Fleet provider for Metal
// records the result on a deleted session, then removes its finalizer.
// Follow, started before the delete, returns that result.
func TestFollowSeesTheResultBeforeTheSessionGoes(t *testing.T) {
	c := start(t)
	ctx := context.Background()
	name, err := c.Create(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	key := client.ObjectKey{Namespace: "default", Name: name}
	session := &fleetv1.MachineManagementSession{}
	if err := c.API.Get(ctx, key, session); err != nil {
		t.Fatal(err)
	}
	session.Finalizers = []string{fleetv1.SessionFinalizer}
	if err := c.API.Update(ctx, session); err != nil {
		t.Fatal(err)
	}
	wait, err := c.Follow(ctx, "default", name)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, "default", name); err != nil {
		t.Fatal(err)
	}
	sent := metav1.NewTime(time.Now().Truncate(time.Second))
	go func() {
		time.Sleep(300 * time.Millisecond)
		current := &fleetv1.MachineManagementSession{}
		if err := c.API.Get(ctx, key, current); err != nil {
			t.Error(err)
			return
		}
		current.Status = fleetv1.MachineManagementSessionStatus{Phase: fleetv1.SessionEnded, Result: &fleetv1.SessionResult{
			Outcome: fleetv1.SessionFailed, Reason: "Unproven", Message: "Synthetic result.",
			Steps: []fleetv1.SessionStep{{Action: "ForceRestart", SentAt: sent, Proven: false}},
		}}
		if err := c.API.Status().Update(ctx, current); err != nil {
			t.Error(err)
			return
		}
		current.Finalizers = nil
		if err := c.API.Update(ctx, current); err != nil {
			t.Error(err)
		}
	}()
	waitCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	result, err := wait(waitCtx)
	if err != nil {
		t.Fatal(err)
	}
	if result.Outcome != fleetv1.SessionFailed || len(result.Steps) != 1 || result.Steps[0].Action != "ForceRestart" || result.Steps[0].Proven {
		t.Fatalf("result = %+v", result)
	}
}

// TestFollowReportsASessionGoneWithoutAResult: a session whose finalizer
// was removed by force leaves no result.
func TestFollowReportsASessionGoneWithoutAResult(t *testing.T) {
	c := start(t)
	ctx := context.Background()
	name, err := c.Create(ctx, request)
	if err != nil {
		t.Fatal(err)
	}
	wait, err := c.Follow(ctx, "default", name)
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Delete(ctx, "default", name); err != nil {
		t.Fatal(err)
	}
	waitCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	if _, err := wait(waitCtx); !errors.Is(err, ErrNoResult) {
		t.Fatalf("err = %v", err)
	}
}
