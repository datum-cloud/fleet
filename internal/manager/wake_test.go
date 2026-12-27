package manager

import (
	"context"
	"errors"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"

	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/multiclustertest"
)

// TestAMachineIsWokenAfterItsWait names a wait while a provider event is
// handled, and has the Machine's own controller handle it again after that.
func TestAMachineIsWokenAfterItsWait(t *testing.T) {
	const wait = 300 * time.Millisecond
	provider := providerProject(t, new(atomic.Int64))
	consumer := newConsumer(t, "consumer", mcNamespace("consumer-ns"),
		&fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: "waits", UID: "waits-uid", Generation: 1}})
	root := newMilo(t, map[string]types.UID{"provider": "provider-project", "consumer": "consumer-project"})
	providerIdentity := root.identity(t, "provider")

	var replayed atomic.Bool
	var named, woken atomic.Int64
	discovery := multiclustertest.NewProvider()
	providerCluster := provider.NewCluster()
	startFleet(t, discovery, root, SetupOptions{
		HandlersFor: func(binding ProjectBinding) (Handlers, error) {
			handlers, err := DefaultHandlers(binding)
			handlers.Machine = HandlerFunc(func(ctx context.Context, _ ProjectRequest) Outcome {
				switch now := time.Now().UnixNano(); {
				case !fromProviderEvent(ctx) && named.Load() == 0:
					replayed.Store(true)
				case fromProviderEvent(ctx) && replayed.Load() && named.CompareAndSwap(0, now):
					return Outcome{WakeAfter: wait}
				case !fromProviderEvent(ctx):
					woken.CompareAndSwap(0, now)
				}
				return Outcome{}
			})
			return handlers, err
		},
		ProviderProject:  providerIdentity,
		ProviderCluster:  providerCluster,
		ProviderVerifier: root.verifierFor(providerIdentity),
	})
	discovery.Engage(t, context.Background(), consumer)
	eventually(t, "the project replays its Machine", replayed.Load)
	informer, err := providerCluster.FakeCache.InformerFor(fleetv1.GroupVersion.WithKind("MachineCapacity"))
	if err != nil {
		t.Fatal(err)
	}
	informer.EmitAdd(getCapacity(t, provider))
	eventually(t, "the Machine's own controller handles it again", func() bool { return woken.Load() != 0 })
	if early := time.Duration(woken.Load() - named.Load()); early < wait {
		t.Fatalf("woken after %s, want %s", early, wait)
	}
}

// TestAnInstallationIsWokenAtItsDeadline names the deadline while a provider
// event is handled, whose own retry would handle every project again. Another
// Installation fails on every pass, so that retry also comes later each time.
func TestAnInstallationIsWokenAtItsDeadline(t *testing.T) {
	const wait = 300 * time.Millisecond
	provider := providerProject(t, new(atomic.Int64))
	installation := func(name string) *fleetv1.Installation {
		return &fleetv1.Installation{ObjectMeta: metav1.ObjectMeta{Namespace: "default", Name: name, UID: types.UID(name + "-uid"), Generation: 1}}
	}
	consumer := newConsumer(t, "consumer", mcNamespace("consumer-ns"), installation("waits"), installation("fails"))
	root := newMilo(t, map[string]types.UID{"provider": "provider-project", "consumer": "consumer-project"})
	providerIdentity := root.identity(t, "provider")

	var mu sync.Mutex
	var replayed bool
	var named, woken time.Time
	discovery := multiclustertest.NewProvider()
	providerCluster := provider.NewCluster()
	startFleet(t, discovery, root, SetupOptions{
		HandlersFor: func(binding ProjectBinding) (Handlers, error) {
			handlers, err := DefaultHandlers(binding)
			handlers.Installation = HandlerFunc(func(ctx context.Context, request ProjectRequest) Outcome {
				if request.Name == "fails" {
					return Outcome{RetryError: errors.New("synthetic")}
				}
				mu.Lock()
				defer mu.Unlock()
				switch event := fromProviderEvent(ctx); {
				case !event && named.IsZero():
					replayed = true
				case event && named.IsZero() && replayed:
					named = time.Now()
					return Outcome{WakeAfter: wait}
				case !event && woken.IsZero():
					woken = time.Now()
				}
				return Outcome{}
			})
			return handlers, err
		},
		ProviderProject:  providerIdentity,
		ProviderCluster:  providerCluster,
		ProviderVerifier: root.verifierFor(providerIdentity),
	})
	discovery.Engage(t, context.Background(), consumer)
	at := func(value *time.Time) time.Time {
		mu.Lock()
		defer mu.Unlock()
		return *value
	}
	eventually(t, "the project replays its Installation", func() bool { mu.Lock(); defer mu.Unlock(); return replayed })
	informer, err := providerCluster.FakeCache.InformerFor(fleetv1.GroupVersion.WithKind("MachineCapacity"))
	if err != nil {
		t.Fatal(err)
	}
	informer.EmitAdd(getCapacity(t, provider))
	eventually(t, "a provider event names the deadline", func() bool { return !at(&named).IsZero() })
	eventually(t, "the Installation's own controller handles it again", func() bool { return !at(&woken).IsZero() })
	if early := at(&woken).Sub(at(&named)); early < wait {
		t.Fatalf("woken after %s, want %s", early, wait)
	}
}
