package apistore

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"

	bootv1 "go.datum.net/fleet/internal/api/boot/v1alpha1"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/httpsboot/storetest"
)

// creatingAPI runs beforeCreate before each create the store sends.
type creatingAPI struct {
	client.Client
	beforeCreate func(client.Object)
}

func (a *creatingAPI) Create(ctx context.Context, object client.Object, options ...client.CreateOption) error {
	a.beforeCreate(object)
	return a.Client.Create(ctx, object, options...)
}

type deletingAPI struct {
	client.Client
	beforeDelete func(client.Object)
}

func (a *deletingAPI) Delete(ctx context.Context, object client.Object, options ...client.DeleteOption) error {
	a.beforeDelete(object)
	return a.Client.Delete(ctx, object, options...)
}

// refusingAPI fails the store's status writes without sending them, while
// refuse is positive: the write did not land, and the error does not say so.
type refusingAPI struct {
	client.Client
	refuse atomic.Int32
}

var errNotSent = errors.New("synthetic: the write was not sent and the error does not say so")

func (a *refusingAPI) Status() client.SubResourceWriter {
	return refusingStatus{SubResourceWriter: a.Client.Status(), api: a}
}

type refusingStatus struct {
	client.SubResourceWriter
	api *refusingAPI
}

func (s refusingStatus) Update(ctx context.Context, object client.Object, options ...client.SubResourceUpdateOption) error {
	if s.api.refuse.Add(-1) >= 0 {
		return errNotSent
	}
	return s.SubResourceWriter.Update(ctx, object, options...)
}

// sweepTests check the removal of a window whose open never finished, and
// the checks an open makes of what it wrote: each names the object it means
// by its UID, and the sweep by its resourceVersion too, so neither ever
// removes a window or a Secret another open wrote under the same name.
func sweepTests(t *testing.T, c *cluster) {
	ctx := context.Background()
	admission := httpsboot.Admission{Now: storetest.Now}
	window := storetest.Window("a", "default/one", "aa:aa:aa:aa:aa:01")
	cached := func(t *testing.T, store *Store, key string) *bootv1.BootWindow {
		t.Helper()
		var seen *bootv1.BootWindow
		eventually(t, "the store to see the window", func() bool {
			object, ok := store.windows.inCache(key)
			seen = object
			return ok
		})
		return seen
	}

	// The grace time is an hour here, so nothing depends on how long the
	// test takes: the sweep must leave the window and say when to look again.
	t.Run("a window whose open has not finished is left alone inside its grace time", func(t *testing.T) {
		namespace := c.namespace(t)
		store := c.processWith(t, c.endpoint, Options{Namespace: namespace, Grace: time.Hour})
		left := c.leftover(t, namespace, window)
		cached(t, store, left.Name)
		for range 2 {
			again, err := store.reapOne(ctx, left.Name)
			if err != nil || again <= 0 || again > time.Hour {
				t.Fatalf("the sweep of a window inside its grace time: again in %s, %v", again, err)
			}
		}
		if object := c.object(t, namespace, left.Name); object.UID != left.UID || object.DeletionTimestamp != nil {
			t.Fatal("the sweep removed a window inside its grace time")
		}
		// It still holds its Device, as an open in progress does.
		if _, err := store.Create(ctx, storetest.Window("b", "default/one", "aa:aa:aa:aa:aa:02"), storetest.Secrets("b"), admission); !errors.Is(err, httpsboot.ErrStoreHeld) {
			t.Fatalf("a create for the Device of a window inside its grace time: %v", err)
		}
	})

	// The cache still shows a leftover that is gone, and a window was opened
	// again under its key. The sweep names the leftover it saw, so the
	// window that took its place is not removed for it.
	t.Run("a window written again under a leftover's key is not removed for it", func(t *testing.T) {
		namespace := c.namespace(t)
		grace := 3 * time.Second
		store := c.processWith(t, c.endpoint, Options{Namespace: namespace, Grace: grace})
		left := c.leftover(t, namespace, window)
		cached(t, store, left.Name)
		holdBack(store.windows)
		// The store's own sweep may have removed the leftover already, on a
		// runner that stalled for longer than the grace time.
		if err := c.direct.Delete(ctx, left.DeepCopy()); client.IgnoreNotFound(err) != nil {
			t.Fatal(err)
		}
		again := c.leftover(t, namespace, window)
		if again.UID == left.UID {
			t.Fatal("the window written again has the UID of the one it replaced, so the test proves nothing")
		}
		// The leftover the cache shows is past its grace time from here on,
		// however long the test took to get here.
		time.Sleep(time.Until(left.CreationTimestamp.Add(grace + 100*time.Millisecond)))
		if seen, ok := store.windows.inCache(left.Name); !ok || seen.UID != left.UID {
			t.Fatal("the cache that was held back does not show the leftover")
		}
		if wait, err := store.reapOne(ctx, left.Name); err != nil || wait != 0 {
			t.Fatalf("the sweep of a leftover whose key was written again: again in %s, %v", wait, err)
		}
		if object := c.object(t, namespace, left.Name); object.UID != again.UID || object.DeletionTimestamp != nil {
			t.Fatal("the sweep removed the window written under the leftover's key")
		}
	})

	// The write that ends an open fails and did not land. The open removes
	// what it wrote, so the Device is free for the next open.
	t.Run("an open whose last write did not land removes its window and its Secret", func(t *testing.T) {
		namespace := c.namespace(t)
		store := c.process(t, namespace)
		api := &refusingAPI{Client: store.api}
		store.api = api
		api.refuse.Store(1)
		if _, err := store.Create(ctx, window, storetest.Secrets("a"), admission); !errors.Is(err, errNotSent) {
			t.Fatalf("an open whose last write was not sent: %v", err)
		}
		var gone bootv1.BootWindow
		if err := c.admin.Get(ctx, types.NamespacedName{Namespace: namespace, Name: window.Key}, &gone); !apierrors.IsNotFound(err) {
			t.Fatalf("the window of an open that failed is still kept: %v", err)
		}
		if secret := c.secretOf(t, namespace, window.Key); secret != nil {
			t.Fatal("the Secret of an open that failed is still kept")
		}
		if _, err := store.Create(ctx, window, storetest.Secrets("a"), admission); err != nil {
			t.Fatalf("the open after one that failed: %v", err)
		}
	})

	// A Secret is left under the window's name, and while the open decides
	// what to do with it the window itself is removed and written again.
	// The open is refused, and removes neither the Secret nor that window:
	// neither is its own.
	t.Run("an open whose window was replaced under it removes nothing", func(t *testing.T) {
		namespace := c.namespace(t)
		store := c.process(t, namespace)
		old := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: SecretNamePrefix + window.Key,
			Annotations:     map[string]string{BootSecretAnnotation: httpsboot.SecretSHA256("an earlier window's boot secret")},
			OwnerReferences: earlierWindow(window.Key)},
			Data: map[string][]byte{secretBoot: []byte("an earlier window's boot secret")}}
		if err := c.direct.Create(ctx, old); err != nil {
			t.Fatal(err)
		}
		var replacement *bootv1.BootWindow
		store.api = &creatingAPI{Client: store.api, beforeCreate: func(object client.Object) {
			if _, ok := object.(*corev1.Secret); !ok || replacement != nil {
				return
			}
			if err := c.direct.Delete(ctx, &bootv1.BootWindow{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: window.Key}}); err != nil {
				t.Error(err)
			}
			replacement = c.leftover(t, namespace, window)
		}}
		_, err := store.Create(ctx, window, storetest.Secrets("a"), admission)
		if err == nil || !strings.Contains(err.Error(), "the window was replaced while it was being opened") {
			t.Fatalf("an open whose window was replaced under it: %v", err)
		}
		if replacement == nil {
			t.Fatal("the store never wrote the window's Secret")
		}
		if object := c.object(t, namespace, window.Key); object.UID != replacement.UID || object.DeletionTimestamp != nil {
			t.Fatal("the refused open removed the window written in its place")
		}
		if kept := c.secretOf(t, namespace, window.Key); kept == nil || kept.UID != old.UID {
			t.Fatal("the refused open removed or replaced a Secret that was not its window's")
		}
	})

	t.Run("removing an open whose OS image was dropped spares the window that replaced it", func(t *testing.T) {
		namespace := c.namespace(t)
		store := c.process(t, namespace)
		private := window
		private.OSImage = "gs://fleet-images/talos/metal-amd64.raw"
		opened, err := store.Create(ctx, private, storetest.Secrets("a"), admission)
		if err != nil || opened.OSImage != private.OSImage {
			t.Fatalf("open: %+v %v", opened, err)
		}
		cached(t, store, window.Key)
		replacing := window
		replacing.BootSHA256 = httpsboot.SecretSHA256("the replacement's boot secret")
		var replacement *bootv1.BootWindow
		store.api = &deletingAPI{Client: store.api, beforeDelete: func(object client.Object) {
			if _, ok := object.(*bootv1.BootWindow); !ok || replacement != nil {
				return
			}
			if err := c.direct.Delete(ctx, &bootv1.BootWindow{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: window.Key}}); err != nil {
				t.Error(err)
			}
			eventually(t, "the opened window to be gone", func() bool {
				var gone bootv1.BootWindow
				return apierrors.IsNotFound(c.admin.Get(ctx, types.NamespacedName{Namespace: namespace, Name: window.Key}, &gone))
			})
			replacement = c.leftover(t, namespace, replacing)
		}}
		if err := store.Delete(ctx, window.Key, opened.BootSHA256); err != nil {
			t.Fatalf("delete: %v", err)
		}
		if replacement == nil {
			t.Fatal("the store sent no delete for the window it opened")
		}
		if object := c.object(t, namespace, window.Key); object.UID != replacement.UID || object.DeletionTimestamp != nil {
			t.Fatal("removing the opened window removed the window written in its place")
		}
	})
}
