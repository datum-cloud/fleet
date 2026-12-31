package apistore

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"math"
	"math/big"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/go-logr/logr"
	admissionregistrationv1 "k8s.io/api/admissionregistration/v1"
	corev1 "k8s.io/api/core/v1"
	rbacv1 "k8s.io/api/rbac/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/rest"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	ctrllog "sigs.k8s.io/controller-runtime/pkg/log"
	"sigs.k8s.io/yaml"

	bootv1 "go.datum.net/fleet/internal/api/boot/v1alpha1"
	"go.datum.net/fleet/internal/envteststart"
	"go.datum.net/fleet/internal/httpsboot"
	"go.datum.net/fleet/internal/httpsboot/storetest"
)

// The username the packaged policy lets write a window.
const endpointUsername = "system:serviceaccount:fleet-boot-https:fleet-boot-https"

var componentRoot = filepath.Join("..", "..", "..", "config", "components", "boot-windows")

// cluster is an API server with the packaged BootWindow CRD and writer
// policy installed.
type cluster struct {
	admin    client.Client
	endpoint *rest.Config
	// direct writes as the endpoint, without a store.
	direct client.Client
	next   atomic.Int32
}

func startCluster(t *testing.T) *cluster {
	t.Helper()
	return startClusterOf(t, filepath.Join(componentRoot, "crd.yaml"))
}

// startClusterOf is startCluster with the BootWindow CRD in this file.
func startClusterOf(t *testing.T, crd string) *cluster {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS required")
	}
	ctrllog.SetLogger(logr.Discard())
	environment := &envtest.Environment{CRDInstallOptions: envtest.CRDInstallOptions{Paths: []string{crd}, ErrorIfPathMissing: true}}
	config, err := envteststart.Start(environment)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = environment.Stop() })
	scheme, err := Scheme()
	if err != nil {
		t.Fatal(err)
	}
	for _, add := range []func(*runtime.Scheme) error{admissionregistrationv1.AddToScheme, rbacv1.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	admin, err := client.New(config, client.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	c := &cluster{admin: admin, endpoint: rest.CopyConfig(config)}
	c.endpoint.Impersonate = rest.ImpersonationConfig{UserName: endpointUsername, Groups: []string{"system:masters"}}
	if c.direct, err = client.New(c.endpoint, client.Options{Scheme: scheme}); err != nil {
		t.Fatal(err)
	}

	// The packaged policy, so every write the store makes is one the
	// endpoint's username is allowed.
	data, err := os.ReadFile(filepath.Join(componentRoot, "policy.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	for _, document := range bytes.Split(data, []byte("\n---\n")) {
		var meta metav1.TypeMeta
		if err := yaml.Unmarshal(document, &meta); err != nil {
			t.Fatal(err)
		}
		var object client.Object = &admissionregistrationv1.ValidatingAdmissionPolicy{}
		if meta.Kind == "ValidatingAdmissionPolicyBinding" {
			object = &admissionregistrationv1.ValidatingAdmissionPolicyBinding{}
		}
		if err := yaml.UnmarshalStrict(document, object); err != nil {
			t.Fatal(err)
		}
		if err := admin.Create(context.Background(), object); err != nil {
			t.Fatal(err)
		}
	}
	probe := c.namespace(t)
	object, err := toObject(probe, storetest.Window("probe", "default/probe", "aa:aa:aa:aa:aa:01"))
	if err != nil {
		t.Fatal(err)
	}
	eventually(t, "the writer policy to engage", func() bool {
		return apierrors.IsForbidden(admin.Create(context.Background(), object.DeepCopy(), client.DryRunAll))
	})
	return c
}

func eventually(t *testing.T, what string, done func() bool) {
	t.Helper()
	deadline := time.Now().Add(20 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// earlierWindow is the owner of a Secret that a window which is gone left
// under key: the packaged policy admits no Secret without its window.
func earlierWindow(key string) []metav1.OwnerReference {
	return []metav1.OwnerReference{{APIVersion: bootv1.GroupVersion.String(), Kind: "BootWindow", Name: key, UID: "00000000-0000-4000-8000-000000000001"}}
}

// namespace creates the namespace of one test's windows, under the packaged
// policy for the Secrets of a window namespace.
func (c *cluster) namespace(t *testing.T) string {
	t.Helper()
	name := fmt.Sprintf("boot-windows-%d", c.next.Add(1))
	if err := c.admin.Create(context.Background(), &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"boot.fleet.datumapis.com/window-store": "true"}}}); err != nil {
		t.Fatal(err)
	}
	return name
}

// process is one endpoint process's store over namespace: its own cache and
// its own clients, loaded before it is returned.
func (c *cluster) process(t *testing.T, namespace string) *Store {
	t.Helper()
	return c.processAs(t, c.endpoint, namespace)
}

// processAs is process with the access config has.
func (c *cluster) processAs(t *testing.T, config *rest.Config, namespace string) *Store {
	t.Helper()
	return c.processWith(t, config, Options{Namespace: namespace})
}

// processWith is process with the access config has and the options given.
func (c *cluster) processWith(t *testing.T, config *rest.Config, options Options) *Store {
	t.Helper()
	if options.FreshBurst == 0 {
		// A test looks up more windows that are not there than an endpoint
		// is asked for, so only the tests of the bound keep it.
		options.FreshPerSecond, options.FreshBurst = 10000, 10000
	}
	if options.ProbeBurst == 0 {
		options.ProbePerSecond, options.ProbeBurst = 10000, 10000
	}
	if options.WorkerBurst == 0 {
		options.WorkerPerSecond, options.WorkerBurst = 10000, 10000
	}
	store, err := New(config, options)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() { stopped <- store.Start(ctx) }()
	t.Cleanup(func() {
		cancel()
		if err := <-stopped; err != nil {
			t.Errorf("the store's cache stopped with %v", err)
		}
	})
	eventually(t, "the store to load its state", store.Synced)
	return store
}

func (c *cluster) store(t *testing.T) httpsboot.WindowStore { return c.process(t, c.namespace(t)) }

func (c *cluster) object(t *testing.T, namespace, key string) *bootv1.BootWindow {
	t.Helper()
	var object bootv1.BootWindow
	if err := c.admin.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: key}, &object); err != nil {
		t.Fatal(err)
	}
	return &object
}

// holdBack keeps a mirror's cache where it is: what the informer delivers
// from now on waits until release is called. It is how a test makes one
// process's cache lag.
func holdBack[T client.Object](m *mirror[T]) (release func()) {
	var mu sync.Mutex
	var pending []func()
	released := false
	m.mu.Lock()
	m.hold = func(apply func()) {
		mu.Lock()
		if !released {
			pending = append(pending, apply)
			mu.Unlock()
			return
		}
		mu.Unlock()
		apply()
	}
	m.mu.Unlock()
	return func() {
		mu.Lock()
		released = true
		waiting := pending
		pending = nil
		mu.Unlock()
		for _, apply := range waiting {
			apply()
		}
	}
}

// holdEach keeps a mirror's cache where it is, as holdBack does, and returns
// a function that applies the oldest event held, if there is one. It is how
// a test stops a process's cache between two events.
func holdEach[T client.Object](m *mirror[T]) (next func() bool) {
	var mu sync.Mutex
	var pending []func()
	m.mu.Lock()
	m.hold = func(apply func()) {
		mu.Lock()
		pending = append(pending, apply)
		mu.Unlock()
	}
	m.mu.Unlock()
	return func() bool {
		mu.Lock()
		if len(pending) == 0 {
			mu.Unlock()
			return false
		}
		apply := pending[0]
		pending = pending[1:]
		mu.Unlock()
		apply()
		return true
	}
}

// countedAPI counts a store's requests to the API server, and fails its
// reads while failing is set.
type countedAPI struct {
	client.Client
	gets, lists, creates atomic.Int64
	failing              atomic.Bool
}

var errNoAnswer = errors.New("synthetic: the API server did not answer")

func (c *countedAPI) Get(ctx context.Context, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
	c.gets.Add(1)
	if c.failing.Load() {
		return errNoAnswer
	}
	return c.Client.Get(ctx, key, object, options...)
}

func (c *countedAPI) List(ctx context.Context, list client.ObjectList, options ...client.ListOption) error {
	c.lists.Add(1)
	if c.failing.Load() {
		return errNoAnswer
	}
	return c.Client.List(ctx, list, options...)
}

func (c *countedAPI) Create(ctx context.Context, object client.Object, options ...client.CreateOption) error {
	c.creates.Add(1)
	return c.Client.Create(ctx, object, options...)
}

// counted makes a store's requests countable. It is called before the
// store's first request.
func counted(store *Store) *countedAPI {
	api := &countedAPI{Client: store.api}
	store.api = api
	return api
}

// leftover writes a window as an open that stopped partway leaves it: the
// object, with no status and no Secret.
func (c *cluster) leftover(t *testing.T, namespace string, window httpsboot.Window) *bootv1.BootWindow {
	t.Helper()
	object, err := toObject(namespace, window)
	if err != nil {
		t.Fatal(err)
	}
	object.Status = bootv1.BootWindowStatus{}
	if err := c.direct.Create(context.Background(), object); err != nil {
		t.Fatal(err)
	}
	return object
}

func (c *cluster) secretOf(t *testing.T, namespace, key string) *corev1.Secret {
	t.Helper()
	var secret corev1.Secret
	err := c.admin.Get(context.Background(), client.ObjectKey{Namespace: namespace, Name: SecretNamePrefix + key}, &secret)
	if apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return &secret
}

func TestStoreAgainstAPIServer(t *testing.T) {
	c := startCluster(t)
	ctx := context.Background()
	admission := httpsboot.Admission{Now: storetest.Now}

	t.Run("the store passes the suite every store runs", func(t *testing.T) {
		storetest.Run(t, c.store, storetest.Options{RaceRounds: 5, Racers: 16})
	})

	t.Run("a script goes to one window", func(t *testing.T) { scriptGoesToOneWindow(t, c.store(t)) })

	t.Run("the API server refuses an erase that did not finish its check", func(t *testing.T) {
		namespace := c.namespace(t)
		store := c.process(t, namespace)
		const size = 1<<42 + 4096
		samples := httpsboot.CanarySampleBytes(size, 64)
		canary := httpsboot.ErasedDisk{Serial: "SERIAL-EXAMPLE-4", SizeBytes: size, Method: httpsboot.EraseBlockErase, Verify: httpsboot.EraseVerifyCanary, Samples: 64,
			WrittenBytes: size, VerifiedBytes: samples}
		authorized, last := storetest.Now.Add(time.Minute), storetest.Now.Add(2*time.Minute)
		for index, test := range []struct {
			name   string
			change func(*httpsboot.ErasedDisk)
			stored bool
		}{
			{"a Canary block erase with every sample read", func(*httpsboot.ErasedDisk) {}, true},
			{"a Canary disk read back as if in full", func(d *httpsboot.ErasedDisk) { d.VerifiedBytes = size }, false},
			{"a Canary disk with a sample unread", func(d *httpsboot.ErasedDisk) { d.VerifiedBytes = samples - 1 }, false},
			{"a Canary overwrite", func(d *httpsboot.ErasedDisk) { d.Method = httpsboot.EraseOverwrite }, false},
			{"a Canary check with no samples", func(d *httpsboot.ErasedDisk) { d.Samples, d.VerifiedBytes = 0, size }, false},
			{"samples of a full check", func(d *httpsboot.ErasedDisk) { d.Verify, d.VerifiedBytes = httpsboot.EraseVerifyFull, size }, false},
		} {
			key := fmt.Sprintf("canary-%d", index)
			window := storetest.Window(key, fmt.Sprintf("default/erase-%d", index), fmt.Sprintf("aa:aa:aa:aa:ab:%02x", index))
			window.Kind, window.Erase = httpsboot.WindowKindErase, &httpsboot.EraseStatus{}
			created, err := store.Create(ctx, window, storetest.Secrets(key), admission)
			if err != nil {
				t.Fatal(err)
			}
			disk := canary
			test.change(&disk)
			*created.Erase = httpsboot.EraseStatus{Run: "0011223344556677", State: httpsboot.EraseDone, Disks: []httpsboot.ErasedDisk{disk}, AuthorizedAt: &authorized, LastStatusAt: &last}
			if _, err := store.Update(ctx, created); (err == nil) != test.stored {
				t.Errorf("%s: stored = %v, %v", test.name, err == nil, err)
			}
		}
	})

	t.Run("a process that does not know the boot entries can close their window", func(t *testing.T) { olderProcessClosesTheWindow(t, c) })
	t.Run("a process that does not know the unplanned disk can close its window", func(t *testing.T) { olderProcessClosesTheRefusedWindow(t, c) })

	t.Run("a store that has not loaded its state says so", func(t *testing.T) {
		store, err := New(c.endpoint, Options{Namespace: c.namespace(t)})
		if err != nil {
			t.Fatal(err)
		}
		if store.Synced() {
			t.Fatal("a store that never started says it has loaded its state")
		}
		storetest.Unsynced(t, store)
	})

	t.Run("a window is one object and one Secret in the window namespace", func(t *testing.T) {
		namespace := c.namespace(t)
		store := c.process(t, namespace)
		window := storetest.Window("a", "provider-example/server-example-001", "aa:aa:aa:aa:aa:01", "aa:aa:aa:aa:aa:02")
		window.ReportPhase = httpsboot.ReportPhasePending
		window.Request = sha256.Sum256([]byte("request"))
		created, err := store.Create(ctx, window, storetest.Secrets("a"), admission)
		if err != nil {
			t.Fatal(err)
		}
		object := c.object(t, namespace, window.Key)
		want := bootv1.BootWindowSpec{
			Purpose:   bootv1.PurposeInstall,
			DeviceRef: bootv1.DeviceReference{APIGroup: "fleet.datumapis.com", Kind: "Device", Namespace: "provider-example", Name: "server-example-001"},
			Operation: "a", Fence: 1, MACs: []string{"aa:aa:aa:aa:aa:01", "aa:aa:aa:aa:aa:02"}, LoaderDigest: window.LoaderDigest, ImageDigest: window.ImageDigest,
			BootRootSHA256: window.RootSHA256, BootAddress: window.BootAddress.String(),
			OpenedAt: metav1.NewTime(window.Opened), FetchExpires: metav1.NewTime(window.FetchExpires), ReportExpires: metav1.NewTime(window.ReportExpires),
			RequireDiskBoot: true, RequestDigest: "sha256:" + hex.EncodeToString(window.Request[:]),
			BootSecretSHA256: window.BootSHA256, CapabilitySHA256: window.CapabilitySHA256, ReportTokenSHA256: window.TokenSHA256,
		}
		for _, at := range []*metav1.Time{&object.Spec.OpenedAt, &object.Spec.FetchExpires, &object.Spec.ReportExpires, &want.OpenedAt, &want.FetchExpires, &want.ReportExpires} {
			*at = metav1.NewTime(at.UTC())
		}
		if !reflect.DeepEqual(object.Spec, want) {
			t.Fatalf("the stored spec:\n got %+v\nwant %+v", object.Spec, want)
		}
		// The open ends with one status write, which records that the Secret
		// is written and nothing a reader could not tell from the spec.
		if !reflect.DeepEqual(object.Status, bootv1.BootWindowStatus{SecretWritten: true, ReportPhase: bootv1.ReportPhaseAwaitingDiskBoot}) || object.ResourceVersion != created.Revision {
			t.Fatalf("an open wrote the status %+v", object.Status)
		}
		if created.ReportPhase != httpsboot.ReportPhasePending {
			t.Fatalf("a window that requires a disk boot and has no phase reads as %q", created.ReportPhase)
		}

		secret := c.secretOf(t, namespace, window.Key)
		if secret == nil || secret.Namespace != namespace || secret.Type != corev1.SecretTypeOpaque {
			t.Fatalf("the window's Secret: %+v", secret)
		}
		if got := secret.Annotations[BootSecretAnnotation]; got != window.BootSHA256 {
			t.Fatalf("the Secret names boot secret hash %q", got)
		}
		if owners := secret.OwnerReferences; len(owners) != 1 || owners[0].UID != object.UID || owners[0].Kind != "BootWindow" || owners[0].Name != window.Key || owners[0].APIVersion != "boot.fleet.datumapis.com/v1alpha1" {
			t.Fatalf("the Secret is not owned by its window: %+v", owners)
		}
		if !reflect.DeepEqual(secret.Data, map[string][]byte{"boot": []byte("boot-a"), "capability": []byte("capability-a"), "config": []byte("config-a")}) {
			t.Fatalf("the Secret holds keys %v", reflect.ValueOf(secret.Data).MapKeys())
		}
		raw, err := json.Marshal(object)
		if err != nil {
			t.Fatal(err)
		}
		for _, plaintext := range []string{"boot-a", "capability-a", "config-a"} {
			if bytes.Contains(raw, []byte(plaintext)) {
				t.Fatalf("the window object holds the plaintext %q", plaintext)
			}
		}

		// An update writes the status and never the spec, even when the
		// snapshot's own fields were changed.
		created.Device, created.Fence, created.Source = "provider-example/server-example-002", 99, netip.MustParseAddr("192.0.2.10")
		stored, err := store.Update(ctx, created)
		if err != nil {
			t.Fatal(err)
		}
		object = c.object(t, namespace, window.Key)
		if object.Spec.DeviceRef.Name != "server-example-001" || object.Spec.Fence != 1 || object.Generation != 1 {
			t.Fatalf("an update changed the spec: %+v generation %d", object.Spec, object.Generation)
		}
		if object.Status.Source != "192.0.2.10" || object.Status.ReportPhase != bootv1.ReportPhaseAwaitingDiskBoot {
			t.Fatalf("the stored status: %+v", object.Status)
		}
		if stored.Device != window.Device || stored.Fence != 1 {
			t.Fatalf("the stored snapshot repeats what the caller changed in the spec: %+v", stored)
		}

		// A counter past what the kind holds stops there and the write is
		// accepted.
		stored.Rejected, stored.Duplicates = httpsboot.MaxRejectedReports+4, math.MaxInt32+7
		if stored, err = store.Update(ctx, stored); err != nil {
			t.Fatalf("a counter past its limit failed the write: %v", err)
		}
		if stored.Rejected != bootv1.MaxRejectedReports || stored.Duplicates != math.MaxInt32 {
			t.Fatalf("the counters were stored as %d rejected and %d duplicates", stored.Rejected, stored.Duplicates)
		}

		// A snapshot without a revision never writes.
		stored.Revision = ""
		if _, err := store.Update(ctx, stored); !errors.Is(err, httpsboot.ErrStoreConflict) {
			t.Fatalf("an update without a revision: %v", err)
		}

		// Dropping what is already dropped writes nothing.
		parts := httpsboot.SecretBoot | httpsboot.SecretConfig
		if err := store.DropSecrets(ctx, window.Key, window.BootSHA256, parts); err != nil {
			t.Fatal(err)
		}
		dropped := c.secretOf(t, namespace, window.Key)
		if !reflect.DeepEqual(dropped.Data, map[string][]byte{"capability": []byte("capability-a")}) {
			t.Fatalf("after the boot secret and the config were dropped the Secret holds %v", reflect.ValueOf(dropped.Data).MapKeys())
		}
		for range 3 {
			if err := store.DropSecrets(ctx, window.Key, window.BootSHA256, parts); err != nil {
				t.Fatal(err)
			}
		}
		if again := c.secretOf(t, namespace, window.Key); again.ResourceVersion != dropped.ResourceVersion {
			t.Fatal("a repeated drop wrote the Secret again")
		}
		// The Secret outlives its last value, empty: that is how a dropped
		// value is told from a Secret that was never written.
		if err := store.DropSecrets(ctx, window.Key, window.BootSHA256, httpsboot.SecretAll); err != nil {
			t.Fatal(err)
		}
		left := c.secretOf(t, namespace, window.Key)
		if left == nil || len(left.Data) != 0 {
			t.Fatalf("a window with no plaintext left keeps the Secret %+v", left)
		}
		if err := store.DropSecrets(ctx, window.Key, window.BootSHA256, httpsboot.SecretAll); err != nil {
			t.Fatal(err)
		}
		if again := c.secretOf(t, namespace, window.Key); again == nil || again.ResourceVersion != left.ResourceVersion {
			t.Fatal("a repeated drop of everything wrote the Secret again")
		}
		if kept, err := store.Secrets(ctx, window.Key); err != nil || kept.Boot != "" || kept.Capability != "" || kept.Config != nil {
			t.Fatalf("a window whose plaintext was dropped: %+v %v", kept, err)
		}
		if err := store.Delete(ctx, window.Key, window.BootSHA256); err != nil {
			t.Fatal(err)
		}
		if left := c.secretOf(t, namespace, window.Key); left != nil {
			t.Fatal("a deleted window keeps its Secret")
		}
		var gone bootv1.BootWindow
		if err := c.admin.Get(ctx, client.ObjectKey{Namespace: namespace, Name: window.Key}, &gone); !apierrors.IsNotFound(err) {
			t.Fatalf("a deleted window's object: %v", err)
		}
	})

	t.Run("a Secret another open left under the name is not this window's", func(t *testing.T) {
		namespace := c.namespace(t)
		store := c.process(t, namespace)
		window := storetest.Window("a", "default/one", "aa:aa:aa:aa:aa:01")
		leftover := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: SecretNamePrefix + window.Key, Annotations: map[string]string{BootSecretAnnotation: httpsboot.SecretSHA256("an older boot secret")}, OwnerReferences: earlierWindow(window.Key)},
			Data: map[string][]byte{"boot": []byte("an older boot secret")}}
		if err := c.direct.Create(ctx, leftover); err != nil {
			t.Fatal(err)
		}
		if _, err := store.Create(ctx, window, storetest.Secrets("a"), admission); err != nil {
			t.Fatal(err)
		}
		if kept, err := store.Secrets(ctx, window.Key); err != nil || kept.Boot != "boot-a" {
			t.Fatalf("a new window reads the plaintext an older open left: %+v %v", kept, err)
		}

		// A window whose open finished and whose Secret is missing, or is
		// another open's, is not a window whose plaintext was dropped: the
		// store says it cannot answer, and never hands out empty values.
		orphan := c.leftover(t, namespace, storetest.Window("b", "default/two", "aa:aa:aa:aa:aa:02"))
		orphan.Status.SecretWritten = true
		if err := c.direct.Status().Update(ctx, orphan); err != nil {
			t.Fatal(err)
		}
		if kept, err := store.Secrets(ctx, orphan.Name); !errors.Is(err, httpsboot.ErrStoreUnsettled) {
			t.Fatalf("a window without a Secret: %+v %v", kept, err)
		}
		foreign := &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: SecretNamePrefix + orphan.Name, Annotations: map[string]string{BootSecretAnnotation: httpsboot.SecretSHA256("another open")}, OwnerReferences: earlierWindow(orphan.Name)},
			Data: map[string][]byte{"boot": []byte("another open")}}
		if err := c.direct.Create(ctx, foreign); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the store to see the Secret", func() bool {
			_, seen := store.secrets.inCache(foreign.Name)
			return seen
		})
		if kept, err := store.Secrets(ctx, orphan.Name); !errors.Is(err, httpsboot.ErrStoreUnsettled) {
			t.Fatalf("a window read another open's Secret: %+v %v", kept, err)
		}
		// A drop and a delete for the window leave that Secret alone.
		if err := store.DropSecrets(ctx, orphan.Name, orphan.Spec.BootSecretSHA256, httpsboot.SecretAll); err != nil {
			t.Fatal(err)
		}
		if err := store.Delete(ctx, orphan.Name, orphan.Spec.BootSecretSHA256); err != nil {
			t.Fatal(err)
		}
		if left := c.secretOf(t, namespace, orphan.Name); left == nil || string(left.Data["boot"]) != "another open" {
			t.Fatal("a drop or a delete reached another open's Secret")
		}
	})

	// Two stores over one namespace are two endpoint processes.
	t.Run("two processes share the windows", func(t *testing.T) {
		namespace := c.namespace(t)
		first, second := c.process(t, namespace), c.process(t, namespace)
		opened, err := first.Create(ctx, storetest.Window("a", "default/one", "aa:aa:aa:aa:aa:01"), storetest.Secrets("a"), admission)
		if err != nil {
			t.Fatal(err)
		}
		// The other process answers at once, whether or not its cache shows
		// the window yet.
		if kept, err := second.Secrets(ctx, opened.Key); err != nil || kept.Boot != "boot-a" {
			t.Fatalf("the other process reads the secrets %+v %v", kept, err)
		}
		seen, err := second.Get(ctx, opened.Key)
		if err != nil || seen.Revision != opened.Revision {
			t.Fatalf("the other process reads %+v %v", seen, err)
		}
		// The other process writes first. This one's snapshot is stale: its
		// write is refused, and the read it makes next already shows what it
		// lost to, so it does not lose to the same state twice.
		seen.Source = netip.MustParseAddr("192.0.2.2")
		won, err := second.Update(ctx, seen)
		if err != nil {
			t.Fatal(err)
		}
		opened.Source = netip.MustParseAddr("192.0.2.1")
		if _, err := first.Update(ctx, opened); !errors.Is(err, httpsboot.ErrStoreConflict) {
			t.Fatalf("a write from a stale snapshot: %v", err)
		}
		if current, err := first.Get(ctx, opened.Key); err != nil || current.Revision != won.Revision || current.Source != seen.Source {
			t.Fatalf("after a lost write the process reads %+v %v, want revision %s", current, err, won.Revision)
		}
		// The window is deleted by the other process: a write from a
		// snapshot of it says the window is gone.
		if err := second.Delete(ctx, won.Key, won.BootSHA256); err != nil {
			t.Fatal(err)
		}
		if _, err := first.Update(ctx, won); !errors.Is(err, httpsboot.ErrStoreNotFound) {
			t.Fatalf("a write to a window another process deleted: %v", err)
		}
	})

	t.Run("two processes that open for one Device at once admit one", func(t *testing.T) {
		namespace := c.namespace(t)
		stores := []*Store{c.process(t, namespace), c.process(t, namespace)}
		for round := range 10 {
			device := fmt.Sprintf("default/device-%d", round)
			errs := make([]error, len(stores))
			var wg sync.WaitGroup
			start := make(chan struct{})
			for n, store := range stores {
				wg.Go(func() {
					<-start
					name := fmt.Sprintf("held-%d-%d", round, n)
					_, errs[n] = store.Create(ctx, storetest.Window(name, device, fmt.Sprintf("aa:aa:aa:%02x:00:%02x", round, n)), storetest.Secrets(name), admission)
				})
			}
			close(start)
			wg.Wait()
			won := 0
			for _, err := range errs {
				switch {
				case err == nil:
					won++
				case !errors.Is(err, httpsboot.ErrStoreHeld):
					t.Fatalf("round %d: %v", round, err)
				}
			}
			var kept bootv1.BootWindowList
			if err := c.admin.List(ctx, &kept, client.InNamespace(namespace)); err != nil {
				t.Fatal(err)
			}
			holders := 0
			for _, object := range kept.Items {
				if object.Spec.DeviceRef.Name == fmt.Sprintf("device-%d", round) {
					holders++
					if c.secretOf(t, namespace, object.Name) == nil {
						t.Fatalf("round %d: the admitted window has no Secret", round)
					}
				}
			}
			if won != 1 || holders != 1 {
				t.Fatalf("round %d: %d creates were admitted and %d windows hold the Device", round, won, holders)
			}
		}
		var secrets corev1.SecretList
		if err := c.admin.List(ctx, &secrets, client.InNamespace(namespace)); err != nil {
			t.Fatal(err)
		}
		if len(secrets.Items) != 10 {
			t.Fatalf("%d Secrets are kept for 10 admitted windows: a create that gave way left one", len(secrets.Items))
		}
	})

	t.Run("two processes that open at the room limit at once admit one", func(t *testing.T) {
		namespace := c.namespace(t)
		stores := []*Store{c.process(t, namespace), c.process(t, namespace)}
		for round := range 10 {
			limit := httpsboot.Admission{Now: storetest.Now, MaxLive: round + 1}
			errs := make([]error, len(stores))
			var wg sync.WaitGroup
			start := make(chan struct{})
			for n, store := range stores {
				wg.Go(func() {
					<-start
					name := fmt.Sprintf("room-%d-%d", round, n)
					_, errs[n] = store.Create(ctx, storetest.Window(name, "default/"+name, fmt.Sprintf("aa:aa:bb:%02x:00:%02x", round, n)), storetest.Secrets(name), limit)
				})
			}
			close(start)
			wg.Wait()
			won := 0
			for _, err := range errs {
				switch {
				case err == nil:
					won++
				case !errors.Is(err, httpsboot.ErrStoreFull):
					t.Fatalf("round %d: %v", round, err)
				}
			}
			var kept bootv1.BootWindowList
			if err := c.admin.List(ctx, &kept, client.InNamespace(namespace)); err != nil {
				t.Fatal(err)
			}
			if won != 1 || len(kept.Items) != round+1 {
				t.Fatalf("round %d: %d creates were admitted and %d windows are kept where %d have room", round, won, len(kept.Items), round+1)
			}
		}
	})

	// A window left by a process that stopped inside its create has an empty
	// status and no Secret. It came first, so until it is removed it still
	// holds its Device.
	t.Run("a window left without a Secret holds its Device and serves nothing", func(t *testing.T) {
		namespace := c.namespace(t)
		store := c.process(t, namespace)
		left := c.leftover(t, namespace, storetest.Window("a", "default/one", "aa:aa:aa:aa:aa:01"))
		// The store's cache may not show it yet: the create must still lose
		// to it, from what the API server holds.
		if _, err := store.Create(ctx, storetest.Window("b", "default/one", "aa:aa:aa:aa:aa:09"), storetest.Secrets("b"), admission); !errors.Is(err, httpsboot.ErrStoreHeld) {
			t.Fatalf("a create for a Device an earlier window holds: %v", err)
		}
		var kept bootv1.BootWindowList
		if err := c.admin.List(ctx, &kept, client.InNamespace(namespace)); err != nil || len(kept.Items) != 1 || kept.Items[0].Name != left.Name {
			t.Fatalf("the create that gave way left its object: %d windows %v", len(kept.Items), err)
		}
		if secret := c.secretOf(t, namespace, storetest.Key("b")); secret != nil {
			t.Fatal("the create that gave way wrote a Secret")
		}
		// It is kept, so it is read; its plaintext is not there to hand out,
		// which is not the same as dropped; and nothing is written to it.
		seen, err := store.Get(ctx, left.Name)
		if err != nil {
			t.Fatal(err)
		}
		if kept, err := store.Secrets(ctx, left.Name); !errors.Is(err, httpsboot.ErrStoreUnsettled) {
			t.Fatalf("the secrets of a window whose open never finished: %+v %v", kept, err)
		}
		seen.Closed, seen.ClosedAt = true, storetest.Now
		if _, err := store.Update(ctx, seen); !errors.Is(err, httpsboot.ErrStoreUnsettled) {
			t.Fatalf("an update of a window whose open never finished: %v", err)
		}
		if object := c.object(t, namespace, left.Name); !reflect.DeepEqual(object.Status, bootv1.BootWindowStatus{}) {
			t.Fatalf("a window whose open never finished was written: %+v", object.Status)
		}
	})

	t.Run("an install runs through the endpoint over two processes", func(t *testing.T) {
		namespace := c.namespace(t)
		installOverTwoProcesses(t, c, namespace, []*Store{c.process(t, namespace), c.process(t, namespace)})
	})

	behindTests(t, c)
	freshTests(t, c)
	guardTests(t, c)
	lostTests(t, c)
	sweepTests(t, c)

	// The stores above run with every permission, so only the writer policy
	// limits them. These run as the endpoint's ServiceAccount with the
	// packaged Role and nothing else.
	t.Run("the packaged Role is the access the store needs", func(t *testing.T) {
		const endpointNamespace, windowNamespace = "fleet-boot-https", "fleet-boot-windows"
		for _, name := range []string{endpointNamespace, windowNamespace} {
			if err := c.admin.Create(ctx, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: name, Labels: map[string]string{"boot.fleet.datumapis.com/window-store": "true"}}}); err != nil {
				t.Fatal(err)
			}
		}
		data, err := os.ReadFile(filepath.Join(componentRoot, "rbac.yaml"))
		if err != nil {
			t.Fatal(err)
		}
		for _, document := range bytes.Split(data, []byte("\n---\n")) {
			var meta metav1.TypeMeta
			if err := yaml.Unmarshal(document, &meta); err != nil {
				t.Fatal(err)
			}
			var object client.Object
			switch meta.Kind {
			case "ServiceAccount":
				object = &corev1.ServiceAccount{}
			case "Role":
				object = &rbacv1.Role{}
			case "RoleBinding":
				object = &rbacv1.RoleBinding{}
			default:
				t.Fatalf("the component's access holds a %s", meta.Kind)
			}
			if err := yaml.UnmarshalStrict(document, object); err != nil {
				t.Fatal(err)
			}
			if object.GetNamespace() != windowNamespace && meta.Kind != "ServiceAccount" {
				t.Fatalf("the %s grants access in %s", meta.Kind, object.GetNamespace())
			}
			if err := c.admin.Create(ctx, object); err != nil {
				t.Fatal(err)
			}
		}
		account := rest.CopyConfig(c.endpoint)
		account.Impersonate = rest.ImpersonationConfig{UserName: endpointUsername, Groups: []string{"system:serviceaccounts", "system:serviceaccounts:" + endpointNamespace, "system:authenticated"}}
		scheme, err := Scheme()
		if err != nil {
			t.Fatal(err)
		}
		limited, err := client.New(account, client.Options{Scheme: scheme})
		if err != nil {
			t.Fatal(err)
		}
		// The ServiceAccount reaches the window namespace's Secrets and no
		// other: not the ones beside the endpoint, and none cluster-wide.
		eventually(t, "the Role to take effect", func() bool {
			return limited.List(ctx, &corev1.SecretList{}, client.InNamespace(windowNamespace)) == nil
		})
		for name, err := range map[string]error{
			"Secrets beside the endpoint":           limited.List(ctx, &corev1.SecretList{}, client.InNamespace(endpointNamespace)),
			"Secrets of every namespace":            limited.List(ctx, &corev1.SecretList{}),
			"windows beside the endpoint":           limited.List(ctx, &bootv1.BootWindowList{}, client.InNamespace(endpointNamespace)),
			"creating a Secret beside the endpoint": limited.Create(ctx, &corev1.Secret{ObjectMeta: metav1.ObjectMeta{Namespace: endpointNamespace, Name: "example"}}),
		} {
			if !apierrors.IsForbidden(err) {
				t.Errorf("%s: %v, want forbidden", name, err)
			}
		}
		stores := []*Store{c.processAs(t, account, windowNamespace), c.processAs(t, account, windowNamespace)}
		installOverTwoProcesses(t, c, windowNamespace, stores)
		// What the install did not reach: a create that gives way and removes
		// its object, a drop of one value, and a delete.
		store := stores[0]
		opened, err := store.Create(ctx, storetest.Window("a", "default/one", "aa:aa:aa:aa:aa:01"), storetest.Secrets("a"), admission)
		if err != nil {
			t.Fatal(err)
		}
		c.leftover(t, windowNamespace, storetest.Window("b", "default/two", "aa:aa:aa:aa:aa:02"))
		if _, err := store.Create(ctx, storetest.Window("c", "default/two", "aa:aa:aa:aa:aa:03"), storetest.Secrets("c"), admission); !errors.Is(err, httpsboot.ErrStoreHeld) {
			t.Fatalf("a create that gives way: %v", err)
		}
		if err := store.DropSecrets(ctx, opened.Key, opened.BootSHA256, httpsboot.SecretConfig); err != nil {
			t.Fatal(err)
		}
		if err := store.Delete(ctx, opened.Key, opened.BootSHA256); err != nil {
			t.Fatal(err)
		}
		var kept bootv1.BootWindowList
		if err := c.admin.List(ctx, &kept, client.InNamespace(windowNamespace)); err != nil {
			t.Fatal(err)
		}
		for _, object := range kept.Items {
			if object.Name == opened.Key || object.Name == storetest.Key("c") {
				t.Fatalf("window %s is still kept", object.Name)
			}
		}
		if secret := c.secretOf(t, windowNamespace, opened.Key); secret != nil {
			t.Fatal("a deleted window's Secret is still kept")
		}
	})
}

var (
	bootAddress   = netip.MustParseAddr("192.0.2.200")
	serverSource  = netip.MustParseAddr("192.0.2.22")
	otherSource   = netip.MustParseAddr("192.0.2.99")
	workerSource  = netip.MustParseAddr("198.51.100.9")
	evidenceToken = strings.Repeat("t", 40)
	siteAToken    = strings.Repeat("a", 40)
	siteBToken    = strings.Repeat("b", 40)
	loaderBytes   = []byte("synthetic loader bytes")
	capabilityURL = regexp.MustCompile(`/boot/v1/w/([0-9a-f]{64})/vmlinuz`)
)

func sum(data []byte) string { digest := sha256.Sum256(data); return hex.EncodeToString(digest[:]) }

// endpoint is one endpoint process: its handlers over its own store.
type endpoint struct {
	boot, evidence http.Handler
	// site is evidence for the callers with a site's own token.
	site http.Handler
}

// deliveries is what the caller with a site's own token reads.
func (e endpoint) deliveries(bearer string) string {
	request := httptest.NewRequest(http.MethodGet, httpsboot.EvidencePath, nil)
	request.RemoteAddr = workerSource.String() + ":40000"
	request.Header.Set("Authorization", "Bearer "+bearer)
	recorder := httptest.NewRecorder()
	e.site.ServeHTTP(recorder, request)
	return recorder.Body.String()
}

// ask sends one request to the process: to its evidence listener as the
// worker, or to its boot listener.
func (e endpoint) ask(evidence bool, method, target string, from netip.Addr, body []byte) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, target, bytes.NewReader(body))
	request.RemoteAddr = from.String() + ":40000"
	handler := e.boot
	if evidence {
		handler = e.evidence
		request.Header.Set("Authorization", "Bearer "+evidenceToken)
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

// open asks the process to open the window of request.
func (e endpoint) open(request httpsboot.OpenRequest) *httptest.ResponseRecorder {
	body, err := json.Marshal(request)
	if err != nil {
		panic(err)
	}
	return e.ask(true, http.MethodPut, httpsboot.EvidenceWindowPath(httpsboot.WindowKey(request.Operation)), workerSource, body)
}

// installer is what every endpoint process of one test serves: a synthetic
// trust root and a synthetic installer image.
type installer struct {
	root           []byte
	dir, digest    string
	kernel, initrd []byte
}

func newInstaller(t *testing.T) *installer {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	template := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "synthetic install root"}, NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IsCA: true, BasicConstraintsValid: true, KeyUsage: x509.KeyUsageCertSign}
	der, err := x509.CreateCertificate(rand.Reader, template, template, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	i := &installer{root: pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), dir: t.TempDir(),
		kernel: []byte("synthetic installer kernel"), initrd: []byte("synthetic installer initrd")}
	sums := sum(i.kernel) + "  " + httpsboot.InstallerKernelFile + "\n" + sum(i.initrd) + "  " + httpsboot.InstallerInitrdFile + "\n"
	for name, data := range map[string][]byte{httpsboot.InstallerKernelFile: i.kernel, httpsboot.InstallerInitrdFile: i.initrd, httpsboot.InstallerSumsFile: []byte(sums)} {
		if err := os.WriteFile(filepath.Join(i.dir, name), data, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	i.digest = "sha256:" + sum([]byte(sums))
	return i
}

// endpoint is one endpoint process over store.
func (i *installer) endpoint(t *testing.T, store httpsboot.WindowStore) endpoint {
	t.Helper()
	image, err := httpsboot.LoadInstaller(i.dir, i.digest)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(image.Close)
	server, err := httpsboot.NewServer(loaderBytes, "sha256:"+sum(loaderBytes), time.Now, nil, httpsboot.WithInstalls(httpsboot.InstallOptions{
		BootAddress: bootAddress, RootPEM: i.root, Installer: image, MaxWindows: httpsboot.DefaultMaxWindows, Store: store}))
	if err != nil {
		t.Fatal(err)
	}
	evidence, err := server.EvidenceHandler([]byte(evidenceToken))
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	shared, sites := filepath.Join(dir, "token"), filepath.Join(dir, "sites")
	for path, content := range map[string]string{shared: evidenceToken, sites: "site-a " + siteAToken + "\nsite-b " + siteBToken + "\n"} {
		if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	tokens, err := httpsboot.NewEvidenceTokens(shared, sites, nil)
	if err != nil {
		t.Fatal(err)
	}
	return endpoint{boot: server.BootHandler(), evidence: evidence, site: server.SiteEvidenceHandler(tokens)}
}

var (
	installToken = sum([]byte("token"))
	osDigest     = "sha256:" + strings.Repeat("d", 64)
)

// request is the open request of an install of operation on the server
// whose boot NIC has mac.
func (i *installer) request(operation, device, mac string) httpsboot.OpenRequest {
	now := time.Now()
	windowKey := httpsboot.WindowKey(operation)
	return httpsboot.OpenRequest{Device: device, Operation: operation, Fence: 7, MACs: []string{mac}, LoaderDigest: "sha256:" + sum(loaderBytes), InstallerDigest: i.digest, RequireDiskBoot: true,
		FetchExpires: now.Add(httpsboot.InstallFetchWindow), ReportExpires: now.Add(time.Hour),
		Config: httpsboot.InstallConfig{Version: httpsboot.InstallConfigVersion, Operation: windowKey, SystemUUID: "0e1d2c3b-4a59-4687-9a8b-7c6d5e4f3021",
			TargetDisk: httpsboot.TargetDiskConfig{Serial: "S5XXNA0R123456", MinBytes: httpsboot.DefaultMinDiskBytes},
			Image:      httpsboot.ImageConfig{URL: "https://images.example.com/os/example.raw", Digest: osDigest},
			Report:     httpsboot.ReportConfig{URL: httpsboot.ReportURL(bootAddress, windowKey), Token: installToken}, TrustPEM: string(i.root)}}
}

// installOverTwoProcesses runs one install through the endpoint's handlers,
// alternating between two processes that share the windows: every request is
// answered by the process that did not answer the one before it. Before a
// process answers, the test waits for its cache to show what the other one
// last wrote: a process decides from the window its cache holds, and a
// request that arrives ahead of the watch is decided from the older state.
func installOverTwoProcesses(t *testing.T, c *cluster, namespace string, stores []*Store) {
	runInstall(t, c, namespace, stores, func(n int) int { return n % 2 }, true)
}

// runInstall runs one install through the endpoint's handlers. Request n,
// counted from the open, is answered by the process serve picks. With wait
// set, that process's cache first shows every write made so far.
func runInstall(t *testing.T, c *cluster, namespace string, stores []*Store, serve func(n int) int, wait bool) {
	ctx := context.Background()
	image := newInstaller(t)
	endpoints := make([]endpoint, len(stores))
	for n, store := range stores {
		endpoints[n] = image.endpoint(t, store)
	}

	const operation = "deviceinstallation.server-example-install-abcde.7"
	const mac = "02:00:00:00:00:01"
	windowKey := httpsboot.WindowKey(operation)
	request := image.request(operation, "default/server-example", mac)
	kernel, initrd, token := image.kernel, image.initrd, installToken

	turn := 0
	next := func() endpoint {
		t.Helper()
		turn++
		at := stores[serve(turn)]
		if wait {
			current := c.object(t, namespace, windowKey)
			eventually(t, "the next process to see the window's last write", func() bool {
				seen, err := at.Get(ctx, windowKey)
				return err == nil && seen.Revision == current.ResourceVersion
			})
			secret := c.secretOf(t, namespace, windowKey)
			eventually(t, "the next process to see the Secret's last write", func() bool {
				seen, cached := at.secrets.inCache(SecretNamePrefix + windowKey)
				if secret == nil {
					return !cached
				}
				return cached && seen.ResourceVersion == secret.ResourceVersion
			})
		}
		return endpoints[serve(turn)]
	}
	expect := func(what string, got *httptest.ResponseRecorder, code int) *httptest.ResponseRecorder {
		t.Helper()
		if got.Code != code {
			t.Fatalf("%s was answered %d %s, want %d", what, got.Code, got.Body, code)
		}
		return got
	}

	opened, err := httpsboot.DecodeOpenedWindow(expect("the open", endpoints[serve(0)].open(request), http.StatusOK).Body)
	if err != nil {
		t.Fatal(err)
	}
	if opened.ReportPhase != httpsboot.ReportPhasePending {
		t.Fatalf("the opened window's report phase is %q", opened.ReportPhase)
	}
	// The repeat of the open is answered with the same window.
	e := next()
	again, err := httpsboot.DecodeOpenedWindow(expect("the repeat of the open", e.open(request), http.StatusOK).Body)
	if err != nil || again.BootSecret != opened.BootSecret || again.BootSecretSHA256 != opened.BootSecretSHA256 {
		t.Fatalf("the repeat was answered with another window: %v", err)
	}

	e = next()
	if got := expect("the loader", e.ask(false, http.MethodGet, httpsboot.BootSecretPath(opened.BootSecret), serverSource, nil), http.StatusOK); !bytes.Equal(got.Body.Bytes(), loaderBytes) {
		t.Fatal("the loader's bytes")
	}
	e = next()
	script := expect("the next script", e.ask(false, http.MethodGet, httpsboot.NextPath(mac), serverSource, nil), http.StatusOK)
	match := capabilityURL.FindStringSubmatch(script.Body.String())
	if match == nil {
		t.Fatalf("the next script names no capability: %q", script.Body)
	}
	capability := match[1]
	e = next()
	if got := expect("the kernel", e.ask(false, http.MethodGet, httpsboot.WindowPath(capability, httpsboot.WindowKernel), serverSource, nil), http.StatusOK); !bytes.Equal(got.Body.Bytes(), kernel) {
		t.Fatal("the kernel's bytes")
	}
	e = next()
	if got := expect("the initrd", e.ask(false, http.MethodGet, httpsboot.WindowPath(capability, httpsboot.WindowInitrd), serverSource, nil), http.StatusOK); !bytes.Equal(got.Body.Bytes(), initrd) {
		t.Fatal("the initrd's bytes")
	}
	e = next()
	config := expect("the config", e.ask(false, http.MethodGet, httpsboot.WindowPath(capability, httpsboot.WindowConfig), serverSource, nil), http.StatusOK)
	if !bytes.Contains(config.Body.Bytes(), []byte(token)) {
		t.Fatal("the served config does not carry the report token")
	}
	// An installer that lost the answer is served again, by any process,
	// until its first status. From then on the config is spent across
	// processes and its plaintext is gone.
	e = next()
	if again := expect("the config asked for again before any status", e.ask(false, http.MethodGet, httpsboot.WindowPath(capability, httpsboot.WindowConfig), serverSource, nil), http.StatusOK); !bytes.Equal(again.Body.Bytes(), config.Body.Bytes()) {
		t.Fatal("the config served again is another config")
	}
	if secret := c.secretOf(t, namespace, windowKey); secret == nil || secret.Data["config"] == nil {
		t.Fatal("the config was dropped before the installer's first status")
	}

	for _, state := range []string{`{"state":"started"}`, `{"state":"written"}`} {
		e = next()
		expect("the installer status "+state, e.ask(false, http.MethodPost, httpsboot.WindowPath(capability, httpsboot.WindowStatusFile), serverSource, []byte(state)), http.StatusNoContent)
		e = next()
		expect("the config asked for after the status "+state, e.ask(false, http.MethodGet, httpsboot.WindowPath(capability, httpsboot.WindowConfig), serverSource, nil), http.StatusGone)
		if secret := c.secretOf(t, namespace, windowKey); secret == nil || secret.Data["config"] != nil || secret.Data["capability"] == nil {
			t.Fatal("a config the installer began with is still kept, or the capability is not")
		}
	}
	report, err := json.Marshal(httpsboot.InstallReport{Token: token, SystemUUID: request.Config.SystemUUID, RootDiskSerial: request.Config.TargetDisk.Serial, ImageDigest: osDigest,
		BootMode: httpsboot.BootModeUEFI, BootID: "0b5a6c1e-2f3d-4e5f-8a9b-0c1d2e3f4a5b"})
	if err != nil {
		t.Fatal(err)
	}
	e = next()
	expect("a report before the disk boot", e.ask(false, http.MethodPost, httpsboot.ReportPath(windowKey), serverSource, report), http.StatusTooEarly)

	// The disk boot is confirmed and the window closed by naming the window's
	// boot secret, whichever process answers.
	owner := func(e endpoint) []byte {
		t.Helper()
		status, err := httpsboot.DecodeWindowStatus(expect("the status", e.ask(true, http.MethodGet, httpsboot.EvidenceWindowPath(windowKey), workerSource, nil), http.StatusOK).Body)
		if err != nil {
			t.Fatal(err)
		}
		data, err := json.Marshal(httpsboot.DiskBootConfirmation{Operation: status.Operation, Fence: status.Fence, BootSecretSHA256: status.BootSecretSHA256})
		if err != nil {
			t.Fatal(err)
		}
		return data
	}
	e = next()
	expect("the disk boot confirmation", e.ask(true, http.MethodPost, httpsboot.EvidenceWindowPath(windowKey)+httpsboot.EvidenceDiskBootSuffix, workerSource, owner(e)), http.StatusNoContent)
	e = next()
	expect("the report", e.ask(false, http.MethodPost, httpsboot.ReportPath(windowKey), serverSource, report), http.StatusOK)
	e = next()
	expect("the close", e.ask(true, http.MethodPost, httpsboot.EvidenceWindowPath(windowKey)+"/close-owned", workerSource, owner(e)), http.StatusNoContent)

	object := c.object(t, namespace, windowKey)
	status := object.Status
	if status.Source != serverSource.String() || status.Served != (bootv1.Served{Loader: true, LoaderDigest: "sha256:" + sum(loaderBytes), Script: true, Vmlinuz: true, Initrd: true, Config: true}) || !status.ConfigTaken ||
		status.Installer == nil || status.Installer.LastStatusAt == nil || !reflect.DeepEqual(bootv1.InstallerStatus{State: status.Installer.State, Code: status.Installer.Code, Bootstrap: status.Installer.Bootstrap, Conflict: status.Installer.Conflict, Wiped: status.Installer.Wiped, Overwritten: status.Installer.Overwritten}, bootv1.InstallerStatus{State: bootv1.InstallerWritten}) || status.ReportPhase != bootv1.ReportPhaseDiskBootObserved ||
		status.Report == nil || status.Report.RootDiskSerial != request.Config.TargetDisk.Serial || status.Report.From != serverSource.String() ||
		status.Duplicates != 0 || status.Rejected != 0 || !status.Closed || status.ClosedAt == nil || status.BurnIn != nil || !status.SecretWritten {
		t.Fatalf("the window after the install: %+v", status)
	}
	if object.Spec.ImageDigest != image.digest || object.Spec.Purpose != bootv1.PurposeInstall || !object.Spec.RequireDiskBoot {
		t.Fatalf("the window's spec: %+v", object.Spec)
	}
	if secret := c.secretOf(t, namespace, windowKey); secret == nil || len(secret.Data) != 0 {
		t.Fatalf("a closed window keeps plaintext, or lost the Secret that says it was dropped: %+v", secret)
	}
	// The closed window is read, and not served.
	for range 2 {
		e = next()
		closed, err := httpsboot.DecodeWindowStatus(expect("the status of the closed window", e.ask(true, http.MethodGet, httpsboot.EvidenceWindowPath(windowKey), workerSource, nil), http.StatusOK).Body)
		if err != nil || !closed.Closed || closed.FetchOpen || closed.ReportOpen || closed.Report == nil || closed.Installer.State != httpsboot.InstallerWritten {
			t.Fatalf("the closed window reads as %+v %v", closed, err)
		}
		expect("the loader of a closed window", e.ask(false, http.MethodGet, httpsboot.BootSecretPath(opened.BootSecret), serverSource, nil), http.StatusNotFound)
	}
}

// scriptGoesToOneWindow keeps two live windows for one MAC in store, which
// only an admission time after the first one's end lets in, and asks for the
// MAC's script.
func scriptGoesToOneWindow(t *testing.T, store httpsboot.WindowStore) {
	i := newInstaller(t)
	e := i.endpoint(t, store)
	const mac = "02:00:00:00:00:01"
	source, elsewhere := netip.MustParseAddr("192.0.2.21"), netip.MustParseAddr("192.0.2.22")
	request := i.request("op-first", "default/one", mac)
	if got := e.open(request); got.Code != http.StatusOK {
		t.Fatalf("open: %d %s", got.Code, got.Body)
	}
	key := httpsboot.WindowKey(request.Operation)
	first, err := store.Get(t.Context(), key)
	if err != nil {
		t.Fatal(err)
	}
	second, secrets := first.Clone(), httpsboot.WindowSecrets{Boot: sum([]byte("second boot")), Capability: sum([]byte("second capability")), Config: []byte("{}")}
	second.Key, second.Operation, second.Site, second.Device, second.Revision = httpsboot.WindowKey("op-second"), "op-second", "site-b", "default/two", ""
	second.BootSHA256, second.CapabilitySHA256 = httpsboot.SecretSHA256(secrets.Boot), httpsboot.SecretSHA256(secrets.Capability)
	if second, err = store.Create(t.Context(), second, secrets, httpsboot.Admission{Now: first.ReportExpires}); err != nil {
		t.Fatal(err)
	}
	pin := func(window httpsboot.Window, to netip.Addr) httpsboot.Window {
		t.Helper()
		window.Source = to
		pinned, err := store.Update(t.Context(), window)
		if err != nil {
			t.Fatal(err)
		}
		return pinned
	}
	script := func(from netip.Addr) *httptest.ResponseRecorder {
		return e.ask(false, http.MethodGet, httpsboot.NextPath(mac), from, nil)
	}
	pin(first, source)
	if got := script(source); got.Code != http.StatusOK || strings.Contains(got.Body.String(), secrets.Capability) {
		t.Fatalf("the one window pinned to the server: %d %s", got.Code, got.Body)
	}
	if got := script(elsewhere); got.Code != http.StatusNotFound {
		t.Fatalf("a source no window is pinned to: %d", got.Code)
	}
	second = pin(second, source)
	for range 8 {
		if got := script(source); got.Code != http.StatusNotFound {
			t.Fatalf("two windows match and one was served: %d", got.Code)
		}
	}
	second.Closed, second.ClosedAt = true, time.Now()
	if _, err := store.Update(t.Context(), second); err != nil {
		t.Fatal(err)
	}
	if got := script(source); got.Code != http.StatusOK || strings.Contains(got.Body.String(), secrets.Capability) {
		t.Fatalf("the window left once the other closed: %d %s", got.Code, got.Body)
	}
}

func TestAScriptGoesToOneWindowInMemory(t *testing.T) {
	scriptGoesToOneWindow(t, httpsboot.NewMemoryWindowStore())
}
