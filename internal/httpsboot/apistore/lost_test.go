package apistore

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"

	bootv1 "go.datum.net/fleet/internal/api/boot/v1alpha1"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/httpsboot/storetest"
)

// lossyAPI loses the answers to a store's status writes: while lose is
// positive, a write lands and the store is told it failed, as a write whose
// answer timed out is. While blind is set, the reads that follow fail too.
type lossyAPI struct {
	client.Client
	lose  atomic.Int32
	lost  atomic.Int32
	blind atomic.Bool
}

var errAnswerLost = errors.New("synthetic: the write landed and its answer was lost")

func (l *lossyAPI) Status() client.SubResourceWriter {
	return lossyStatus{SubResourceWriter: l.Client.Status(), api: l}
}

func (l *lossyAPI) Get(ctx context.Context, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
	if l.blind.Load() {
		return errNoAnswer
	}
	return l.Client.Get(ctx, key, object, options...)
}

type lossyStatus struct {
	client.SubResourceWriter
	api *lossyAPI
}

func (s lossyStatus) Update(ctx context.Context, object client.Object, options ...client.SubResourceUpdateOption) error {
	if s.api.lose.Load() <= 0 {
		return s.SubResourceWriter.Update(ctx, object, options...)
	}
	// The caller's object is left as it was: it never saw the answer.
	if err := s.SubResourceWriter.Update(ctx, object.DeepCopyObject().(client.Object), options...); err != nil {
		return err
	}
	s.api.lose.Add(-1)
	s.api.lost.Add(1)
	return errAnswerLost
}

// lossy makes a store lose the answers to its status writes.
func lossy(store *Store) *lossyAPI {
	api := &lossyAPI{Client: store.api}
	store.api = api
	return api
}

// hanging is an API server that accepts a request and never answers it,
// while hung is set. A watch is let through: it is how the store loaded.
type hanging struct {
	hung *atomic.Bool
	next http.RoundTripper
}

func (h hanging) RoundTrip(request *http.Request) (*http.Response, error) {
	if h.hung.Load() && request.URL.Query().Get("watch") != "true" {
		<-request.Context().Done()
		return nil, request.Context().Err()
	}
	return h.next.RoundTrip(request)
}

// lostTests check what the store and the endpoint do when a write to the API
// server lands and its answer does not arrive, and when the API server does
// not answer at all.
func lostTests(t *testing.T, c *cluster) {
	ctx := context.Background()

	// The write that ends an open lands and its answer is lost. The open is
	// answered with the window it opened: the window is not removed and
	// opened again under another boot secret.
	t.Run("an open whose last write lost its answer returns its window", func(t *testing.T) {
		namespace := c.namespace(t)
		store := c.process(t, namespace)
		api := lossy(store)
		image := newInstaller(t)
		e := image.endpoint(t, store)
		request := image.request("deviceinstallation.server-example-install-abcde.7", "default/server-example", pairMAC)
		key := httpsboot.WindowKey(request.Operation)

		api.lose.Store(1)
		answer := e.open(request)
		if answer.Code != http.StatusOK || api.lost.Load() != 1 {
			t.Fatalf("the open whose last write lost its answer was answered %d %s, with %d answers lost", answer.Code, answer.Body, api.lost.Load())
		}
		opened, err := httpsboot.DecodeOpenedWindow(answer.Body)
		if err != nil {
			t.Fatal(err)
		}
		object, secret := c.object(t, namespace, key), c.secretOf(t, namespace, key)
		if !object.Status.SecretWritten || object.Spec.BootSecretSHA256 != opened.BootSecretSHA256 || secret == nil || string(secret.Data[secretBoot]) != opened.BootSecret {
			t.Fatalf("the window the open answered with is not the one the API holds: %+v", object.Status)
		}
		again, err := httpsboot.DecodeOpenedWindow(e.open(request).Body)
		if err != nil || again.BootSecret != opened.BootSecret {
			t.Fatalf("the repeat of the open was answered with another window: %v", err)
		}
		var windows bootv1.BootWindowList
		if err := c.admin.List(ctx, &windows, client.InNamespace(namespace)); err != nil || len(windows.Items) != 1 || windows.Items[0].UID != object.UID {
			t.Fatalf("the open left %d windows: %v", len(windows.Items), err)
		}
		if got := e.ask(false, http.MethodGet, httpsboot.BootSecretPath(opened.BootSecret), serverSource, nil); got.Code != http.StatusOK {
			t.Fatalf("the loader of the window: %d %s", got.Code, got.Body)
		}
	})

	// The same, and the read that would show whether the write landed fails
	// too. The store cannot tell, so it removes nothing: the open is answered
	// 503, and its repeat is answered with the window that did open.
	t.Run("an open that cannot tell whether its last write landed removes nothing", func(t *testing.T) {
		namespace := c.namespace(t)
		store := c.process(t, namespace)
		api := lossy(store)
		image := newInstaller(t)
		e := image.endpoint(t, store)
		request := image.request("deviceinstallation.server-example-install-abcde.7", "default/server-example", pairMAC)
		key := httpsboot.WindowKey(request.Operation)

		api.lose.Store(1)
		api.blind.Store(true)
		if answer := e.open(request); answer.Code != http.StatusServiceUnavailable {
			t.Fatalf("an open that could not tell whether it landed was answered %d %s", answer.Code, answer.Body)
		}
		api.blind.Store(false)
		object := c.object(t, namespace, key)
		if !object.Status.SecretWritten {
			t.Fatal("the window that opened was not left as it was")
		}
		opened, err := httpsboot.DecodeOpenedWindow(e.open(request).Body)
		if err != nil || opened.BootSecretSHA256 != object.Spec.BootSecretSHA256 || !httpsboot.ValidSecret(opened.BootSecret) {
			t.Fatalf("the repeat of the open was not answered with the window that opened: %v", err)
		}
	})

	// The write that takes the config lands and its answer is lost. The
	// config is served by that same request, from a read made after the
	// write, and goes to nobody but the pinned source.
	t.Run("a config whose take lost its answer is served", func(t *testing.T) {
		p := newPair(t, c, Options{})
		api := lossy(p.stores[1])
		p.open()
		capability := p.capability()
		p.caughtUp()
		eventually(t, "the second process to see the pin", func() bool {
			window, cached := p.stores[1].windows.inCache(p.key)
			return cached && window.Status.Source != ""
		})
		lostBefore := api.lost.Load()
		api.lose.Store(1)
		config := p.file(1, capability, httpsboot.WindowConfig)
		if api.lost.Load() != lostBefore+1 {
			t.Fatalf("the take's answer was not lost: the config was answered %d", config.Code)
		}
		p.want("the config whose take lost its answer", config, http.StatusOK)
		if !c.object(t, p.namespace, p.key).Status.ConfigTaken {
			t.Fatal("the config was served and is not recorded as taken")
		}
		p.want("the config asked for by another address", p.e[1].ask(false, http.MethodGet, httpsboot.WindowPath(capability, httpsboot.WindowConfig), otherSource, nil), http.StatusNotFound)
		p.want("the installer's first status", p.installerStatus(0, capability, "started"), http.StatusNoContent)
		p.want("the config after the installer's first status", p.file(1, capability, httpsboot.WindowConfig), http.StatusGone)
	})

	// An API server that accepts a request and never answers costs a caller
	// the store's timeout, not the half minute a connection is held for: the
	// store answers that it could not answer, and the route answers 503.
	t.Run("an API server that does not answer is given up within the timeout", func(t *testing.T) {
		var hung atomic.Bool
		config := rest.CopyConfig(c.endpoint)
		config.Wrap(func(next http.RoundTripper) http.RoundTripper { return hanging{hung: &hung, next: next} })
		namespace := c.namespace(t)
		store := c.processWith(t, config, Options{Namespace: namespace, Timeout: 300 * time.Millisecond})
		image := newInstaller(t)
		e := image.endpoint(t, store)
		request := image.request("deviceinstallation.server-example-install-abcde.7", "default/server-example", pairMAC)
		opened, err := httpsboot.DecodeOpenedWindow(e.open(request).Body)
		if err != nil {
			t.Fatal(err)
		}
		if got := e.ask(false, http.MethodGet, httpsboot.BootSecretPath(opened.BootSecret), serverSource, nil); got.Code != http.StatusOK {
			t.Fatalf("the loader: %d %s", got.Code, got.Body)
		}

		hung.Store(true)
		within := func(what string, call func()) {
			t.Helper()
			began := time.Now()
			call()
			if took := time.Since(began); took > 3*time.Second {
				t.Fatalf("%s held its caller for %s, with a timeout of 300ms", what, took)
			}
		}
		within("a read of a window this process does not hold", func() {
			if _, err := store.Fresh(ctx, storetest.Key("unknown"), time.Now()); err == nil || errors.Is(err, httpsboot.ErrStoreNotFound) {
				t.Fatalf("a read the API server never answered: %v", err)
			}
		})
		within("the script of an unknown server", func() {
			if got := e.ask(false, http.MethodGet, httpsboot.NextPath("aa:aa:aa:aa:aa:99"), serverSource, nil); got.Code != http.StatusServiceUnavailable {
				t.Fatalf("a lookup the API server never answered was answered %d %s", got.Code, got.Body)
			}
		})
		within("the worker's read of an unknown window", func() {
			if got := e.ask(true, http.MethodGet, httpsboot.EvidenceWindowPath(storetest.Key("unknown")), workerSource, nil); got.Code != http.StatusServiceUnavailable {
				t.Fatalf("a read the API server never answered was answered %d %s", got.Code, got.Body)
			}
		})
		within("an open", func() {
			other := image.request("deviceinstallation.other.1", "default/server-other", "aa:aa:aa:aa:aa:42")
			if got := e.open(other); got.Code != http.StatusServiceUnavailable {
				t.Fatalf("an open the API server never answered was answered %d %s", got.Code, got.Body)
			}
		})
		hung.Store(false)
		if got := e.ask(false, http.MethodGet, httpsboot.NextPath("aa:aa:aa:aa:aa:99"), serverSource, nil); got.Code != http.StatusNotFound {
			t.Fatalf("the script of an unknown server once the API server answers: %d %s", got.Code, got.Body)
		}
	})
}
