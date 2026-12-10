// Package apistore keeps the boot endpoint's windows in the Kubernetes API
// of the cluster the endpoint runs in (datum-cloud/fleet#506): each window is
// one BootWindow, and its plaintext is one Secret beside it. Both live in one
// namespace kept for them, apart from the endpoint's serving certificate and
// tokens.
//
// Several endpoint processes may share the store. Each reads from its own
// watch-fed cache and writes straight to the API server, and every change to
// a window is a compare-and-swap on the object's resourceVersion, so a
// process that read a stale window loses its write and decides again.
//
// The endpoint does not use this store yet.
package apistore

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/util/resourceversion"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"

	bootv1 "go.datum.net/fleet/internal/api/boot/v1alpha1"
	"go.datum.net/fleet/internal/httpsboot"
)

const (
	// BootSecretAnnotation is set on a window's Secret to the SHA-256 of the
	// window's boot secret. It ties the Secret to one open, so the Secret of
	// an earlier window under the same key is never read as this one's.
	BootSecretAnnotation = "boot.fleet.datumapis.com/boot-secret-sha256"
	// SecretNamePrefix is followed by the window key in the name of a
	// window's Secret.
	SecretNamePrefix = "boot-window-"

	// Keys of a window's Secret. A part that was dropped has no key.
	secretBoot       = "boot"
	secretCapability = "capability"
	secretConfig     = "config"

	// defaultSettle bounds how long a write waits for this process's cache to
	// show it.
	defaultSettle = 2 * time.Second
	// abandonTimeout bounds the removal of a window whose create was refused
	// after the object was written.
	abandonTimeout = 10 * time.Second
	// secretAttempts bounds the retries of a write to a window's Secret that
	// loses to another process.
	secretAttempts = 4
)

// Options configure a Store.
type Options struct {
	// Namespace holds the windows and their Secrets, and nothing else. It is
	// not the namespace of the endpoint's serving certificate and tokens.
	Namespace string
	// Settle bounds how long a write waits for this process's cache to show
	// it; zero is two seconds. A write that is not shown in time has still
	// been made.
	Settle time.Duration
}

// Store is an httpsboot.WindowStore backed by the Kubernetes API.
//
// Reads are served from a cache that informers keep current, so a read costs
// no request. Until Start has loaded that cache every call answers
// httpsboot.ErrStoreNotSynced: a store that knows nothing must not answer
// that a window is gone.
//
// A read may lag another process's write. It never lags this process's own:
// a write returns once the cache shows it.
type Store struct {
	namespace string
	settle    time.Duration
	cache     cache.Cache
	api       client.Client

	windows *watched
	secrets *watched
}

var _ httpsboot.WindowStore = (*Store)(nil)

// Scheme is the scheme a Store's clients use.
func Scheme() (*runtime.Scheme, error) {
	scheme := runtime.NewScheme()
	if err := corev1.AddToScheme(scheme); err != nil {
		return nil, err
	}
	return scheme, bootv1.AddToScheme(scheme)
}

// New returns a store over the cluster config reaches. It reads nothing until
// Start runs.
func New(config *rest.Config, options Options) (*Store, error) {
	if options.Namespace == "" {
		return nil, errors.New("apistore: the window namespace is required")
	}
	if options.Settle == 0 {
		options.Settle = defaultSettle
	}
	scheme, err := Scheme()
	if err != nil {
		return nil, err
	}
	api, err := client.New(config, client.Options{Scheme: scheme})
	if err != nil {
		return nil, err
	}
	informers, err := cache.New(config, cache.Options{Scheme: scheme, DefaultNamespaces: map[string]cache.Config{options.Namespace: {}}})
	if err != nil {
		return nil, err
	}
	store := &Store{namespace: options.Namespace, settle: options.Settle, cache: informers, api: api}
	ctx := context.Background()
	if store.windows, err = watch(ctx, informers, &bootv1.BootWindow{}); err != nil {
		return nil, err
	}
	if store.secrets, err = watch(ctx, informers, &corev1.Secret{}); err != nil {
		return nil, err
	}
	return store, nil
}

// Start runs the store's informers until ctx ends.
func (s *Store) Start(ctx context.Context) error { return s.cache.Start(ctx) }

// Synced reports whether the store has loaded every window and Secret. Until
// it has, every call answers httpsboot.ErrStoreNotSynced.
func (s *Store) Synced() bool { return s.windows.synced() && s.secrets.synced() }

// watched follows one kind's informer: whether it has delivered its first
// list, and the newest resourceVersion it has delivered.
type watched struct {
	registration toolscache.ResourceEventHandlerRegistration

	mu      sync.Mutex
	seen    string
	changed chan struct{}
}

func watch(ctx context.Context, informers cache.Cache, object client.Object) (*watched, error) {
	informer, err := informers.GetInformer(ctx, object)
	if err != nil {
		return nil, err
	}
	w := &watched{changed: make(chan struct{})}
	note := func(object any) {
		if unknown, ok := object.(toolscache.DeletedFinalStateUnknown); ok {
			object = unknown.Obj
		}
		version := ""
		if meta, ok := object.(metav1.Object); ok {
			version = meta.GetResourceVersion()
		}
		w.mu.Lock()
		defer w.mu.Unlock()
		if newer(version, w.seen) {
			w.seen = version
		}
		close(w.changed)
		w.changed = make(chan struct{})
	}
	w.registration, err = informer.AddEventHandler(toolscache.ResourceEventHandlerFuncs{
		AddFunc:    note,
		UpdateFunc: func(_, object any) { note(object) },
		DeleteFunc: note,
	})
	return w, err
}

func (w *watched) synced() bool { return w.registration.HasSynced() }

// await returns once shown answers true, which it is asked again after
// every event the informer delivers, or when ctx or the wait ends. shown is
// called with nothing locked.
func (w *watched) await(ctx context.Context, wait time.Duration, shown func(seen string) bool) {
	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		w.mu.Lock()
		seen, changed := w.seen, w.changed
		w.mu.Unlock()
		if shown(seen) {
			return
		}
		select {
		case <-changed:
		case <-timer.C:
			return
		case <-ctx.Done():
			return
		}
	}
}

// newer reports whether resourceVersion a is later than b. The API server
// hands out resourceVersions of one resource in increasing order. A version
// that cannot be compared is not newer.
func newer(a, b string) bool {
	if b == "" {
		return a != ""
	}
	order, err := resourceversion.CompareResourceVersion(a, b)
	return err == nil && order > 0
}

// shows waits until the cache has delivered version, or everything up to it.
// The informer delivers a resource's events in resourceVersion order, so an
// event at or past version means the write that returned version is in the
// cache.
func (s *Store) shows(ctx context.Context, w *watched, version string) {
	w.await(ctx, s.settle, func(seen string) bool { return !newer(version, seen) })
}

// gone waits until the cache no longer holds the object with this UID. The
// cache may not have shown the object at all yet, so it first waits for the
// version the caller holds: an object that is not there before that has yet
// to arrive, and one that is not there after it has left.
func (s *Store) gone(ctx context.Context, w *watched, object client.Object) {
	s.shows(ctx, w, object.GetResourceVersion())
	uid := object.GetUID()
	current := object.DeepCopyObject().(client.Object)
	w.await(ctx, s.settle, func(string) bool {
		err := s.cache.Get(ctx, client.ObjectKeyFromObject(object), current)
		return err != nil || current.GetUID() != uid
	})
}

func (s *Store) secretName(key string) string { return SecretNamePrefix + key }

func (s *Store) ready() error {
	if !s.Synced() {
		return httpsboot.ErrStoreNotSynced
	}
	return nil
}

// object reads a window's object from the cache. A window that is being
// deleted is gone.
func (s *Store) object(ctx context.Context, key string) (*bootv1.BootWindow, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	var object bootv1.BootWindow
	err := s.cache.Get(ctx, client.ObjectKey{Namespace: s.namespace, Name: key}, &object)
	switch {
	case apierrors.IsNotFound(err) || (err == nil && object.DeletionTimestamp != nil):
		return nil, httpsboot.ErrStoreNotFound
	case err != nil:
		return nil, err
	}
	return &object, nil
}

// secret reads the Secret of the window whose boot secret has the hash
// bootSHA256 from the cache, or nil when the window keeps none: every part
// was dropped, or the Secret under the name belongs to another open.
func (s *Store) secret(ctx context.Context, key, bootSHA256 string) (*corev1.Secret, error) {
	var secret corev1.Secret
	err := s.cache.Get(ctx, client.ObjectKey{Namespace: s.namespace, Name: s.secretName(key)}, &secret)
	switch {
	case apierrors.IsNotFound(err):
		return nil, nil
	case err != nil:
		return nil, err
	case secret.DeletionTimestamp != nil || secret.Annotations[BootSecretAnnotation] != bootSHA256:
		return nil, nil
	}
	return &secret, nil
}

func (s *Store) Get(ctx context.Context, key string) (httpsboot.Window, error) {
	object, err := s.object(ctx, key)
	if err != nil {
		return httpsboot.Window{}, err
	}
	return fromObject(object)
}

func (s *Store) List(ctx context.Context, selector httpsboot.WindowSelector) ([]httpsboot.Window, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	var objects bootv1.BootWindowList
	if err := s.cache.List(ctx, &objects, client.InNamespace(s.namespace)); err != nil {
		return nil, err
	}
	var found []httpsboot.Window
	for i := range objects.Items {
		if objects.Items[i].DeletionTimestamp != nil {
			continue
		}
		window, err := fromObject(&objects.Items[i])
		if err != nil {
			return nil, fmt.Errorf("window %s: %w", objects.Items[i].Name, err)
		}
		if selector.Matches(window) {
			found = append(found, window)
		}
	}
	return found, nil
}

func (s *Store) Secrets(ctx context.Context, key string) (httpsboot.WindowSecrets, error) {
	object, err := s.object(ctx, key)
	if err != nil {
		return httpsboot.WindowSecrets{}, err
	}
	secret, err := s.secret(ctx, key, object.Spec.BootSecretSHA256)
	if err != nil || secret == nil {
		return httpsboot.WindowSecrets{}, err
	}
	kept := httpsboot.WindowSecrets{Boot: string(secret.Data[secretBoot]), Capability: string(secret.Data[secretCapability])}
	if config := secret.Data[secretConfig]; len(config) != 0 {
		kept.Config = config
	}
	return kept, nil
}

// admit refuses a new window that a kept one stands in the way of. counts
// says which of the windows that are live at admission.Now came first: those
// hold their Device, their MACs and a slot against the new one.
func admit(objects []bootv1.BootWindow, opening httpsboot.Window, admission httpsboot.Admission, counts func(*bootv1.BootWindow) bool) error {
	live := 0
	held := false
	for i := range objects {
		object := &objects[i]
		if object.DeletionTimestamp != nil || object.Name == opening.Key || !counts(object) {
			continue
		}
		window, err := fromObject(object)
		if err != nil {
			return fmt.Errorf("window %s: %w", object.Name, err)
		}
		if !window.Live(admission.Now) {
			continue
		}
		live++
		held = held || window.Holds(opening.Device, opening.MACs)
	}
	switch {
	case held:
		return httpsboot.ErrStoreHeld
	case admission.MaxLive > 0 && live >= admission.MaxLive:
		return httpsboot.ErrStoreFull
	}
	return nil
}

// Create writes the window's object, then checks what only the written
// object can settle. The API server keeps one object per key, but it cannot
// keep one live window per Device and per MAC, or bound the live windows:
// those span objects. So a create first writes its object, then reads every
// window from the API server and gives way to each live one that came first.
// The window that gives way deletes its object and answers as if it had
// never been written.
//
// Which came first is read from the objects alone. A window whose status
// records something was admitted earlier. A window with an empty status has
// never been written since its create, so its resourceVersion is the one its
// create returned, and the lower one came first. Of two creates racing for a
// Device, the later one always finds the earlier one's object in its read, so
// exactly one is admitted.
//
// The Secret is written only for an admitted window, so a window that gave
// way, or one left behind by a process that stopped inside Create, has no
// plaintext and serves nothing. Such a leftover holds its key, its Device and
// a slot until its report expiry or until it is closed.
func (s *Store) Create(ctx context.Context, window httpsboot.Window, secrets httpsboot.WindowSecrets, admission httpsboot.Admission) (httpsboot.Window, error) {
	if err := s.ready(); err != nil {
		return httpsboot.Window{}, err
	}
	object, err := toObject(s.namespace, window)
	if err != nil {
		return httpsboot.Window{}, err
	}
	// What the cache already shows is answered without a write.
	var cached bootv1.BootWindowList
	if err := s.cache.List(ctx, &cached, client.InNamespace(s.namespace)); err != nil {
		return httpsboot.Window{}, err
	}
	for i := range cached.Items {
		if cached.Items[i].Name == window.Key {
			return httpsboot.Window{}, httpsboot.ErrStoreExists
		}
	}
	if err := admit(cached.Items, window, admission, func(*bootv1.BootWindow) bool { return true }); err != nil {
		return httpsboot.Window{}, err
	}

	status := object.Status
	object.Status, object.ResourceVersion = bootv1.BootWindowStatus{}, ""
	if err := s.api.Create(ctx, object); err != nil {
		if apierrors.IsAlreadyExists(err) {
			// Another create took the key. The caller reads that window next,
			// so wait until the cache shows it.
			_, _ = s.catchUp(ctx, window.Key)
			return httpsboot.Window{}, httpsboot.ErrStoreExists
		}
		return httpsboot.Window{}, err
	}
	created := object.ResourceVersion
	var current bootv1.BootWindowList
	if err := s.api.List(ctx, &current, client.InNamespace(s.namespace)); err != nil {
		return httpsboot.Window{}, s.abandon(ctx, object, err)
	}
	first := func(other *bootv1.BootWindow) bool {
		return !reflect.DeepEqual(other.Status, bootv1.BootWindowStatus{}) || !newer(other.ResourceVersion, created)
	}
	if err := admit(current.Items, window, admission, first); err != nil {
		return httpsboot.Window{}, s.abandon(ctx, object, err)
	}
	kept, err := s.keep(ctx, object, secrets)
	if err != nil {
		return httpsboot.Window{}, s.abandon(ctx, object, err)
	}
	if settled(status) {
		object.Status = status
		if err := s.api.Status().Update(ctx, object); err != nil {
			return httpsboot.Window{}, s.abandon(ctx, object, err)
		}
	}
	s.shows(ctx, s.windows, object.ResourceVersion)
	s.shows(ctx, s.secrets, kept.ResourceVersion)
	return fromObject(object)
}

// keep writes the Secret of a window that was just admitted. The window
// owns it, so the garbage collector removes a Secret whose window is gone.
// A Secret already under the name is what an earlier window under the key
// left behind, and is replaced.
func (s *Store) keep(ctx context.Context, object *bootv1.BootWindow, secrets httpsboot.WindowSecrets) (*corev1.Secret, error) {
	secret := &corev1.Secret{
		ObjectMeta: metav1.ObjectMeta{
			Namespace:       s.namespace,
			Name:            s.secretName(object.Name),
			Annotations:     map[string]string{BootSecretAnnotation: object.Spec.BootSecretSHA256},
			OwnerReferences: []metav1.OwnerReference{{APIVersion: bootv1.GroupVersion.String(), Kind: "BootWindow", Name: object.Name, UID: object.UID}},
		},
		Type: corev1.SecretTypeOpaque,
		Data: map[string][]byte{},
	}
	for name, value := range map[string][]byte{secretBoot: []byte(secrets.Boot), secretCapability: []byte(secrets.Capability), secretConfig: secrets.Config} {
		if len(value) != 0 {
			secret.Data[name] = value
		}
	}
	err := s.api.Create(ctx, secret)
	if apierrors.IsAlreadyExists(err) {
		if err := s.api.Delete(ctx, secret); err != nil && !apierrors.IsNotFound(err) {
			return nil, err
		}
		err = s.api.Create(ctx, secret)
	}
	return secret, err
}

// abandon removes the object of a create that is refused after the object
// was written, and returns cause. The request may be over by now, so the
// removal does not end with it. When the removal fails the object is left as
// the leftover Create describes, and the error says so.
func (s *Store) abandon(ctx context.Context, object *bootv1.BootWindow, cause error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), abandonTimeout)
	defer cancel()
	secret := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: s.namespace, Name: s.secretName(object.Name)}}
	if err := s.api.Delete(ctx, secret); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("%w; its Secret could not be removed: %v", cause, err)
	}
	if err := s.api.Delete(ctx, object, client.Preconditions{UID: &object.UID}); err != nil && !apierrors.IsNotFound(err) {
		return fmt.Errorf("%w; the window written for it could not be removed and holds its key until it ends: %v", cause, err)
	}
	s.gone(ctx, s.windows, object)
	return cause
}

// catchUp reads a window from the API server and waits until the cache shows
// that state. It reports whether the window exists.
func (s *Store) catchUp(ctx context.Context, key string) (bool, error) {
	var current bootv1.BootWindow
	err := s.api.Get(ctx, client.ObjectKey{Namespace: s.namespace, Name: key}, &current)
	switch {
	case apierrors.IsNotFound(err):
		return false, nil
	case err != nil:
		return false, err
	}
	s.shows(ctx, s.windows, current.ResourceVersion)
	return true, nil
}

// Update writes the window's status through the status subresource, with the
// snapshot's revision as the object's resourceVersion: the API server refuses
// the write unless the object is still the one the snapshot was read from.
// The spec is never written again.
func (s *Store) Update(ctx context.Context, window httpsboot.Window) (httpsboot.Window, error) {
	if err := s.ready(); err != nil {
		return httpsboot.Window{}, err
	}
	if window.Revision == "" {
		// Without a resourceVersion the API server would write over whatever
		// it holds.
		return httpsboot.Window{}, httpsboot.ErrStoreConflict
	}
	object, err := toObject(s.namespace, window)
	if err != nil {
		return httpsboot.Window{}, err
	}
	err = s.api.Status().Update(ctx, object)
	switch {
	case apierrors.IsNotFound(err):
		return httpsboot.Window{}, httpsboot.ErrStoreNotFound
	case apierrors.IsConflict(err):
		// The caller reads the window again and decides again. Its read comes
		// from the cache, so wait until the cache shows what the write lost
		// to; otherwise the caller would lose to the same state again.
		exists, err := s.catchUp(ctx, window.Key)
		switch {
		case err != nil:
			return httpsboot.Window{}, err
		case !exists:
			return httpsboot.Window{}, httpsboot.ErrStoreNotFound
		}
		return httpsboot.Window{}, httpsboot.ErrStoreConflict
	case err != nil:
		return httpsboot.Window{}, err
	}
	s.shows(ctx, s.windows, object.ResourceVersion)
	return fromObject(object)
}

// DropSecrets removes the named parts from the window's Secret, and the
// Secret itself with its last part. It reads the cache first and writes only
// when the cache shows a part to drop, so repeating a drop costs no request.
func (s *Store) DropSecrets(ctx context.Context, key, bootSHA256 string, parts httpsboot.SecretParts) error {
	if err := s.ready(); err != nil {
		return err
	}
	secret, err := s.secret(ctx, key, bootSHA256)
	for attempt := 0; ; attempt++ {
		if err != nil || secret == nil {
			return err
		}
		dropped := false
		for part, name := range map[httpsboot.SecretParts]string{httpsboot.SecretBoot: secretBoot, httpsboot.SecretCapability: secretCapability, httpsboot.SecretConfig: secretConfig} {
			if _, kept := secret.Data[name]; kept && parts&part != 0 {
				delete(secret.Data, name)
				dropped = true
			}
		}
		if !dropped {
			return nil
		}
		// Both writes name the Secret that was read: a Secret written since
		// for another window under the key is not touched.
		if len(secret.Data) == 0 {
			err = s.api.Delete(ctx, secret, client.Preconditions{UID: &secret.UID, ResourceVersion: &secret.ResourceVersion})
			if err == nil {
				s.gone(ctx, s.secrets, secret)
			}
		} else if err = s.api.Update(ctx, secret); err == nil {
			s.shows(ctx, s.secrets, secret.ResourceVersion)
		}
		switch {
		case err == nil || apierrors.IsNotFound(err):
			return nil
		case !apierrors.IsConflict(err) || attempt+1 == secretAttempts:
			return err
		}
		// Another process changed the Secret first: decide again from what
		// the API server holds now.
		secret, err = s.currentSecret(ctx, key, bootSHA256)
	}
}

// currentSecret is secret, read from the API server.
func (s *Store) currentSecret(ctx context.Context, key, bootSHA256 string) (*corev1.Secret, error) {
	var secret corev1.Secret
	err := s.api.Get(ctx, client.ObjectKey{Namespace: s.namespace, Name: s.secretName(key)}, &secret)
	switch {
	case apierrors.IsNotFound(err):
		return nil, nil
	case err != nil:
		return nil, err
	case secret.DeletionTimestamp != nil || secret.Annotations[BootSecretAnnotation] != bootSHA256:
		return nil, nil
	}
	return &secret, nil
}

// Delete removes the window's Secret and then its object, each named by its
// UID, so neither delete reaches what was written since under the same name.
// The Secret goes first: a delete that stops halfway leaves a window without
// plaintext, which the next delete finishes.
func (s *Store) Delete(ctx context.Context, key, bootSHA256 string) error {
	object, err := s.object(ctx, key)
	switch {
	case errors.Is(err, httpsboot.ErrStoreNotFound):
		return nil
	case err != nil:
		return err
	case object.Spec.BootSecretSHA256 != bootSHA256:
		return nil
	}
	secret, err := s.secret(ctx, key, bootSHA256)
	if err != nil {
		return err
	}
	if secret != nil {
		if err := s.api.Delete(ctx, secret, client.Preconditions{UID: &secret.UID}); err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
			return err
		}
	}
	if err := s.api.Delete(ctx, object, client.Preconditions{UID: &object.UID}); err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
		return err
	}
	s.gone(ctx, s.windows, object)
	if secret != nil {
		s.gone(ctx, s.secrets, secret)
	}
	return nil
}
