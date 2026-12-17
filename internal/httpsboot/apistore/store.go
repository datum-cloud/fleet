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
// The cache may be behind the API server, so the store never answers that a
// window or its plaintext is missing from the cache alone: it reads the API
// server first, and answers that it could not answer when that read fails.
// Fresh and FreshList answer from a read that started after a time their
// caller names, for the endpoint to refuse a request on.
//
// The store keeps nothing in the process beyond that cache: a process that
// stops leaves every window open, and the others serve it.
package apistore

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/go-logr/logr"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	toolscache "k8s.io/client-go/tools/cache"
	"k8s.io/client-go/util/flowcontrol"
	"k8s.io/client-go/util/workqueue"
	"sigs.k8s.io/controller-runtime/pkg/cache"
	"sigs.k8s.io/controller-runtime/pkg/client"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"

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

	// defaultReuse is how long one direct read of a Secret answers for it.
	defaultReuse = time.Second
	// defaultFreshPerSecond and defaultFreshBurst bound the reads of every
	// window that an answer of "no" rests on.
	defaultFreshPerSecond = 10
	defaultFreshBurst     = 20
	// defaultProbePerSecond and defaultProbeBurst bound those of them made
	// for a lookup that matches no window this process holds.
	defaultProbePerSecond = 2
	defaultProbeBurst     = 4
	// defaultWorkerPerSecond and defaultWorkerBurst bound those made for a
	// request that presented the evidence bearer token.
	defaultWorkerPerSecond = 10
	defaultWorkerBurst     = 20
	// defaultTimeout bounds one request to the API server.
	defaultTimeout = 3 * time.Second
	// defaultGrace is how long an open may take from writing its window to
	// recording that the window's Secret is written.
	defaultGrace = 30 * time.Second
	// abandonTimeout bounds the removal of a window whose create was refused
	// after the object was written.
	abandonTimeout = 10 * time.Second
	// secretAttempts bounds the retries of a write to a window's Secret that
	// loses to another process.
	secretAttempts = 4
)

// errBehind means the cache is behind what this process knows and the API
// server did not settle it. It says nothing about the window.
var errBehind = errors.New("apistore: the window could not be read from the API server")

// Options configure a Store.
type Options struct {
	// Namespace holds the windows and their Secrets, and nothing else. It is
	// not the namespace of the endpoint's serving certificate and tokens.
	Namespace string
	// Reuse is how long one direct read of a window's Secret answers for
	// it while the cache does not show the Secret; zero is one second. What
	// the store learned from its own writes and reads answers for twice as
	// long while the cache is behind it. Neither is ever how the store comes
	// to answer that a window is missing.
	Reuse time.Duration
	// FreshPerSecond and FreshBurst bound the reads of every window that an
	// answer of "no" to a window's own server rests on: that many a second,
	// and that many at once after a pause. Zero is 10 a second and 20 at
	// once. A lookup that would need a read past the bound fails; it is not
	// answered as missing. A lookup is a window's own when it names the boot
	// secret or the capability of a window this process holds, which nobody
	// else can, or comes from the address a window it matches is pinned to.
	FreshPerSecond float32
	FreshBurst     int
	// ProbePerSecond and ProbeBurst bound, apart from those, the reads made
	// for every other lookup of a caller without the bearer token: an
	// unknown boot secret or capability, and a key or a MAC, which are no
	// secret, from any address but the one the window is pinned to. Zero is
	// 2 a second and 4 at once. Such lookups never draw on FreshPerSecond or
	// WorkerPerSecond.
	ProbePerSecond float32
	ProbeBurst     int
	// WorkerPerSecond and WorkerBurst bound, apart from both, the reads made
	// for a caller that presented the evidence bearer token, which
	// httpsboot.ReadCaller names. Zero is 10 a second and 20 at once.
	WorkerPerSecond float32
	WorkerBurst     int
	// Timeout bounds each request the store makes of the API server, the
	// watches apart; zero is 3 seconds. A request that takes longer fails,
	// and the store answers that it could not answer.
	Timeout        time.Duration
	LoadTimeout    time.Duration
	MaxLoadTimeout time.Duration
	// Grace is how long an open may take from writing its window to
	// recording that the window's Secret is written; zero is 30 seconds. A
	// window older than that which records no written Secret is removed.
	Grace time.Duration
	// Log receives what the store cannot answer a caller with; unset is the
	// process's controller-runtime logger.
	Log logr.Logger
}

// Store is an httpsboot.WindowStore backed by the Kubernetes API.
//
// Reads are served from a cache that informers keep current, so a read the
// cache answers costs no request. Until Start has loaded that cache every
// call answers httpsboot.ErrStoreNotSynced: a store that knows nothing must
// not answer that a window is gone.
//
// A read may be behind another process's write. It is never behind this
// process's own, and waits for nothing to be so: the store keeps the API
// server's answer to each of its writes and reads beside the cache, and
// answers from it until the cache shows that state or a later one.
//
// The cache alone never answers that something is missing. Before a lookup
// answers that there is no such window, the store reads every window from
// the API server, with a read that started after the lookup did: an older
// read may predate another process's open. Callers that arrive together
// share such a read, and Options.FreshPerSecond bounds how often one starts,
// or Options.ProbePerSecond when the lookup matches nothing this process
// holds.
// Before Secrets answers for a window whose Secret the cache does not hold,
// the store reads that Secret. When a read fails, or may not start, the call
// fails: it does not answer that the window is gone.
//
// A window the store does hold may still be in an older state than another
// process wrote. Get and List answer from it. Fresh and FreshList do not:
// the endpoint calls them before it refuses a request because of a window's
// state.
type Store struct {
	namespace string
	grace     time.Duration
	informers cache.Cache
	api       client.Client
	log       logr.Logger

	windows *mirror[*bootv1.BootWindow]
	secrets *mirror[*corev1.Secret]

	// current is the direct read of every window, and secretReads that of
	// one Secret.
	current     *fresh
	secretReads *reads[string, *corev1.Secret]

	// leftovers holds the keys of windows whose open has not finished.
	leftovers workqueue.TypedRateLimitingInterface[string]

	// unreadable holds, by key, the resourceVersion of each window that was
	// last logged as one the store cannot read. An entry goes when its window
	// is deleted or can be read again.
	unreadable sync.Map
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
	if options.Reuse == 0 {
		options.Reuse = defaultReuse
	}
	if options.FreshPerSecond == 0 {
		options.FreshPerSecond = defaultFreshPerSecond
	}
	if options.FreshBurst == 0 {
		options.FreshBurst = defaultFreshBurst
	}
	if options.ProbePerSecond == 0 {
		options.ProbePerSecond = defaultProbePerSecond
	}
	if options.ProbeBurst == 0 {
		options.ProbeBurst = defaultProbeBurst
	}
	if options.WorkerPerSecond == 0 {
		options.WorkerPerSecond = defaultWorkerPerSecond
	}
	if options.WorkerBurst == 0 {
		options.WorkerBurst = defaultWorkerBurst
	}
	if options.Timeout == 0 {
		options.Timeout = defaultTimeout
	}
	if options.LoadTimeout == 0 {
		options.LoadTimeout = defaultLoadTimeout
	}
	if options.MaxLoadTimeout == 0 {
		options.MaxLoadTimeout = defaultMaxLoadTimeout
	}
	if options.Grace == 0 {
		options.Grace = defaultGrace
	}
	if options.Log.GetSink() == nil {
		options.Log = ctrllog.Log.WithName("boot-window-store")
	}
	scheme, err := Scheme()
	if err != nil {
		return nil, err
	}
	// The store reads two kinds, and names them itself. It asks the API
	// server for neither, so a process that starts while the API server is
	// away starts, answers 503 and loads its windows when the server is back.
	mapper := meta.NewDefaultRESTMapper(nil)
	mapper.Add(bootv1.GroupVersion.WithKind("BootWindow"), meta.RESTScopeNamespace)
	mapper.Add(corev1.SchemeGroupVersion.WithKind("Secret"), meta.RESTScopeNamespace)
	// Every request but a watch is bounded, so an API server that does not
	// answer costs a caller the timeout and not the request it is serving.
	// The informers keep the unbounded config, as a watch is one long request,
	// and bound each load of the windows apart.
	bounded := rest.CopyConfig(config)
	bounded.Timeout = options.Timeout
	api, err := client.New(bounded, client.Options{Scheme: scheme, Mapper: mapper})
	if err != nil {
		return nil, err
	}
	informers, err := cache.New(config, cache.Options{Scheme: scheme, Mapper: mapper, DefaultNamespaces: map[string]cache.Config{options.Namespace: {}},
		NewInformer: boundedInformer(options.LoadTimeout, options.MaxLoadTimeout, options.Log)})
	if err != nil {
		return nil, err
	}
	store := &Store{namespace: options.Namespace, grace: options.Grace, informers: informers, api: api, log: options.Log,
		secretReads: newReads[string, *corev1.Secret](options.Reuse),
		leftovers:   workqueue.NewTypedRateLimitingQueue(workqueue.DefaultTypedControllerRateLimiter[string]())}
	store.current = &fresh{load: store.relist, limiter: flowcontrol.NewTokenBucketRateLimiter(options.FreshPerSecond, options.FreshBurst),
		probes: flowcontrol.NewTokenBucketRateLimiter(options.ProbePerSecond, options.ProbeBurst),
		worker: flowcontrol.NewTokenBucketRateLimiter(options.WorkerPerSecond, options.WorkerBurst)}
	ctx := context.Background()
	// What the store learned outlives the read it came from, so a lookup
	// that follows a reused read is still answered.
	trust := 2 * options.Reuse
	if store.windows, err = follow(ctx, informers, &bootv1.BootWindow{}, trust, store.unfinished, store.removed); err != nil {
		return nil, err
	}
	if store.secrets, err = follow[*corev1.Secret](ctx, informers, &corev1.Secret{}, trust, nil, nil); err != nil {
		return nil, err
	}
	return store, nil
}

// Start runs the store's informers, and the removal of windows whose open
// never finished, until ctx ends.
func (s *Store) Start(ctx context.Context) error {
	done := make(chan struct{})
	go func() {
		defer close(done)
		s.reap(ctx)
	}()
	err := s.informers.Start(ctx)
	s.leftovers.ShutDown()
	<-done
	return err
}

// Synced reports whether the store has loaded every window and Secret. Until
// it has, every call answers httpsboot.ErrStoreNotSynced.
func (s *Store) Synced() bool { return s.windows.synced() && s.secrets.synced() }

// WaitForSync returns true once the store has loaded every window and
// Secret, and false if ctx ends first.
func (s *Store) WaitForSync(ctx context.Context) bool {
	return toolscache.WaitForCacheSync(ctx.Done(), s.windows.synced, s.secrets.synced)
}

func (s *Store) secretName(key string) string { return SecretNamePrefix + key }

func (s *Store) ready() error {
	if !s.Synced() {
		return httpsboot.ErrStoreNotSynced
	}
	return nil
}

func (s *Store) key(name string) client.ObjectKey {
	return client.ObjectKey{Namespace: s.namespace, Name: name}
}

// relist reads every window from the API server and keeps what it finds.
func (s *Store) relist(ctx context.Context) error {
	var current bootv1.BootWindowList
	if err := s.api.List(ctx, &current, client.InNamespace(s.namespace)); err != nil {
		return err
	}
	s.absorb(&current)
	return nil
}

func (s *Store) absorb(current *bootv1.BootWindowList) {
	objects := make([]*bootv1.BootWindow, len(current.Items))
	for i := range current.Items {
		objects[i] = &current.Items[i]
	}
	s.windows.absorb(objects, current.ResourceVersion)
}

// refresh reads one window from the API server and keeps what it finds. It
// returns nil when there is none.
func (s *Store) refresh(ctx context.Context, key string) (*bootv1.BootWindow, error) {
	var current bootv1.BootWindow
	err := s.api.Get(ctx, s.key(key), &current)
	switch {
	case apierrors.IsNotFound(err):
		s.windows.lost(key)
		return nil, nil
	case err != nil:
		return nil, err
	}
	s.windows.learn(&current)
	return &current, nil
}

// refreshSecret is refresh for a window's Secret.
func (s *Store) refreshSecret(ctx context.Context, key string) (*corev1.Secret, error) {
	var current corev1.Secret
	err := s.api.Get(ctx, s.key(s.secretName(key)), &current)
	switch {
	case apierrors.IsNotFound(err):
		s.secrets.lost(s.secretName(key))
		return nil, nil
	case err != nil:
		return nil, err
	}
	s.secrets.learn(&current)
	return &current, nil
}

// object returns a window's object from what this process holds. A window
// that is being deleted is gone. Before it answers that there is no window,
// it has the API server confirm what the cache does not hold, with a read
// that started after the call.
func (s *Store) object(ctx context.Context, key string) (*bootv1.BootWindow, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	arrived := time.Now()
	object, state := s.windows.get(key)
	switch {
	case state == miss || state == behind:
		return s.freshObject(ctx, key, arrived)
	case state != have || object.DeletionTimestamp != nil:
		return nil, httpsboot.ErrStoreNotFound
	}
	return object, nil
}

// budgetOf returns the budget a caller that proved who it is draws on, and
// false for a boot-port caller that has not.
func budgetOf(caller httpsboot.ReadCaller) (budget, bool) {
	switch {
	case caller.Worker:
		return forWorker, true
	case caller.Verified:
		return forWindow, true
	}
	return forGuess, false
}

// keyBudget is the budget a read for the window under key draws on. A key
// is no secret, so a boot-port caller that has not presented one draws on
// the window's budget only from the address the window is pinned to.
func (s *Store) keyBudget(ctx context.Context, key string) budget {
	caller := httpsboot.ReadCallerOf(ctx)
	if on, proved := budgetOf(caller); proved {
		return on
	}
	if object, state := s.windows.get(key); state == have && caller.Source.IsValid() && object.Status.Source == caller.Source.String() {
		return forWindow
	}
	return forGuess
}

// selectorBudget is keyBudget for a lookup that matched known. A boot
// secret's or a capability's hash that matches a window names that window as
// only its server can. A MAC or a Device does not, and counts only from the
// address a window it matches is pinned to.
func selectorBudget(ctx context.Context, selector httpsboot.WindowSelector, known []httpsboot.Window) budget {
	caller := httpsboot.ReadCallerOf(ctx)
	if on, proved := budgetOf(caller); proved {
		return on
	}
	unforgeable := selector.BootSHA256 != "" || selector.CapabilitySHA256 != ""
	for _, window := range known {
		if unforgeable || window.PinnedTo(caller.Source) {
			return forWindow
		}
	}
	return forGuess
}

// freshObject returns a window's object as a read of every window that
// started after since showed it, or as this process wrote it later.
func (s *Store) freshObject(ctx context.Context, key string, since time.Time) (*bootv1.BootWindow, error) {
	on := s.keyBudget(ctx, key)
	for range 2 {
		if err := s.current.since(ctx, since, on); err != nil {
			return nil, err
		}
		object, state := s.windows.get(key)
		switch {
		case state == behind:
			// A read after since was made, but so long ago that what it
			// taught this process is no longer trusted: read again.
			since = time.Now()
			continue
		case state != have || object.DeletionTimestamp != nil:
			return nil, httpsboot.ErrStoreNotFound
		}
		return object, nil
	}
	return nil, errBehind
}

// finished reports whether the window's open ran to its end: the window was
// admitted and its Secret written.
func finished(object *bootv1.BootWindow) bool { return object.Status.SecretWritten }

// holds reports whether secret is the Secret of the window whose boot secret
// has the hash bootSHA256, and not what another open left under the name.
func holds(secret *corev1.Secret, bootSHA256 string) bool {
	return secret != nil && secret.DeletionTimestamp == nil && secret.Annotations[BootSecretAnnotation] == bootSHA256
}

func (s *Store) Get(ctx context.Context, key string) (httpsboot.Window, error) {
	object, err := s.object(ctx, key)
	if err != nil {
		return httpsboot.Window{}, err
	}
	return fromObject(object)
}

// Fresh reads every window from the API server, or joins a read that
// started after since, and answers from that. It fails, and does not answer
// that the window is gone, when the read fails or the store has made as
// many as Options.FreshPerSecond allows.
func (s *Store) Fresh(ctx context.Context, key string, since time.Time) (httpsboot.Window, error) {
	if err := s.ready(); err != nil {
		return httpsboot.Window{}, err
	}
	object, err := s.freshObject(ctx, key, since)
	if err != nil {
		return httpsboot.Window{}, err
	}
	return fromObject(object)
}

// matching returns the windows the selector picks from what this process
// holds, whether one of them is still open by this process's clock, and
// whether some window could not be answered because the cache is behind.
// A window the store cannot read is left out and logged once: one object
// that does not convert must not fail every lookup.
func (s *Store) matching(selector httpsboot.WindowSelector) (found []httpsboot.Window, open, unanswered bool) {
	objects, unanswered := s.windows.all()
	now := time.Now()
	for _, object := range objects {
		if object.DeletionTimestamp != nil {
			continue
		}
		window, err := fromObject(object)
		if err != nil {
			if logged, _ := s.unreadable.Swap(object.Name, object.ResourceVersion); logged != object.ResourceVersion {
				s.log.Error(err, "a window cannot be read and is left out of every lookup", "window", object.Name, "resourceVersion", object.ResourceVersion)
			}
			continue
		}
		s.unreadable.Delete(object.Name)
		if selector.Matches(window) {
			found = append(found, window)
			open = open || window.ReportOpen(now)
		}
	}
	return found, open, unanswered
}

// List answers from the cache when it can. A lookup by a hash, a Device or
// a MAC that finds no window still open is one a booting server may be
// waiting on, and the cache may simply not show the window yet, so the API
// server confirms it first, with a read that started after the call.
func (s *Store) List(ctx context.Context, selector httpsboot.WindowSelector) ([]httpsboot.Window, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	arrived := time.Now()
	found, open, unanswered := s.matching(selector)
	if unanswered || (selector != httpsboot.WindowSelector{} && !open) {
		return s.freshList(ctx, selector, arrived)
	}
	return found, nil
}

// FreshList is List from a read of every window that started after since,
// under Fresh's rules.
func (s *Store) FreshList(ctx context.Context, selector httpsboot.WindowSelector, since time.Time) ([]httpsboot.Window, error) {
	if err := s.ready(); err != nil {
		return nil, err
	}
	return s.freshList(ctx, selector, since)
}

func (s *Store) freshList(ctx context.Context, selector httpsboot.WindowSelector, since time.Time) ([]httpsboot.Window, error) {
	known, _, _ := s.matching(selector)
	on := selectorBudget(ctx, selector, known)
	for range 2 {
		if err := s.current.since(ctx, since, on); err != nil {
			return nil, err
		}
		found, _, unanswered := s.matching(selector)
		if !unanswered {
			return found, nil
		}
		// As in freshObject: the read is too old to trust, so read again.
		since = time.Now()
	}
	return nil, errBehind
}

// Secrets answers httpsboot.ErrStoreUnsettled for a window whose open has
// not finished and for one whose Secret is not there: neither is a window
// whose plaintext was dropped. A value that was dropped is a key the Secret
// no longer has, and the Secret itself stays until its window is deleted,
// so a Secret that is missing was never written or was removed by hand.
// Both are checked against the API server before the store says so.
func (s *Store) Secrets(ctx context.Context, key string) (httpsboot.WindowSecrets, error) {
	arrived := time.Now()
	object, err := s.object(ctx, key)
	if err != nil {
		return httpsboot.WindowSecrets{}, err
	}
	if !finished(object) {
		// The open may have finished since the cache last heard of it.
		object, err = s.freshObject(ctx, key, arrived)
		switch {
		case err != nil:
			return httpsboot.WindowSecrets{}, err
		case !finished(object):
			return httpsboot.WindowSecrets{}, httpsboot.ErrStoreUnsettled
		}
	}
	secret, state := s.secrets.get(s.secretName(key))
	if state != have || !holds(secret, object.Spec.BootSecretSHA256) {
		secret, err = s.secretReads.do(ctx, key, func(ctx context.Context) (*corev1.Secret, error) { return s.refreshSecret(ctx, key) })
		switch {
		case err != nil:
			return httpsboot.WindowSecrets{}, err
		case !holds(secret, object.Spec.BootSecretSHA256):
			return httpsboot.WindowSecrets{}, httpsboot.ErrStoreUnsettled
		}
	}
	kept := httpsboot.WindowSecrets{Boot: string(secret.Data[secretBoot]), Capability: string(secret.Data[secretCapability])}
	if config := secret.Data[secretConfig]; len(config) != 0 {
		kept.Config = slices.Clone(config)
	}
	return kept, nil
}

// admit refuses a new window that a kept one stands in the way of. counts
// says which of the windows that are live at admission.Now came first: those
// hold their Device, their MACs and a slot against the new one. It reads
// only what every window's spec and close hold, so a window the store cannot
// otherwise read still holds what it holds.
func admit(objects []*bootv1.BootWindow, opening httpsboot.Window, admission httpsboot.Admission, counts func(*bootv1.BootWindow) bool) error {
	live := 0
	held := false
	for _, object := range objects {
		if object.DeletionTimestamp != nil || object.Name == opening.Key || !counts(object) {
			continue
		}
		if object.Status.Closed || !admission.Now.Before(object.Spec.ReportExpires.Time) {
			continue
		}
		if object.Spec.Purpose != bootv1.PurposeErase || object.Status.Erase == nil {
			live++
		}
		device := object.Spec.DeviceRef.Namespace + "/" + object.Spec.DeviceRef.Name
		held = held || device == opening.Device || slices.ContainsFunc(opening.MACs, func(mac string) bool { return slices.Contains(object.Spec.MACs, mac) })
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
// Which came first is read from the objects alone, and is the order the API
// server committed the creates in. A window with a status was admitted
// earlier: the store writes a status only to end an admitted open and after
// it. A window without a status has the resourceVersion its create returned,
// because nothing else can have written it: the admission policy refuses
// every update of a window that is not its status, from anyone, and the
// status subresource changes nothing else. So of two windows without a
// status the one with the lower resourceVersion was created first. A create
// reads the windows after its own write, so the later of two creates always
// finds the earlier one and gives way, and the earlier one never gives way
// to the later: two creates racing for a Device are never both admitted, and
// never both refused because of each other.
//
// The open ends with one status write that records that the window's Secret
// is written. That write names the resourceVersion the create returned, so
// it fails if anything touched the window in between. Until it lands the
// window serves nothing, and a window that is still without it after the
// grace time was left by an open that never finished: the store removes it,
// naming that same resourceVersion. Exactly one of the two writes lands, so
// an open that was slower than the grace time fails rather than answering
// for a window that is gone.
func (s *Store) Create(ctx context.Context, window httpsboot.Window, secrets httpsboot.WindowSecrets, admission httpsboot.Admission) (httpsboot.Window, error) {
	if err := s.ready(); err != nil {
		return httpsboot.Window{}, err
	}
	object, err := toObject(s.namespace, window)
	if err != nil {
		return httpsboot.Window{}, err
	}
	// What this process already holds is answered without a write. A window
	// that is being deleted is not in the way: the write below is refused
	// while its object is still there.
	arrived := time.Now()
	inTheWay := func() error {
		held, _ := s.windows.all()
		for _, other := range held {
			if other.Name == window.Key && other.DeletionTimestamp == nil {
				return httpsboot.ErrStoreExists
			}
		}
		return admit(held, window, admission, func(*bootv1.BootWindow) bool { return true })
	}
	if inTheWay() != nil {
		// The window in the way may have ended or gone since the cache last
		// heard of it, so the refusal is made from a read that started after
		// this call.
		// Only the worker opens a window.
		on := forWorker
		if !httpsboot.ReadCallerOf(ctx).Worker {
			on = forWindow
		}
		if err := s.current.since(ctx, arrived, on); err != nil {
			return httpsboot.Window{}, err
		}
		if err := inTheWay(); err != nil {
			return httpsboot.Window{}, err
		}
	}

	status := object.Status
	object.Status, object.ResourceVersion = bootv1.BootWindowStatus{}, ""
	if err := s.api.Create(ctx, object); err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return httpsboot.Window{}, err
		}
		// Another create took the key, and the caller reads that window
		// next. If what holds the key is a window on its way out, the caller
		// would find no window, come back here and be refused again, so it
		// is told the store cannot answer yet instead.
		current, err := s.refresh(ctx, window.Key)
		switch {
		case err != nil:
			return httpsboot.Window{}, err
		case current == nil || current.DeletionTimestamp != nil:
			return httpsboot.Window{}, fmt.Errorf("apistore: the window last kept under %s is still being removed", window.Key)
		}
		return httpsboot.Window{}, httpsboot.ErrStoreExists
	}
	s.windows.learn(object.DeepCopy())
	created := object.ResourceVersion
	var current bootv1.BootWindowList
	if err := s.api.List(ctx, &current, client.InNamespace(s.namespace)); err != nil {
		return httpsboot.Window{}, s.abandon(ctx, object, nil, err)
	}
	s.absorb(&current)
	others := make([]*bootv1.BootWindow, len(current.Items))
	for i := range current.Items {
		others[i] = &current.Items[i]
	}
	first := func(other *bootv1.BootWindow) bool {
		return !reflect.DeepEqual(other.Status, bootv1.BootWindowStatus{}) || !newer(other.ResourceVersion, created)
	}
	if err := admit(others, window, admission, first); err != nil {
		return httpsboot.Window{}, s.abandon(ctx, object, nil, err)
	}
	secret, err := s.keep(ctx, object, secrets)
	if err != nil {
		return httpsboot.Window{}, s.abandon(ctx, object, secret, err)
	}
	object.Status = status
	object.Status.SecretWritten = true
	if err := s.api.Status().Update(ctx, object); err != nil {
		if apierrors.IsConflict(err) || apierrors.IsNotFound(err) {
			return httpsboot.Window{}, s.abandon(ctx, object, secret, fmt.Errorf("apistore: the open took longer than it may and its window was removed: %w", err))
		}
		// Any other error may be the lost answer to a write that landed: the
		// window is then open, and removing it would throw away an open that
		// succeeded. What the API server holds says which.
		written, readErr := s.landed(ctx, object, secret)
		switch {
		case readErr != nil:
			// Nothing shows whether the window is open, so it is left as it
			// is. If the write landed, the repeat of the open is answered with
			// this window. If it did not, the window serves nothing and is
			// removed after the grace time.
			return httpsboot.Window{}, fmt.Errorf("apistore: the write that ends the open was not answered, and the window could not be read to see whether it landed: %w", err)
		case written == nil:
			return httpsboot.Window{}, s.abandon(ctx, object, secret, err)
		}
		object = written
	}
	s.windows.learn(object.DeepCopy())
	s.secrets.learn(secret)
	return fromObject(object)
}

// landed reads back the window of a create whose last write was not
// answered. It returns the window when that write landed: the object is
// still this create's, records that its Secret is written, and the Secret is
// the one this create wrote. It returns nil when the write did not land, and
// an error when the API server did not say. The request may be over by now,
// so the read does not end with it.
func (s *Store) landed(ctx context.Context, object *bootv1.BootWindow, secret *corev1.Secret) (*bootv1.BootWindow, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), abandonTimeout)
	defer cancel()
	var current bootv1.BootWindow
	switch err := s.api.Get(ctx, s.key(object.Name), &current); {
	case apierrors.IsNotFound(err):
		return nil, nil
	case err != nil:
		return nil, err
	case current.UID != object.UID || current.DeletionTimestamp != nil || !finished(&current):
		return nil, nil
	}
	var kept corev1.Secret
	switch err := s.api.Get(ctx, client.ObjectKeyFromObject(secret), &kept); {
	case apierrors.IsNotFound(err):
		return nil, nil
	case err != nil:
		return nil, err
	case kept.UID != secret.UID || !holds(&kept, object.Spec.BootSecretSHA256):
		return nil, nil
	}
	return &current, nil
}

// keep writes the Secret of a window that was just admitted. The window
// owns it, so the garbage collector removes a Secret whose window is gone.
// A Secret already under the name is what an earlier window under the key
// left behind, and is replaced, but only while this create's window is
// still the one under the key: otherwise the Secret is a later window's.
// keep returns the Secret only when it wrote it.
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
	if !apierrors.IsAlreadyExists(err) {
		if err != nil {
			return nil, err
		}
		return secret, nil
	}
	var left corev1.Secret
	if err := s.api.Get(ctx, client.ObjectKeyFromObject(secret), &left); err != nil && !apierrors.IsNotFound(err) {
		return nil, err
	} else if err == nil {
		var current bootv1.BootWindow
		if err := s.api.Get(ctx, s.key(object.Name), &current); err != nil {
			return nil, err
		}
		if current.UID != object.UID {
			return nil, errors.New("apistore: the window was replaced while it was being opened")
		}
		if err := s.api.Delete(ctx, &left, client.Preconditions{UID: &left.UID}); err != nil && !apierrors.IsNotFound(err) {
			return nil, err
		}
		s.secrets.deleted(left.Name, left.UID, left.ResourceVersion)
	}
	if err := s.api.Create(ctx, secret); err != nil {
		return nil, err
	}
	return secret, nil
}

// abandon removes the object of a create that is refused after the object
// was written, and the Secret if the create wrote one, and returns cause.
// The request may be over by now, so the removal does not end with it. When
// the removal fails the object is left without a finished open, serves
// nothing, and is removed after the grace time.
func (s *Store) abandon(ctx context.Context, object *bootv1.BootWindow, secret *corev1.Secret, cause error) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), abandonTimeout)
	defer cancel()
	if secret != nil {
		if err := s.api.Delete(ctx, secret, client.Preconditions{UID: &secret.UID}); err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
			return fmt.Errorf("%w; its Secret could not be removed: %v", cause, err)
		}
		s.secrets.deleted(secret.Name, secret.UID, secret.ResourceVersion)
	}
	if err := s.api.Delete(ctx, object, client.Preconditions{UID: &object.UID}); err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
		return fmt.Errorf("%w; the window written for it could not be removed and holds its key until it is: %v", cause, err)
	}
	s.gone(object)
	return cause
}

// gone records that this process deleted a window.
func (s *Store) gone(object *bootv1.BootWindow) {
	s.windows.deleted(object.Name, object.UID, object.ResourceVersion)
}

// removed is told of every window the cache drops.
func (s *Store) removed(object *bootv1.BootWindow) { s.unreadable.Delete(object.Name) }

// unfinished is told of every window the cache adds or updates, and queues
// the ones whose open has not finished.
func (s *Store) unfinished(object *bootv1.BootWindow) {
	if !finished(object) && object.DeletionTimestamp == nil {
		s.leftovers.Add(object.Name)
	}
}

// reap removes the windows whose open never finished, until the queue shuts
// down. A window is looked at when the cache shows it and again when its
// grace time is over, never on a timer of its own.
func (s *Store) reap(ctx context.Context) {
	for {
		key, quit := s.leftovers.Get()
		if quit {
			return
		}
		again, err := s.reapOne(ctx, key)
		switch {
		case err != nil:
			s.log.Error(err, "a window whose open never finished could not be removed", "window", key)
			s.leftovers.AddRateLimited(key)
		case again > 0:
			s.leftovers.Forget(key)
			s.leftovers.AddAfter(key, again)
		default:
			s.leftovers.Forget(key)
		}
		s.leftovers.Done(key)
	}
}

// reapOne removes the window under key if its open never finished, and
// otherwise returns how long until that can be known. The delete names the
// resourceVersion the cache holds, which is the one the window's create
// returned: an open that finishes first changes it and the delete is
// refused, and a delete that lands first fails that open's last write.
func (s *Store) reapOne(ctx context.Context, key string) (time.Duration, error) {
	object, cached := s.windows.inCache(key)
	if !cached || finished(object) || object.DeletionTimestamp != nil {
		return 0, nil
	}
	if left := s.grace - time.Since(object.CreationTimestamp.Time); left > 0 {
		return left, nil
	}
	ctx, cancel := context.WithTimeout(ctx, abandonTimeout)
	defer cancel()
	stub := &bootv1.BootWindow{ObjectMeta: metav1.ObjectMeta{Namespace: s.namespace, Name: key}}
	err := s.api.Delete(ctx, stub, client.Preconditions{UID: &object.UID, ResourceVersion: &object.ResourceVersion})
	switch {
	case apierrors.IsConflict(err):
		// The window was written since: its open finished, or the cache is
		// about to show what did.
		return 0, nil
	case err != nil && !apierrors.IsNotFound(err):
		return 0, err
	}
	s.gone(object)
	s.log.Info("removed a window whose open never finished", "window", key)
	secret, err := s.refreshSecret(ctx, key)
	if err != nil || !holds(secret, object.Spec.BootSecretSHA256) {
		return 0, err
	}
	return 0, s.discard(ctx, secret)
}

// discard deletes a Secret, named by its UID.
func (s *Store) discard(ctx context.Context, secret *corev1.Secret) error {
	stub := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: s.namespace, Name: secret.Name}}
	if err := s.api.Delete(ctx, stub, client.Preconditions{UID: &secret.UID}); err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
		return err
	}
	s.secrets.deleted(secret.Name, secret.UID, secret.ResourceVersion)
	s.secretReads.forget(secret.Name[len(SecretNamePrefix):])
	return nil
}

// Update writes the window's status through the status subresource, with the
// snapshot's revision as the object's resourceVersion: the API server refuses
// the write unless the object is still the one the snapshot was read from.
// The spec is never written again. A window whose open has not finished is
// not written: its first status is the one that ends the open.
func (s *Store) Update(ctx context.Context, window httpsboot.Window) (httpsboot.Window, error) {
	if err := s.ready(); err != nil {
		return httpsboot.Window{}, err
	}
	if window.Revision == "" {
		// Without a resourceVersion the API server would write over whatever
		// it holds.
		return httpsboot.Window{}, httpsboot.ErrStoreConflict
	}
	if strings.HasPrefix(window.Revision, unfinishedRevision) {
		return httpsboot.Window{}, httpsboot.ErrStoreUnsettled
	}
	object, err := toObject(s.namespace, window)
	if err != nil {
		return httpsboot.Window{}, err
	}
	object.Status.SecretWritten = true
	err = s.api.Status().Update(ctx, object)
	switch {
	case apierrors.IsNotFound(err):
		s.windows.lost(window.Key)
		return httpsboot.Window{}, httpsboot.ErrStoreNotFound
	case apierrors.IsConflict(err):
		// The caller reads the window again and decides again, so it must
		// read what this write lost to: otherwise it would lose to the same
		// state again.
		current, err := s.refresh(ctx, window.Key)
		switch {
		case err != nil:
			return httpsboot.Window{}, err
		case current == nil:
			return httpsboot.Window{}, httpsboot.ErrStoreNotFound
		}
		return httpsboot.Window{}, httpsboot.ErrStoreConflict
	case err != nil:
		return httpsboot.Window{}, err
	}
	s.windows.learn(object)
	return fromObject(object)
}

// DropSecrets removes the named values from the window's Secret. The Secret
// itself stays, empty once its last value is dropped, until its window is
// deleted: that is how a dropped value is told from a Secret that was never
// written. It writes only when what this process holds shows a value to
// drop, so repeating a drop costs no request.
func (s *Store) DropSecrets(ctx context.Context, key, bootSHA256 string, parts httpsboot.SecretParts) error {
	if err := s.ready(); err != nil {
		return err
	}
	object, state := s.windows.get(key)
	if state != have || object.DeletionTimestamp != nil || object.Spec.BootSecretSHA256 != bootSHA256 {
		return nil
	}
	secret, state := s.secrets.get(s.secretName(key))
	if state != have || !holds(secret, bootSHA256) {
		// A window whose open has not finished serves nothing, and what this
		// process just learned is gone needs no second look. Otherwise the
		// cache may not show the Secret yet.
		if !finished(object) || state == gone {
			return nil
		}
		var err error
		if secret, err = s.secretReads.do(ctx, key, func(ctx context.Context) (*corev1.Secret, error) { return s.refreshSecret(ctx, key) }); err != nil {
			return err
		}
	}
	for attempt := 0; holds(secret, bootSHA256); attempt++ {
		left := secret.DeepCopy()
		for part, name := range map[httpsboot.SecretParts]string{httpsboot.SecretBoot: secretBoot, httpsboot.SecretCapability: secretCapability, httpsboot.SecretConfig: secretConfig} {
			if parts&part != 0 {
				delete(left.Data, name)
			}
		}
		if len(left.Data) == len(secret.Data) {
			return nil
		}
		// The write names the Secret that was read: a Secret written since
		// for another window under the key is not touched.
		err := s.api.Update(ctx, left)
		switch {
		case err == nil:
			s.secrets.learn(left)
			s.secretReads.forget(key)
			return nil
		case apierrors.IsNotFound(err):
			s.secrets.lost(left.Name)
			return nil
		case !apierrors.IsConflict(err) || attempt+1 == secretAttempts:
			return err
		}
		// Another process changed the Secret first: decide again from what
		// the API server holds now.
		if secret, err = s.refreshSecret(ctx, key); err != nil {
			return err
		}
	}
	return nil
}

// Delete removes the window's Secret and then its object, each named by its
// UID, so neither delete reaches what was written since under the same name.
// The Secret goes first: a delete that stops halfway leaves a window without
// plaintext, which the next delete finishes.
func (s *Store) Delete(ctx context.Context, key, bootSHA256 string) error {
	if err := s.ready(); err != nil {
		return err
	}
	object, state := s.windows.get(key)
	if state != have || object.DeletionTimestamp != nil || object.Spec.BootSecretSHA256 != bootSHA256 {
		return nil
	}
	secret, state := s.secrets.get(s.secretName(key))
	if state != have && state != gone {
		var err error
		if secret, err = s.refreshSecret(ctx, key); err != nil {
			return err
		}
	}
	if holds(secret, bootSHA256) {
		if err := s.discard(ctx, secret); err != nil {
			return err
		}
	}
	stub := &bootv1.BootWindow{ObjectMeta: metav1.ObjectMeta{Namespace: s.namespace, Name: key}}
	if err := s.api.Delete(ctx, stub, client.Preconditions{UID: &object.UID}); err != nil && !apierrors.IsNotFound(err) && !apierrors.IsConflict(err) {
		return err
	}
	s.gone(object)
	return nil
}
