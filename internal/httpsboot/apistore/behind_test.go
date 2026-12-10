package apistore

import (
	"context"
	"errors"
	"net/http"
	"net/netip"
	"sync"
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

// behindTests check what a process answers when its cache is behind the API
// server, when an open stopped partway, and when one object is in the way.
func behindTests(t *testing.T, c *cluster) {
	ctx := context.Background()
	admission := httpsboot.Admission{Now: storetest.Now}
	// The first process opens the window and the second answers everything
	// after it.
	afterTheOpen := func(n int) int { return min(n, 1) }

	t.Run("a process whose cache shows no window serves the install", func(t *testing.T) {
		namespace := c.namespace(t)
		first, second := c.process(t, namespace), c.process(t, namespace)
		holdBack(second.windows)
		holdBack(second.secrets)
		runInstall(t, c, namespace, []*Store{first, second}, afterTheOpen, false)
		if _, cached := second.windows.inCache(httpsboot.WindowKey("deviceinstallation.server-example-install-abcde.7")); cached {
			t.Fatal("the cache that was held back shows the window")
		}
	})

	t.Run("a process whose cache shows the window and not its Secret serves the install", func(t *testing.T) {
		namespace := c.namespace(t)
		first, second := c.process(t, namespace), c.process(t, namespace)
		holdBack(second.secrets)
		runInstall(t, c, namespace, []*Store{first, second}, afterTheOpen, false)
		if _, cached := second.secrets.inCache(SecretNamePrefix + httpsboot.WindowKey("deviceinstallation.server-example-install-abcde.7")); cached {
			t.Fatal("the cache that was held back shows the Secret")
		}
	})

	t.Run("a process is never behind its own writes", func(t *testing.T) {
		store := c.process(t, c.namespace(t))
		holdBack(store.windows)
		holdBack(store.secrets)
		window := storetest.Window("a", "default/one", "aa:aa:aa:aa:aa:01")
		created, err := store.Create(ctx, window, storetest.Secrets("a"), admission)
		if err != nil {
			t.Fatal(err)
		}
		if read, err := store.Get(ctx, window.Key); err != nil || read.Revision != created.Revision {
			t.Fatalf("a window read after its create: %+v %v", read, err)
		}
		if kept, err := store.Secrets(ctx, window.Key); err != nil || kept.Boot != "boot-a" || string(kept.Config) != "config-a" {
			t.Fatalf("a window's secrets after its create: %+v %v", kept, err)
		}
		if found, err := store.List(ctx, httpsboot.WindowSelector{Device: "default/one"}); err != nil || len(found) != 1 {
			t.Fatalf("a window listed after its create: %d %v", len(found), err)
		}
		if _, err := store.Create(ctx, storetest.Window("b", "default/one", "aa:aa:aa:aa:aa:02"), storetest.Secrets("b"), admission); !errors.Is(err, httpsboot.ErrStoreHeld) {
			t.Fatalf("a create for the Device of a window this process just created: %v", err)
		}
		created.Source = netip.MustParseAddr("192.0.2.10")
		stored, err := store.Update(ctx, created)
		if err != nil {
			t.Fatal(err)
		}
		if read, err := store.Get(ctx, window.Key); err != nil || read.Revision != stored.Revision || read.Source != created.Source {
			t.Fatalf("a window read after its update: %+v %v", read, err)
		}
		if _, err := store.Update(ctx, created); !errors.Is(err, httpsboot.ErrStoreConflict) {
			t.Fatalf("an update from the snapshot before this process's own write: %v", err)
		}
		if err := store.DropSecrets(ctx, window.Key, window.BootSHA256, httpsboot.SecretConfig); err != nil {
			t.Fatal(err)
		}
		if kept, err := store.Secrets(ctx, window.Key); err != nil || kept.Config != nil || kept.Boot != "boot-a" {
			t.Fatalf("a window's secrets after its config was dropped: %+v %v", kept, err)
		}
		if err := store.Delete(ctx, window.Key, window.BootSHA256); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Get(ctx, window.Key); !errors.Is(err, httpsboot.ErrStoreNotFound) {
			t.Fatalf("a window read after its delete: %v", err)
		}
		if found, err := store.List(ctx, httpsboot.WindowSelector{}); err != nil || len(found) != 0 {
			t.Fatalf("the windows listed after the delete: %d %v", len(found), err)
		}
		// The key and the Device are free again, at once.
		next := storetest.Window("a", "default/one", "aa:aa:aa:aa:aa:01")
		next.BootSHA256 = httpsboot.SecretSHA256("another boot secret")
		if _, err := store.Create(ctx, next, httpsboot.WindowSecrets{Boot: "another boot secret", Capability: "another capability"}, admission); err != nil {
			t.Fatalf("a create under the key of a window this process just deleted: %v", err)
		}
		if kept, err := store.Secrets(ctx, next.Key); err != nil || kept.Boot != "another boot secret" {
			t.Fatalf("the next window's secrets: %+v %v", kept, err)
		}
	})

	t.Run("a window a create gave way with stays gone when the cache adds it late", func(t *testing.T) {
		namespace := c.namespace(t)
		first, second := c.process(t, namespace), c.process(t, namespace)
		next := holdEach(second.windows)
		if _, err := first.Create(ctx, storetest.Window("a", "default/one", "aa:aa:aa:aa:aa:01"), storetest.Secrets("a"), admission); err != nil {
			t.Fatal(err)
		}
		// The second process has not heard of the first one's window, so its
		// create writes an object, finds the window that came first, and
		// deletes what it wrote.
		lost := storetest.Window("b", "default/one", "aa:aa:aa:aa:aa:02")
		if _, err := second.Create(ctx, lost, storetest.Secrets("b"), admission); !errors.Is(err, httpsboot.ErrStoreHeld) {
			t.Fatalf("a create for a Device another process holds: %v", err)
		}
		only := func(when string) {
			t.Helper()
			if _, err := second.Get(ctx, lost.Key); !errors.Is(err, httpsboot.ErrStoreNotFound) {
				t.Fatalf("%s, the window that gave way is read: %v", when, err)
			}
			found, err := second.List(ctx, httpsboot.WindowSelector{})
			if err != nil || len(found) != 1 || found[0].Key != storetest.Key("a") {
				t.Fatalf("%s, the windows listed are %+v %v", when, found, err)
			}
			// A read of every window is where the store used to forget that
			// it deleted the window.
			if found, err := second.FreshList(ctx, httpsboot.WindowSelector{}, time.Now()); err != nil || len(found) != 1 {
				t.Fatalf("%s, a read of every window lists %d: %v", when, len(found), err)
			}
		}
		only("before the cache has heard of it")
		// The cache now adds the window, and has yet to drop it.
		eventually(t, "the cache to add the window that gave way", func() bool {
			// What the cache itself holds: the store already looks past an
			// object it knows is gone.
			second.windows.mu.Lock()
			_, cached := second.windows.cached[lost.Key]
			second.windows.mu.Unlock()
			if cached {
				return true
			}
			next()
			return false
		})
		only("once the cache adds it")
		// It holds no slot either: a third window has room beside the first.
		if _, err := second.Create(ctx, storetest.Window("c", "default/three", "aa:aa:aa:aa:aa:03"), storetest.Secrets("c"), httpsboot.Admission{Now: storetest.Now, MaxLive: 2}); err != nil {
			t.Fatalf("a create beside one live window where two have room: %v", err)
		}
	})

	t.Run("a lookup the cache misses is confirmed with a read made after it, and fails when that read does", func(t *testing.T) {
		namespace := c.namespace(t)
		first, second := c.process(t, namespace), c.process(t, namespace)
		api := counted(second)
		holdBack(second.windows)
		holdBack(second.secrets)
		// The window is open by the endpoint's clock, which sweeps the
		// plaintext of the ones that are over.
		window := storetest.Window("a", "default/one", "aa:aa:aa:aa:aa:01")
		window.Opened = time.Now()
		window.FetchExpires, window.ReportExpires = window.Opened.Add(15*time.Minute), window.Opened.Add(time.Hour)
		opened, err := first.Create(ctx, window, storetest.Secrets("a"), httpsboot.Admission{Now: window.Opened})
		if err != nil {
			t.Fatal(err)
		}
		// A burst of lookups for a window the cache does not show shares its
		// reads: the lookups that arrive while one is running wait for the
		// next, and no lookup takes a read that started before it arrived.
		before := api.lists.Load()
		var wg sync.WaitGroup
		errs := make([]error, 24)
		for n := range errs {
			wg.Go(func() { _, errs[n] = second.Get(ctx, opened.Key) })
		}
		wg.Wait()
		for _, err := range errs {
			if err != nil {
				t.Fatalf("a lookup the cache missed: %v", err)
			}
		}
		if made := api.lists.Load() - before; made < 1 || made > 4 {
			t.Fatalf("24 lookups at once read every window %d times", made)
		}
		// Each lookup of an unknown key that arrives alone is answered from a
		// read of its own.
		before = api.lists.Load()
		for n := range 3 {
			if _, err := second.Get(ctx, storetest.Key("unknown-"+string(rune('a'+n)))); !errors.Is(err, httpsboot.ErrStoreNotFound) {
				t.Fatalf("an unknown key: %v", err)
			}
			if found, err := second.List(ctx, httpsboot.WindowSelector{BootSHA256: httpsboot.SecretSHA256("unknown-" + string(rune('a'+n)))}); err != nil || len(found) != 0 {
				t.Fatalf("an unknown boot secret: %d %v", len(found), err)
			}
		}
		if made := api.lists.Load() - before; made != 6 {
			t.Fatalf("6 lookups of unknown keys, one after the other, read every window %d times", made)
		}

		// While the API server does not answer, nothing the cache misses is
		// answered as missing.
		image := newInstaller(t)
		e := image.endpoint(t, second)
		unknown := image.request("deviceinstallation.server-example-unknown.1", "default/server-unknown", "02:00:00:00:00:09")
		api.failing.Store(true)
		if _, err := second.Get(ctx, storetest.Key("unknown")); err == nil || errors.Is(err, httpsboot.ErrStoreNotFound) {
			t.Fatalf("an unknown key while the API server does not answer: %v", err)
		}
		if found, err := second.List(ctx, httpsboot.WindowSelector{MAC: "aa:aa:aa:aa:aa:09"}); err == nil {
			t.Fatalf("an unknown MAC while the API server does not answer found %d windows and no error", len(found))
		}
		if kept, err := second.Secrets(ctx, opened.Key); err == nil || errors.Is(err, httpsboot.ErrStoreNotFound) {
			t.Fatalf("the secrets of a window whose Secret the cache does not show, while the API server does not answer: %+v %v", kept, err)
		}
		for what, got := range map[string]int{
			"an unknown boot secret": e.ask(false, http.MethodGet, httpsboot.BootSecretPath(httpsboot.SecretSHA256("guess")), serverSource, nil).Code,
			"an unknown MAC":         e.ask(false, http.MethodGet, httpsboot.NextPath("02:00:00:00:00:09"), serverSource, nil).Code,
			"an unknown report key":  e.ask(false, http.MethodPost, httpsboot.ReportPath(httpsboot.WindowKey(unknown.Operation)), serverSource, []byte(`{}`)).Code,
			"an unknown window":      e.ask(true, http.MethodGet, httpsboot.EvidenceWindowPath(httpsboot.WindowKey(unknown.Operation)), workerSource, nil).Code,
		} {
			if got != http.StatusServiceUnavailable {
				t.Errorf("%s was answered %d while the API server does not answer, want 503", what, got)
			}
		}
		api.failing.Store(false)
		for what, got := range map[string]int{
			"an unknown boot secret": e.ask(false, http.MethodGet, httpsboot.BootSecretPath(httpsboot.SecretSHA256("guess")), serverSource, nil).Code,
			"an unknown MAC":         e.ask(false, http.MethodGet, httpsboot.NextPath("02:00:00:00:00:09"), serverSource, nil).Code,
			"an unknown report key":  e.ask(false, http.MethodPost, httpsboot.ReportPath(httpsboot.WindowKey(unknown.Operation)), serverSource, []byte(`{}`)).Code,
			"an unknown window":      e.ask(true, http.MethodGet, httpsboot.EvidenceWindowPath(httpsboot.WindowKey(unknown.Operation)), workerSource, nil).Code,
		} {
			if got != http.StatusNotFound {
				t.Errorf("%s was answered %d once the API server answers, want 404", what, got)
			}
		}
		if kept, err := second.Secrets(ctx, opened.Key); err != nil || kept.Boot != "boot-a" {
			t.Fatalf("the window's secrets once the API server answers: %+v %v", kept, err)
		}
	})

	t.Run("the repeat of an open that never finished is not answered until a new window opens", func(t *testing.T) {
		namespace := c.namespace(t)
		store := c.processWith(t, c.endpoint, Options{Namespace: namespace, Grace: 3 * time.Second})
		image := newInstaller(t)
		e := image.endpoint(t, store)
		request := image.request("deviceinstallation.server-example-install-abcde.7", "default/server-example", "02:00:00:00:00:01")
		key := httpsboot.WindowKey(request.Operation)
		answer := e.open(request)
		if answer.Code != http.StatusOK {
			t.Fatalf("the open was answered %d %s", answer.Code, answer.Body)
		}
		opened, err := httpsboot.DecodeOpenedWindow(answer.Body)
		if err != nil {
			t.Fatal(err)
		}
		// The same window as an open that stopped after writing the object
		// leaves it: no status and no Secret.
		saved := c.object(t, namespace, key)
		if err := c.direct.Delete(ctx, saved); err != nil {
			t.Fatal(err)
		}
		if err := c.direct.Delete(ctx, c.secretOf(t, namespace, key)); err != nil {
			t.Fatal(err)
		}
		left := &bootv1.BootWindow{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: key}, Spec: saved.Spec}
		if err := c.direct.Create(ctx, left); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the store to see the window that was left", func() bool {
			seen, cached := store.windows.inCache(key)
			return cached && seen.UID == left.UID
		})
		for range 3 {
			if answer := e.open(request); answer.Code != http.StatusServiceUnavailable {
				t.Fatalf("the repeat of an open that never finished was answered %d %s, want 503", answer.Code, answer.Body)
			}
		}
		// The store removes what the open left, and the repeat then opens a
		// window of its own.
		eventually(t, "the window that was left to be removed", func() bool {
			var gone bootv1.BootWindow
			return apierrors.IsNotFound(c.admin.Get(ctx, client.ObjectKeyFromObject(left), &gone))
		})
		answer = e.open(request)
		if answer.Code != http.StatusOK {
			t.Fatalf("the repeat after the leftover was removed was answered %d %s", answer.Code, answer.Body)
		}
		again, err := httpsboot.DecodeOpenedWindow(answer.Body)
		if err != nil || !httpsboot.ValidSecret(again.BootSecret) || again.BootSecret == opened.BootSecret {
			t.Fatalf("the window opened after the leftover: %v", err)
		}

		// A finished window whose Secret is gone is not answered either.
		if err := c.direct.Delete(ctx, c.secretOf(t, namespace, key)); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the store to see the Secret go", func() bool {
			_, cached := store.secrets.inCache(SecretNamePrefix + key)
			return !cached
		})
		if answer := e.open(request); answer.Code != http.StatusServiceUnavailable {
			t.Fatalf("the repeat of an open whose Secret is gone was answered %d %s, want 503", answer.Code, answer.Body)
		}
		if answer := e.ask(false, http.MethodGet, httpsboot.BootSecretPath(again.BootSecret), serverSource, nil); answer.Code != http.StatusServiceUnavailable {
			t.Fatalf("the loader of a window whose Secret is gone was answered %d, want 503", answer.Code)
		}
	})

	t.Run("a window whose open never finished is removed after its grace time", func(t *testing.T) {
		namespace := c.namespace(t)
		store := c.processWith(t, c.endpoint, Options{Namespace: namespace, Grace: 3 * time.Second})
		finishedWindow, err := store.Create(ctx, storetest.Window("a", "default/one", "aa:aa:aa:aa:aa:01"), storetest.Secrets("a"), admission)
		if err != nil {
			t.Fatal(err)
		}
		// One open stopped before it wrote the Secret, the other after.
		bare := c.leftover(t, namespace, storetest.Window("b", "default/two", "aa:aa:aa:aa:aa:02"))
		withSecret := c.leftover(t, namespace, storetest.Window("c", "default/three", "aa:aa:aa:aa:aa:03"))
		secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: SecretNamePrefix + withSecret.Name, Annotations: map[string]string{BootSecretAnnotation: withSecret.Spec.BootSecretSHA256},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: bootv1.GroupVersion.String(), Kind: "BootWindow", Name: withSecret.Name, UID: withSecret.UID}}},
			Data: map[string][]byte{"boot": []byte("boot-c")}}
		if err := c.direct.Create(ctx, secret); err != nil {
			t.Fatal(err)
		}
		// Until then each still holds its Device.
		if _, err := store.Create(ctx, storetest.Window("d", "default/two", "aa:aa:aa:aa:aa:04"), storetest.Secrets("d"), admission); !errors.Is(err, httpsboot.ErrStoreHeld) {
			t.Fatalf("a create for the Device of a window inside its grace time: %v", err)
		}
		eventually(t, "the leftovers to be removed", func() bool {
			var kept bootv1.BootWindowList
			return c.admin.List(ctx, &kept, client.InNamespace(namespace)) == nil && len(kept.Items) == 1 && c.secretOf(t, namespace, withSecret.Name) == nil
		})
		if object := c.object(t, namespace, finishedWindow.Key); object.UID == bare.UID || !object.Status.SecretWritten {
			t.Fatal("the window whose open finished was removed")
		}
		if secret := c.secretOf(t, namespace, finishedWindow.Key); secret == nil {
			t.Fatal("the Secret of the window whose open finished was removed")
		}
		// The Devices are free at once: the process that removed the
		// leftovers does not wait for its cache to say so.
		for name, device := range map[string]string{"d": "default/two", "e": "default/three"} {
			if _, err := store.Create(ctx, storetest.Window(name, device, "aa:aa:aa:aa:bb:"+map[string]string{"d": "04", "e": "05"}[name]), storetest.Secrets(name), admission); err != nil {
				t.Fatalf("a create for %s after its leftover was removed: %v", device, err)
			}
		}
		// A finished open outlives the grace time.
		time.Sleep(3500 * time.Millisecond)
		var kept bootv1.BootWindowList
		if err := c.admin.List(ctx, &kept, client.InNamespace(namespace)); err != nil || len(kept.Items) != 3 {
			t.Fatalf("%d windows are kept after the grace time, want the 3 whose opens finished: %v", len(kept.Items), err)
		}
	})

	t.Run("an open under the key of a window being removed is refused with one write", func(t *testing.T) {
		namespace := c.namespace(t)
		store := c.process(t, namespace)
		api := counted(store)
		image := newInstaller(t)
		e := image.endpoint(t, store)
		request := image.request("deviceinstallation.server-example-install-abcde.7", "default/server-example", "02:00:00:00:00:01")
		key := httpsboot.WindowKey(request.Operation)
		// Something else holds the window's delete open.
		old := storetest.Window("old", "default/other", "aa:aa:aa:aa:aa:01")
		old.Key = key
		leaving, err := toObject(namespace, old)
		if err != nil {
			t.Fatal(err)
		}
		leaving.Status, leaving.Finalizers = bootv1.BootWindowStatus{}, []string{"example.com/hold"}
		if err := c.direct.Create(ctx, leaving); err != nil {
			t.Fatal(err)
		}
		if err := c.direct.Delete(ctx, leaving); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the store to see the window being removed", func() bool {
			seen, cached := store.windows.inCache(key)
			return cached && seen.DeletionTimestamp != nil
		})
		before := api.creates.Load()
		if answer := e.open(request); answer.Code != http.StatusServiceUnavailable {
			t.Fatalf("an open under the key of a window being removed was answered %d %s, want 503", answer.Code, answer.Body)
		}
		if made := api.creates.Load() - before; made != 1 {
			t.Fatalf("the open tried to write its window %d times", made)
		}
		window := storetest.Window("new", "default/one", "aa:aa:aa:aa:aa:02")
		window.Key = key
		if _, err := store.Create(ctx, window, storetest.Secrets("new"), admission); err == nil || errors.Is(err, httpsboot.ErrStoreExists) {
			t.Fatalf("a create under the key of a window being removed: %v", err)
		}
		// It is gone to every reader meanwhile, and the key opens once the
		// delete ends.
		if _, err := store.Get(ctx, key); !errors.Is(err, httpsboot.ErrStoreNotFound) {
			t.Fatalf("a window being removed is read: %v", err)
		}
		if err := c.admin.Patch(ctx, leaving, client.RawPatch(types.MergePatchType, []byte(`{"metadata":{"finalizers":null}}`))); err != nil {
			t.Fatal(err)
		}
		if answer := e.open(request); answer.Code != http.StatusOK {
			t.Fatalf("the open after the delete ended was answered %d %s", answer.Code, answer.Body)
		}
	})

	t.Run("a window the store cannot read does not fail the others", func(t *testing.T) {
		namespace := c.namespace(t)
		store := c.process(t, namespace)
		good, err := store.Create(ctx, storetest.Window("a", "default/one", "aa:aa:aa:aa:aa:01"), storetest.Secrets("a"), admission)
		if err != nil {
			t.Fatal(err)
		}
		// The kind accepts a source the store cannot parse.
		bad := c.leftover(t, namespace, storetest.Window("b", "default/two", "aa:aa:aa:aa:aa:02"))
		bad.Status = bootv1.BootWindowStatus{SecretWritten: true, Source: "not-an-address"}
		if err := c.direct.Status().Update(ctx, bad); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the store to see the window it cannot read", func() bool {
			seen, cached := store.windows.inCache(bad.Name)
			return cached && seen.Status.Source != ""
		})
		for name, selector := range map[string]httpsboot.WindowSelector{"every window": {}, "a Device": {Device: "default/one"}, "a boot secret": {BootSHA256: good.BootSHA256}} {
			if found, err := store.List(ctx, selector); err != nil || len(found) != 1 || found[0].Key != good.Key {
				t.Fatalf("%s beside a window the store cannot read: %d windows %v", name, len(found), err)
			}
		}
		if found, err := store.List(ctx, httpsboot.WindowSelector{Device: "default/two"}); err != nil || len(found) != 0 {
			t.Fatalf("the window the store cannot read was listed: %d %v", len(found), err)
		}
		if _, err := store.Get(ctx, bad.Name); err == nil || errors.Is(err, httpsboot.ErrStoreNotFound) {
			t.Fatalf("the window the store cannot read, by its key: %v", err)
		}
		// It still holds its Device, and no other.
		if _, err := store.Create(ctx, storetest.Window("c", "default/two", "aa:aa:aa:aa:aa:03"), storetest.Secrets("c"), admission); !errors.Is(err, httpsboot.ErrStoreHeld) {
			t.Fatalf("a create for the Device of a window the store cannot read: %v", err)
		}
		if _, err := store.Create(ctx, storetest.Window("d", "default/three", "aa:aa:aa:aa:aa:04"), storetest.Secrets("d"), admission); err != nil {
			t.Fatalf("a create beside a window the store cannot read: %v", err)
		}
	})
}
