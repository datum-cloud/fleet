package coordination

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	utilyaml "k8s.io/apimachinery/pkg/util/yaml"
	"k8s.io/apimachinery/pkg/watch"
	"k8s.io/client-go/rest"
	ctrl "sigs.k8s.io/controller-runtime"
	ctrlclient "sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	ctrlconfig "sigs.k8s.io/controller-runtime/pkg/config"
	"sigs.k8s.io/controller-runtime/pkg/envtest"
	"sigs.k8s.io/controller-runtime/pkg/metrics"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/envteststart"
	"go.datum.net/fleet/internal/site"
)

// The site manager runs against a real API server as the shipped site
// identity, so these tests also prove that config/site/identity grants the
// watch, the status write, the payload read and the lease the site needs.

const (
	siteNamespace = "fleet-site"
	siteIdentity  = "system:serviceaccount:fleet-site:fleet-site"
)

var (
	apiOnce  sync.Once
	api      *envtest.Environment
	apiAdmin *rest.Config
	apiErr   error
)

func TestMain(m *testing.M) {
	code := m.Run()
	if api != nil {
		_ = api.Stop()
	}
	os.Exit(code)
}

// cellAPI starts one cell API server for the package's tests, with the
// handoff CRDs and the shipped site identity.
func cellAPI(t *testing.T) (*rest.Config, ctrlclient.Client) {
	t.Helper()
	if os.Getenv("KUBEBUILDER_ASSETS") == "" {
		t.Skip("KUBEBUILDER_ASSETS required")
	}
	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	apiOnce.Do(func() {
		api = &envtest.Environment{CRDDirectoryPaths: []string{filepath.Join("..", "..", "config", "multiplane", "coordination", "crd.yaml")}, ErrorIfCRDPathMissing: true}
		if apiAdmin, apiErr = envteststart.Start(api); apiErr != nil {
			return
		}
		var admin ctrlclient.Client
		if admin, apiErr = ctrlclient.New(apiAdmin, ctrlclient.Options{Scheme: scheme}); apiErr != nil {
			return
		}
		namespace := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "v1", "kind": "Namespace", "metadata": map[string]any{"name": namespace}}}
		if apiErr = admin.Create(context.Background(), namespace); apiErr != nil {
			return
		}
		var data []byte
		if data, apiErr = os.ReadFile(filepath.Join("..", "..", "config", "site", "identity", "site.yaml")); apiErr != nil {
			return
		}
		decoder := utilyaml.NewYAMLOrJSONDecoder(bytes.NewReader(data), 4096)
		for {
			var object unstructured.Unstructured
			if err := decoder.Decode(&object.Object); errors.Is(err, io.EOF) {
				break
			} else if err != nil {
				apiErr = err
				return
			}
			if apiErr = admin.Create(context.Background(), &object); apiErr != nil {
				return
			}
		}
	})
	if apiErr != nil {
		t.Fatal(apiErr)
	}
	admin, err := ctrlclient.New(apiAdmin, ctrlclient.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	return apiAdmin, admin
}

// held is a kind whose worker runs until it is released or stopped.
type held struct {
	starts, stops atomic.Int32
	release       chan struct{}
}

func (*held) Check(context.Context, *site.Work) *custody.Refusal { return nil }

func (k *held) Run(ctx context.Context, _ *site.Work) (any, error) {
	k.starts.Add(1)
	select {
	case <-ctx.Done():
		k.stops.Add(1)
		return nil, ctx.Err()
	case <-k.release:
		return struct{}{}, nil
	}
}

type managedSite struct {
	*rig
	admin      ctrlclient.Client
	reconciler *SiteReconciler
	dispatch   atomic.Bool
	// stop ends the manager and returns what its Start returned.
	stop func() error
}

// startSite runs a site manager for the test's own cell, as the shipped
// site identity, holding the site lease.
func startSite(t *testing.T, kind site.Kind, configure func(*managedSite)) *managedSite {
	t.Helper()
	config, admin := cellAPI(t)
	s := &managedSite{rig: newFixture(t), admin: admin}
	s.dispatch.Store(true)
	if kind != nil {
		s.runner.Kinds = map[string]site.Kind{"DeviceWipe": kind}
	}
	identity := rest.CopyConfig(config)
	identity.Impersonate = rest.ImpersonationConfig{UserName: siteIdentity, Groups: []string{"system:serviceaccounts", "system:serviceaccounts:" + siteNamespace, "system:authenticated"}}
	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	skip := true
	mgr, err := ctrl.NewManager(identity, ctrl.Options{
		Scheme: scheme, Cache: CacheOptions(namespace, cellName),
		Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
		LeaderElection: true, LeaderElectionID: SiteLease, LeaderElectionNamespace: siteNamespace, LeaderElectionReleaseOnCancel: true,
		Controller: ctrlconfig.Controller{SkipNameValidation: &skip},
	})
	if err != nil {
		t.Fatal(err)
	}
	s.runner.Payloads = HandoffPayloads{Reader: mgr.GetAPIReader(), Namespace: namespace, Cell: cellName}
	s.reconciler = &SiteReconciler{
		BootstrapPayloads: true, Client: mgr.GetClient(), Reader: mgr.GetAPIReader(), Namespace: namespace, Cell: cellName, Runner: s.runner,
		Dispatch: s.dispatch.Load,
		Delivery: func() ([]custody.OfferedMethod, error) {
			return []custody.OfferedMethod{{Method: ops.DeliveryNetworkBoot}}, nil
		},
		RetryInterval: 100 * time.Millisecond, Writer: newWriter(t),
	}
	if configure != nil {
		configure(s)
	}
	if err := s.reconciler.SetupWithManager(mgr); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	stopped := make(chan error, 1)
	go func() { stopped <- mgr.Start(ctx) }()
	var once sync.Once
	var result error
	s.stop = func() error {
		once.Do(func() {
			cancel()
			result = <-stopped
		})
		return result
	}
	t.Cleanup(func() {
		if err := s.stop(); err != nil {
			t.Errorf("the site manager stopped with %v", err)
		}
		for _, list := range []ctrlclient.Object{&MachineAllocationHandoff{}, &MachineAllocationPayload{}} {
			if err := admin.DeleteAllOf(context.Background(), list, ctrlclient.InNamespace(namespace)); err != nil {
				t.Error(err)
			}
		}
	})
	return s
}

// deliverAssignment writes an assignment's handoff at the cell, as
// federation would.
func (s *managedSite) deliverAssignment(assignment site.Assignment) string {
	s.t.Helper()
	data, err := json.Marshal(assignment)
	if err != nil {
		s.t.Fatal(err)
	}
	name := AssignmentName(assignment)
	s.create(name, RoleAssignment, Spec{Cell: cellName, Device: assignment.Device, AssignmentJSON: string(data)})
	return name
}

func (s *managedSite) create(name, role string, spec Spec) {
	s.t.Helper()
	handoff := &MachineAllocationHandoff{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name, Labels: map[string]string{CellLabel: spec.Cell, RoleLabel: role}}, Spec: spec}
	if err := s.admin.Create(s.ctx, handoff); err != nil {
		s.t.Fatal(err)
	}
}

func (s *managedSite) handoff(name string) *MachineAllocationHandoff {
	s.t.Helper()
	handoff := &MachineAllocationHandoff{}
	if err := s.admin.Get(s.ctx, ctrlclient.ObjectKey{Namespace: namespace, Name: name}, handoff); err != nil {
		s.t.Fatal(err)
	}
	return handoff
}

// label changes one of the handoff's labels, which wakes its reconcile.
func (s *managedSite) label(name, key, value string) {
	s.t.Helper()
	if err := s.relabel(name, key, value); err != nil {
		s.t.Fatal(err)
	}
}

// relabel changes one of the handoff's labels with a merge patch, as the
// coordinator's answer does. It returns the error, so a hook in the site's
// goroutine can call it: only the test's goroutine can stop the test.
func (s *managedSite) relabel(name, key, value string) error {
	patch := []byte(`{"metadata":{"labels":{"` + key + `":"` + value + `"}}}`)
	return s.admin.Patch(s.ctx, &MachineAllocationHandoff{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}, ctrlclient.RawPatch(types.MergePatchType, patch))
}

// result waits for the named handoff's status to carry a result.
func (s *managedSite) result(name string) custody.SiteResult {
	s.t.Helper()
	var result *custody.SiteResult
	eventually(s.t, "the handoff reports a result", func() bool {
		if observation := s.handoff(name).Status.Observation; observation != nil {
			result = observation.Result
		}
		return result != nil
	})
	return *result
}

func eventually(t *testing.T, what string, condition func() bool) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if condition() {
			return
		}
	}
	t.Fatalf("timed out waiting until %s", what)
}

// reconciles counts the handoff controller's finished reconciles.
func reconciles(t *testing.T) float64 {
	t.Helper()
	return handoffCounter(t, "controller_runtime_reconcile_total")
}

// reconcileErrors counts the handoff controller's reconciles that returned
// an error.
func reconcileErrors(t *testing.T) float64 {
	t.Helper()
	return handoffCounter(t, "controller_runtime_reconcile_errors_total")
}

// handoffCounter sums the handoff controller's series of one counter.
func handoffCounter(t *testing.T, name string) float64 {
	t.Helper()
	families, err := metrics.Registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	var total float64
	for _, family := range families {
		if family.GetName() != name {
			continue
		}
		for _, metric := range family.GetMetric() {
			for _, label := range metric.GetLabel() {
				if label.GetName() == "controller" && label.GetValue() == "site-handoff" {
					total += metric.GetCounter().GetValue()
				}
			}
		}
	}
	return total
}

// TestADeliveredAssignmentRunsOnceAndReportsItsResult: a handoff's arrival
// starts its worker, the worker's end publishes the result, and the Device's
// report carries the fence and the delivery declaration and is not written
// again while it is unchanged.
func TestADeliveredAssignmentRunsOnceAndReportsItsResult(t *testing.T) {
	s := startSite(t, nil, nil)
	s.create(ReportName(device), RoleReport, Spec{Cell: cellName, Device: device})
	assignment := s.wipe(3, "00000000-0000-4000-8000-000000000201")
	name := s.deliverAssignment(assignment)
	if result := s.result(name); result.Phase != ops.PhaseSucceeded || result.Fence != 3 || result.Operation != assignment.Operation {
		t.Fatalf("result = %+v", result)
	}
	if observation := s.handoff(name).Status.Observation; observation.Cell != cellName || observation.AssignmentDigest != Digest(s.handoff(name).Spec.AssignmentJSON) || observation.ObservedAt.IsZero() {
		t.Fatalf("observation = %+v", observation)
	}
	var written time.Time
	eventually(t, "the report carries the raised fence", func() bool {
		observation := s.handoff(ReportName(device)).Status.Observation
		if observation == nil || observation.Fence.Seen != 3 || observation.Delivery == nil || observation.Result != nil {
			return false
		}
		written = observation.ObservedAt
		return true
	})
	// An unchanged report is not written again when it is reconciled.
	// Every write stamps a new time, so the time shows a rewrite.
	for _, value := range []string{"a", "b"} {
		before := reconciles(t)
		s.label(ReportName(device), "example.invalid/touched", value)
		eventually(t, "the touched report is reconciled", func() bool { return reconciles(t) > before })
	}
	time.Sleep(300 * time.Millisecond)
	if again := s.handoff(ReportName(device)).Status.Observation.ObservedAt; !again.Equal(written) {
		t.Fatalf("an unchanged report was written again: first at %s, then at %s", written, again)
	}
	// Answering the result makes the site forget it and report none.
	s.label(name, AnsweredLabel, "true")
	eventually(t, "the answered result is forgotten", func() bool {
		_, found, _ := s.results.Get(device, assignment.Operation, assignment.Fence)
		return !found && s.handoff(name).Status.Observation.Result == nil
	})
	if journal, _ := s.store.Journal(device); len(journal) == 0 {
		t.Fatal("the worker journaled nothing")
	}
}

// TestARepeatedEventStartsNoSecondWorker: while an assignment's worker
// runs, and after it stored its result, further events for the handoff
// start nothing.
func TestARepeatedEventStartsNoSecondWorker(t *testing.T) {
	kind := &held{release: make(chan struct{})}
	s := startSite(t, kind, nil)
	s.create(ReportName(device), RoleReport, Spec{Cell: cellName, Device: device})
	name := s.deliverAssignment(s.wipe(3, "00000000-0000-4000-8000-000000000202"))
	eventually(t, "the worker runs", func() bool { return kind.starts.Load() == 1 })
	// The fence the worker stored is reported while it still runs, on its
	// own handoff and on the Device's report.
	eventually(t, "the running worker's fence is reported", func() bool {
		assignment, report := s.handoff(name).Status.Observation, s.handoff(ReportName(device)).Status.Observation
		return assignment != nil && assignment.Fence.Seen == 3 && assignment.Result == nil && report != nil && report.Fence.Seen == 3
	})
	if kind.stops.Load() != 0 || s.handoff(name).Status.Observation.Result != nil {
		t.Fatal("the worker ended before its fence was reported")
	}
	before := reconciles(t)
	for _, value := range []string{"a", "b", "c"} {
		s.label(name, "example.invalid/touched", value)
	}
	s.reconciler.wake(name)
	eventually(t, "the repeated events are reconciled", func() bool { return reconciles(t) >= before+2 })
	if kind.starts.Load() != 1 {
		t.Fatalf("%d workers started for one assignment", kind.starts.Load())
	}
	close(kind.release)
	s.result(name)
	before = reconciles(t)
	s.label(name, "example.invalid/touched", "d")
	eventually(t, "the later event is reconciled", func() bool { return reconciles(t) > before })
	if kind.starts.Load() != 1 {
		t.Fatalf("%d workers started for one assignment", kind.starts.Load())
	}
}

// TestAHigherFenceStopsTheOlderWorker: a newer assignment for the Device
// stops the older worker, whose handoff reports that it was superseded, and
// the Device's fence never falls.
func TestAHigherFenceStopsTheOlderWorker(t *testing.T) {
	kind := &held{release: make(chan struct{})}
	s := startSite(t, kind, nil)
	older := s.deliverAssignment(s.wipe(3, "00000000-0000-4000-8000-000000000203"))
	eventually(t, "the older worker runs", func() bool { return kind.starts.Load() == 1 })
	newer := s.deliverAssignment(s.wipe(4, "00000000-0000-4000-8000-000000000204"))
	if result := s.result(older); result.Phase != ops.PhaseFailed || result.Reason != site.ReasonSuperseded || result.Fence != 3 {
		t.Fatalf("older result = %+v", result)
	}
	eventually(t, "the newer worker runs", func() bool { return kind.starts.Load() == 2 })
	if kind.stops.Load() != 1 {
		t.Fatalf("%d workers were stopped", kind.stops.Load())
	}
	close(kind.release)
	if result := s.result(newer); result.Fence != 4 || result.Phase != ops.PhaseSucceeded {
		t.Fatalf("newer result = %+v", result)
	}
	if fence, _ := s.store.Peek(device); fence != 4 {
		t.Fatalf("fence = %d", fence)
	}
	// An assignment below the stored fence is refused once and reports no
	// result.
	stale := s.deliverAssignment(s.wipe(2, "00000000-0000-4000-8000-000000000205"))
	eventually(t, "the stale handoff is observed", func() bool {
		observation := s.handoff(stale).Status.Observation
		return observation != nil && observation.Fence.Seen == 4
	})
	eventually(t, "the stale handoff's worker is refused", func() bool {
		s.reconciler.mu.Lock()
		defer s.reconciler.mu.Unlock()
		_, refused := s.reconciler.rejected[stale]
		return refused && !s.reconciler.running[stale]
	})
	// A refused handoff starts no worker again, whatever reconciles it.
	started := s.reconciler.starts.Load()
	for _, value := range []string{"a", "b", "c"} {
		before := reconciles(t)
		s.label(stale, "example.invalid/touched", value)
		eventually(t, "the refused handoff is reconciled", func() bool { return reconciles(t) > before })
	}
	time.Sleep(300 * time.Millisecond)
	if again := s.reconciler.starts.Load(); again != started {
		t.Fatalf("a refused handoff started %d more workers", again-started)
	}
	if observation := s.handoff(stale).Status.Observation; observation.Result != nil || kind.starts.Load() != 2 {
		t.Fatalf("a stale assignment ran: %+v, %d starts", observation, kind.starts.Load())
	}
}

// TestDispatchOffHoldsAnAssignmentUntilItTurnsOn: with dispatch off the
// site reports the delivered handoff and starts nothing; turning it on
// starts the held assignment without a restart or a new event.
func TestDispatchOffHoldsAnAssignmentUntilItTurnsOn(t *testing.T) {
	kind := &held{release: make(chan struct{})}
	close(kind.release)
	s := startSite(t, kind, func(s *managedSite) { s.dispatch.Store(false) })
	name := s.deliverAssignment(s.wipe(3, "00000000-0000-4000-8000-000000000206"))
	eventually(t, "the held handoff is reported", func() bool { return s.handoff(name).Status.Observation != nil })
	time.Sleep(500 * time.Millisecond)
	if observation := s.handoff(name).Status.Observation; kind.starts.Load() != 0 || observation.Result != nil || observation.Fence.Seen != 0 {
		t.Fatalf("a site with dispatch off ran work: %d starts, %+v", kind.starts.Load(), observation)
	}
	s.dispatch.Store(true)
	if result := s.result(name); result.Fence != 3 || kind.starts.Load() != 1 {
		t.Fatalf("result = %+v, %d starts", result, kind.starts.Load())
	}
}

// TestAStatusWriteWakesNoReconcile: the site's own status writes, and any
// other status-only change, reconcile nothing, so the controller cannot
// loop on what it writes. A label change still does.
func TestAStatusWriteWakesNoReconcile(t *testing.T) {
	s := startSite(t, nil, nil)
	s.create(ReportName(device), RoleReport, Spec{Cell: cellName, Device: device})
	name := s.deliverAssignment(s.wipe(3, "00000000-0000-4000-8000-000000000207"))
	s.result(name)
	eventually(t, "the report carries the raised fence", func() bool {
		observation := s.handoff(ReportName(device)).Status.Observation
		return observation != nil && observation.Fence.Seen == 3
	})
	settled := func() (float64, string, string) {
		return reconciles(t), s.handoff(name).ResourceVersion, s.handoff(ReportName(device)).ResourceVersion
	}
	count, assignmentVersion, reportVersion := settled()
	eventually(t, "the controller is idle", func() bool {
		time.Sleep(300 * time.Millisecond)
		next, a, r := settled()
		idle := next == count && a == assignmentVersion && r == reportVersion
		count, assignmentVersion, reportVersion = next, a, r
		return idle
	})
	// Another writer's status-only change is not reconciled either.
	patch := []byte(`{"status":{"note":"status only"}}`)
	if err := s.admin.Status().Patch(s.ctx, &MachineAllocationHandoff{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}, ctrlclient.RawPatch(types.MergePatchType, patch)); err != nil {
		t.Fatal(err)
	}
	if changed := s.handoff(name).ResourceVersion; changed == assignmentVersion {
		t.Fatal("the status-only change wrote nothing")
	}
	time.Sleep(time.Second)
	if next := reconciles(t); next != count {
		t.Fatalf("a status-only change caused %v reconciles", next-count)
	}
	s.label(name, "example.invalid/touched", "a")
	eventually(t, "a label change is reconciled", func() bool { return reconciles(t) > count })
	// Another writer clearing or changing the site's observation is
	// reconciled, and the site writes its observation again.
	for what, patch := range map[string]string{
		"cleared": `{"status":{"observation":null}}`,
		"changed": `{"status":{"observation":{"fence":{"seen":99}}}}`,
	} {
		if err := s.admin.Status().Patch(s.ctx, &MachineAllocationHandoff{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: name}}, ctrlclient.RawPatch(types.MergePatchType, []byte(patch))); err != nil {
			t.Fatal(err)
		}
		eventually(t, "the "+what+" observation is written again", func() bool {
			observation := s.handoff(name).Status.Observation
			return observation != nil && observation.Result != nil && observation.Fence.Seen == 3
		})
	}
}

// TestACacheBehindTheSitesWriteIsNotAdopted: a reconcile that reads, from a
// cache behind the site's own write, the same observation made earlier
// keeps the one the site wrote. Adopting the older copy made the next
// status-only change look like an overwrite and reconciled it.
func TestACacheBehindTheSitesWriteIsNotAdopted(t *testing.T) {
	s := startSite(t, nil, nil)
	name := s.deliverAssignment(s.wipe(3, "00000000-0000-4000-8000-000000000208"))
	s.result(name)
	eventually(t, "the site knows the result it wrote", func() bool {
		live := s.handoff(name)
		return live.Status.Observation.Result != nil && !s.reconciler.overwritten(live)
	})
	// A reconcile can still be on its way: the event of an earlier status
	// write wakes one whose cache is behind the result, and it writes the
	// result again. Stopping the site waits until it ends, so no write but
	// the one the stale copy would cause can change the handoff below.
	if err := s.stop(); err != nil {
		t.Fatal(err)
	}
	live := s.handoff(name)
	behind := live.DeepCopy()
	behind.Status.Observation.ObservedAt = live.Status.Observation.ObservedAt.Add(-time.Second)
	s.reconciler.Client = staleCache{s.reconciler.Client, behind}
	if _, err := s.reconciler.Reconcile(s.ctx, ctrl.Request{NamespacedName: ctrlclient.ObjectKeyFromObject(live)}); err != nil {
		t.Fatal(err)
	}
	if s.reconciler.overwritten(live) {
		t.Fatal("the site took the cache's older copy for the observation it wrote")
	}
	if after := s.handoff(name); after.ResourceVersion != live.ResourceVersion {
		t.Fatal("an unchanged observation was written again")
	}
}

// TestShutdownStopsAndWaitsForRunningWorkers: the manager returns only once
// the running worker stopped, and that worker stores no result.
func TestShutdownStopsAndWaitsForRunningWorkers(t *testing.T) {
	kind := &held{release: make(chan struct{})}
	s := startSite(t, kind, nil)
	assignment := s.wipe(3, "00000000-0000-4000-8000-000000000208")
	s.deliverAssignment(assignment)
	eventually(t, "the worker runs", func() bool { return kind.starts.Load() == 1 })
	if err := s.stop(); err != nil {
		t.Fatal(err)
	}
	if kind.stops.Load() != 1 {
		t.Fatal("the manager returned while its worker ran")
	}
	if _, found, _ := s.results.Get(device, assignment.Operation, assignment.Fence); found {
		t.Fatal("a worker stopped by shutdown stored a result")
	}
	// Taking the lease was recorded as an Event, which the site's Role
	// must allow.
	events := &unstructured.UnstructuredList{Object: map[string]any{"apiVersion": "v1", "kind": "EventList"}}
	eventually(t, "the lease change is recorded", func() bool {
		return s.admin.List(s.ctx, events, ctrlclient.InNamespace(siteNamespace)) == nil && len(events.Items) > 0
	})
	// The stopped site released its lease for its replacement.
	lease := &unstructured.Unstructured{Object: map[string]any{"apiVersion": "coordination.k8s.io/v1", "kind": "Lease"}}
	if err := s.admin.Get(s.ctx, ctrlclient.ObjectKey{Namespace: siteNamespace, Name: SiteLease}, lease); err != nil {
		t.Fatal(err)
	}
	if holder, _, _ := unstructured.NestedString(lease.Object, "spec", "holderIdentity"); holder != "" {
		t.Fatalf("the lease is still held by %q", holder)
	}
}

// TestADrainLetsARunningWorkerFinishAndStartsNothingNew: a site asked to
// stop starts no worker for an assignment delivered afterwards, lets the
// worker that runs finish, and returns only once that worker's result is on
// its handoff, where it outlives the site's store.
func TestADrainLetsARunningWorkerFinishAndStartsNothingNew(t *testing.T) {
	kind := &held{release: make(chan struct{})}
	s := startSite(t, kind, nil)
	running := s.wipe(3, "00000000-0000-4000-8000-000000000211")
	name := s.deliverAssignment(running)
	eventually(t, "the worker runs", func() bool { return kind.starts.Load() == 1 })
	// The drain has no limit of its own here; the test's wait bounds it.
	drained := make(chan error, 1)
	go func() { drained <- s.reconciler.Drain(context.Background()) }()
	eventually(t, "the site drains", func() bool {
		s.reconciler.mu.Lock()
		defer s.reconciler.mu.Unlock()
		return s.reconciler.draining
	})
	// An assignment delivered now is reconciled, and its worker not started.
	later := s.deliverAssignment(s.wipe(4, "00000000-0000-4000-8000-000000000212"))
	eventually(t, "the later handoff is reconciled", func() bool { return s.handoff(later).Status.Observation != nil })
	select {
	case err := <-drained:
		t.Fatalf("the drain returned while a worker ran: %v", err)
	default:
	}
	if kind.starts.Load() != 1 || kind.stops.Load() != 0 {
		t.Fatalf("%d workers started and %d stopped during the drain", kind.starts.Load(), kind.stops.Load())
	}
	close(kind.release)
	select {
	case err := <-drained:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(time.Minute):
		t.Fatal("the drain did not return once its worker finished")
	}
	// No wait: the drain returned, so the result is already published.
	observation := s.handoff(name).Status.Observation
	if observation == nil || observation.Result == nil || observation.Result.Phase != ops.PhaseSucceeded || observation.Result.Fence != running.Fence {
		t.Fatalf("the drain returned before the result was published: %+v", observation)
	}
	if kind.starts.Load() != 1 || s.handoff(later).Status.Observation.Result != nil {
		t.Fatal("the draining site ran the assignment delivered during the drain")
	}
}

// TestADrainPastItsLimitCancelsWhatIsLeft: a drain whose limit passes
// returns with the worker still running, and stopping the manager then
// cancels it. The cancelled worker stores no result, so the next site
// process recovers the operation.
func TestADrainPastItsLimitCancelsWhatIsLeft(t *testing.T) {
	kind := &held{release: make(chan struct{})}
	s := startSite(t, kind, nil)
	assignment := s.wipe(3, "00000000-0000-4000-8000-000000000213")
	name := s.deliverAssignment(assignment)
	eventually(t, "the worker runs", func() bool { return kind.starts.Load() == 1 })
	// The limit is short and nothing races it: the worker never finishes.
	limit, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := s.reconciler.Drain(limit); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("a drain past its limit returned %v", err)
	}
	if kind.stops.Load() != 0 {
		t.Fatal("the drain itself stopped the worker")
	}
	if err := s.stop(); err != nil {
		t.Fatal(err)
	}
	if kind.stops.Load() != 1 {
		t.Fatal("the manager returned while its worker ran")
	}
	if _, found, _ := s.results.Get(device, assignment.Operation, assignment.Fence); found {
		t.Fatal("a worker cancelled at the drain limit stored a result")
	}
	if observation := s.handoff(name).Status.Observation; observation != nil && observation.Result != nil {
		t.Fatalf("a worker cancelled at the drain limit reported a result: %+v", observation.Result)
	}
}

// TestAnIdleSiteDrainsAtOnce: with no worker running there is nothing to
// wait for, so stopping an idle site is not held up.
func TestAnIdleSiteDrainsAtOnce(t *testing.T) {
	s := startSite(t, nil, nil)
	name := s.deliverAssignment(s.wipe(3, "00000000-0000-4000-8000-000000000214"))
	s.result(name)
	limit, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if err := s.reconciler.Drain(limit); err != nil {
		t.Fatal(err)
	}
}

// TestTheSiteIdentityHoldsOnlyItsGrant checks the shipped Roles against the
// API server: the site reads and watches handoffs, writes only their
// status, gets a payload by name, and holds its own lease and nothing else.
func TestTheSiteIdentityHoldsOnlyItsGrant(t *testing.T) {
	config, admin := cellAPI(t)
	identity := rest.CopyConfig(config)
	identity.Impersonate = rest.ImpersonationConfig{UserName: siteIdentity, Groups: []string{"system:serviceaccounts", "system:serviceaccounts:" + siteNamespace, "system:authenticated"}}
	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	as, err := ctrlclient.New(identity, ctrlclient.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	handoff := &MachineAllocationHandoff{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: ReportName(device), Labels: map[string]string{CellLabel: cellName, RoleLabel: RoleReport}}, Spec: Spec{Cell: cellName, Device: device}}
	if err := as.Create(ctx, handoff.DeepCopy()); !apierrors.IsForbidden(err) {
		t.Fatalf("the site created a handoff: %v", err)
	}
	if err := admin.Create(ctx, handoff); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Delete(context.Background(), handoff) })
	labelled := handoff.DeepCopy()
	labelled.Labels[AnsweredLabel] = "true"
	if err := as.Patch(ctx, labelled, ctrlclient.MergeFrom(handoff)); !apierrors.IsForbidden(err) {
		t.Fatalf("the site changed a handoff's labels: %v", err)
	}
	if err := as.Delete(ctx, handoff.DeepCopy()); !apierrors.IsForbidden(err) {
		t.Fatalf("the site deleted a handoff: %v", err)
	}
	if err := as.List(ctx, &MachineAllocationPayloadList{}, ctrlclient.InNamespace(namespace)); !apierrors.IsForbidden(err) {
		t.Fatalf("the site listed payloads: %v", err)
	}
	if err := as.Get(ctx, ctrlclient.ObjectKey{Namespace: namespace, Name: "op-absent-payload"}, &MachineAllocationPayload{}); !apierrors.IsNotFound(err) {
		t.Fatalf("the site cannot get a payload by name: %v", err)
	}
	if err := as.List(ctx, &MachineAllocationHandoffList{}); !apierrors.IsForbidden(err) {
		t.Fatalf("the site listed handoffs in every namespace: %v", err)
	}
	lease := func(name string) *unstructured.Unstructured {
		return &unstructured.Unstructured{Object: map[string]any{"apiVersion": "coordination.k8s.io/v1", "kind": "Lease", "metadata": map[string]any{"namespace": siteNamespace, "name": name}}}
	}
	other := lease("another-lease")
	if err := admin.Create(ctx, other); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = admin.Delete(context.Background(), other) })
	if err := as.Get(ctx, ctrlclient.ObjectKeyFromObject(other), lease("")); !apierrors.IsForbidden(err) {
		t.Fatalf("the site read another lease: %v", err)
	}
	leases := &unstructured.UnstructuredList{Object: map[string]any{"apiVersion": "coordination.k8s.io/v1", "kind": "LeaseList"}}
	if err := as.List(ctx, leases, ctrlclient.InNamespace(siteNamespace)); !apierrors.IsForbidden(err) {
		t.Fatalf("the site listed leases: %v", err)
	}
}

// TestAConfigurationFileChangeIsReconciled: the site watches the files it
// reads its dispatch switch and delivery declaration from. Turning dispatch
// on starts the held assignment, and a changed declaration is published,
// with no restart, no new handoff event and no timer.
func TestAConfigurationFileChangeIsReconciled(t *testing.T) {
	directory := t.TempDir()
	dispatch, methods := filepath.Join(directory, "dispatch"), filepath.Join(directory, "methods")
	write := func(file, contents string) {
		t.Helper()
		// Replace the file by rename, as a mounted ConfigMap is replaced.
		if err := os.WriteFile(file+".next", []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Rename(file+".next", file); err != nil {
			t.Fatal(err)
		}
	}
	write(dispatch, "false")
	write(methods, `[{"method":"NetworkBoot"}]`)
	s := startSite(t, nil, func(s *managedSite) {
		// The retry interval never comes due, so only the watch can
		// start the held assignment.
		s.reconciler.RetryInterval = time.Hour
		s.reconciler.ConfigFiles = []string{dispatch, methods}
		s.reconciler.Dispatch = func() bool {
			data, err := os.ReadFile(dispatch)
			return err == nil && string(data) == "true"
		}
		s.reconciler.Delivery = func() ([]custody.OfferedMethod, error) {
			data, err := os.ReadFile(methods)
			if err != nil {
				return nil, err
			}
			return custody.ParseOffered(data)
		}
	})
	s.create(ReportName(device), RoleReport, Spec{Cell: cellName, Device: device})
	name := s.deliverAssignment(s.wipe(3, "00000000-0000-4000-8000-000000000209"))
	declared := func() string {
		if observation := s.handoff(ReportName(device)).Status.Observation; observation != nil && observation.Delivery != nil {
			return observation.Delivery.Methods
		}
		return ""
	}
	eventually(t, "the declaration is published", func() bool { return declared() == `[{"method":"NetworkBoot"}]` })
	eventually(t, "the held handoff is reported", func() bool { return s.handoff(name).Status.Observation != nil })
	time.Sleep(300 * time.Millisecond)
	if s.handoff(name).Status.Observation.Result != nil {
		t.Fatal("a site with dispatch off ran work")
	}
	write(methods, `[]`)
	eventually(t, "the changed declaration is published", func() bool { return declared() == `[]` })
	write(dispatch, "true")
	if result := s.result(name); result.Fence != 3 {
		t.Fatalf("result = %+v", result)
	}
}

// TestASecondSiteRunsNothingUntilTheFirstReleasesTheLease: two site
// processes for one cell share the lease. The second starts no worker while
// the first holds it, and takes over once the first stops.
func TestASecondSiteRunsNothingUntilTheFirstReleasesTheLease(t *testing.T) {
	firstKind, secondKind := &held{release: make(chan struct{})}, &held{release: make(chan struct{})}
	first := startSite(t, firstKind, nil)
	name := first.deliverAssignment(first.wipe(3, "00000000-0000-4000-8000-000000000210"))
	eventually(t, "the first site's worker runs", func() bool { return firstKind.starts.Load() == 1 })
	second := startSite(t, secondKind, nil)
	// Longer than the lease retry period, so the second site has asked
	// for the lease and been refused.
	time.Sleep(5 * time.Second)
	if second.reconciler.starts.Load() != 0 || secondKind.starts.Load() != 0 {
		t.Fatalf("a site without the lease started %d workers", second.reconciler.starts.Load())
	}
	if fence, _ := second.store.Peek(device); fence != 0 {
		t.Fatalf("a site without the lease stored fence %d", fence)
	}
	if err := first.stop(); err != nil {
		t.Fatal(err)
	}
	if firstKind.stops.Load() != 1 {
		t.Fatal("the first site returned while its worker ran")
	}
	eventually(t, "the second site takes the lease and runs the assignment", func() bool { return secondKind.starts.Load() == 1 })
	close(secondKind.release)
	if result := second.result(name); result.Fence != 3 {
		t.Fatalf("result = %+v", result)
	}
}

// unwatched lets the interceptor wrap the manager's client, which serves no
// watch. The site starts none through its client.
type unwatched struct{ ctrlclient.Client }

func (unwatched) Watch(context.Context, ctrlclient.ObjectList, ...ctrlclient.ListOption) (watch.Interface, error) {
	return nil, errors.New("the site's client serves no watch")
}

// onStatusWrite returns c, and gives each status write to around, with the
// handoff that the site writes and the write itself. around can put another
// writer between the site's read and its write, or fail the write. After the
// write, the handoff holds the API server's answer.
func onStatusWrite(c ctrlclient.Client, around func(handoff *MachineAllocationHandoff, write func() error) error) ctrlclient.Client {
	return interceptor.NewClient(unwatched{c}, interceptor.Funcs{
		SubResourcePatch: func(ctx context.Context, client ctrlclient.Client, subResource string, object ctrlclient.Object, patch ctrlclient.Patch, options ...ctrlclient.SubResourcePatchOption) error {
			return around(object.(*MachineAllocationHandoff), func() error {
				return client.SubResource(subResource).Patch(ctx, object, patch, options...)
			})
		},
	})
}

func carriesResult(handoff *MachineAllocationHandoff) bool {
	return handoff.Status.Observation != nil && handoff.Status.Observation.Result != nil
}

func answeredWithResult(handoff *MachineAllocationHandoff) bool {
	return answered(handoff) && carriesResult(handoff)
}

// noReconcileError fails the test when a reconcile of a handoff returned an
// error since before. A reconcile that does not decide again on the handoff
// the API server holds returns its last conflict.
func noReconcileError(t *testing.T, before float64) {
	t.Helper()
	if after := reconcileErrors(t); after != before {
		t.Fatalf("%v reconciles returned an error: the site did not decide again on the handoff the API server holds", after-before)
	}
}

// TestAnAnswerDuringTheWriteIsDecidedAgain: the coordinator answers the
// handoff between the site's read and its result write. The same reconcile
// decides again on the answered handoff: it forgets the result and never
// writes it over the answer.
func TestAnAnswerDuringTheWriteIsDecidedAgain(t *testing.T) {
	var answered, overAnswer atomic.Bool
	s := startSite(t, nil, func(s *managedSite) {
		s.reconciler.Client = onStatusWrite(s.reconciler.Client, func(handoff *MachineAllocationHandoff, write func() error) error {
			if carriesResult(handoff) && answered.CompareAndSwap(false, true) {
				if err := s.relabel(handoff.Name, AnsweredLabel, "true"); err != nil {
					t.Errorf("the coordinator could not answer: %v", err)
				}
			}
			err := write()
			// After the write, the handoff is the API server's answer.
			if err == nil && answeredWithResult(handoff) {
				overAnswer.Store(true)
			}
			return err
		})
	})
	before := reconcileErrors(t)
	assignment := s.wipe(3, "00000000-0000-4000-8000-000000000215")
	name := s.deliverAssignment(assignment)
	eventually(t, "the answered result is forgotten", func() bool {
		_, found, _ := s.results.Get(device, assignment.Operation, assignment.Fence)
		live := s.handoff(name)
		return answered.Load() && !found && !carriesResult(live) && !s.reconciler.overwritten(live)
	})
	if overAnswer.Load() {
		t.Fatal("the site wrote its result over the coordinator's answer")
	}
	noReconcileError(t, before)
}

var errNoAnswer = errors.New("the API server did not answer")

// unmanagedCell is another cell's label: no site manager of these tests
// caches its handoffs.
const unmanagedCell = "cell-example-unmanaged"

// unmanaged creates the handoff, and returns a site reconciler of
// unmanagedCell for it. The reconciler has no manager, so a test calls its
// Reconcile itself. Each status write passes through around. reads counts
// the reconciler's reads of the handoff from the API server.
func unmanaged(t *testing.T, handoff *MachineAllocationHandoff, around func(*MachineAllocationHandoff, func() error) error) (r *SiteReconciler, reads *atomic.Int32) {
	t.Helper()
	_, admin := cellAPI(t)
	if err := admin.Create(context.Background(), handoff); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := admin.Delete(context.Background(), handoff); err != nil && !apierrors.IsNotFound(err) {
			t.Error(err)
		}
	})
	reads = &atomic.Int32{}
	reader := interceptor.NewClient(unwatched{admin}, interceptor.Funcs{
		Get: func(ctx context.Context, client ctrlclient.WithWatch, key ctrlclient.ObjectKey, object ctrlclient.Object, options ...ctrlclient.GetOption) error {
			if key.Name == handoff.Name {
				reads.Add(1)
			}
			return client.Get(ctx, key, object, options...)
		},
	})
	store := site.NewStore(nil)
	r = &SiteReconciler{Client: onStatusWrite(admin, around), Reader: reader, Namespace: namespace, Cell: unmanagedCell, Runner: &site.Runner{Store: store, Results: site.NewResults(store)}}
	r.init()
	return r, reads
}

// answerLost lets the status write land and loses its answer.
func answerLost(_ *MachineAllocationHandoff, write func() error) error {
	if err := write(); err != nil {
		return err
	}
	return errNoAnswer
}

// timeout lets the status write land, and then answers with a timeout.
func timeout(_ *MachineAllocationHandoff, write func() error) error {
	if err := write(); err != nil {
		return err
	}
	return apierrors.NewTimeoutError("the write did not finish in time", 0)
}

// refuse has the API server refuse the status write. It sends the handoff
// that the site writes as an identity with no grant, so the API server
// answers Forbidden.
func refuse(t *testing.T) func(*MachineAllocationHandoff, func() error) error {
	t.Helper()
	config, _ := cellAPI(t)
	nobody := rest.CopyConfig(config)
	nobody.Impersonate = rest.ImpersonationConfig{UserName: "example-nobody"}
	scheme := runtime.NewScheme()
	if err := AddToScheme(scheme); err != nil {
		t.Fatal(err)
	}
	client, err := ctrlclient.New(nobody, ctrlclient.Options{Scheme: scheme})
	if err != nil {
		t.Fatal(err)
	}
	return func(handoff *MachineAllocationHandoff, _ func() error) error {
		err := client.Status().Patch(context.Background(), handoff.DeepCopy(), ctrlclient.Merge)
		if !apierrors.IsForbidden(err) {
			t.Errorf("the API server answered %v, want Forbidden", err)
		}
		return err
	}
}

// conflict has another writer change the handoff before the status write.
func conflict(t *testing.T) func(*MachineAllocationHandoff, func() error) error {
	_, admin := cellAPI(t)
	return func(handoff *MachineAllocationHandoff, write func() error) error {
		patch := []byte(`{"metadata":{"labels":{"example.invalid/touched":"a"}}}`)
		if err := admin.Patch(context.Background(), handoff.DeepCopy(), ctrlclient.RawPatch(types.MergePatchType, patch)); err != nil {
			return err
		}
		return write()
	}
}

// readsAfterAFailedWrite has a site of unmanagedCell write its report of
// the Device. change then makes the site write again, and fail lets that
// write fail. The site reconciles the report once more. It returns how often
// the site read the report from the API server from change on, and the
// error of change.
func readsAfterAFailedWrite(t *testing.T, fail func(*MachineAllocationHandoff, func() error) error, change func(*SiteReconciler, reconcile.Request) error) (int32, error) {
	t.Helper()
	var armed atomic.Bool
	handoff := &MachineAllocationHandoff{ObjectMeta: metav1.ObjectMeta{Namespace: namespace, Name: ReportName(device), Labels: map[string]string{CellLabel: unmanagedCell, RoleLabel: RoleReport}}, Spec: Spec{Cell: unmanagedCell, Device: device}}
	r, reads := unmanaged(t, handoff, func(handoff *MachineAllocationHandoff, write func() error) error {
		if armed.CompareAndSwap(true, false) {
			return fail(handoff, write)
		}
		return write()
	})
	request := reconcile.Request{NamespacedName: ctrlclient.ObjectKeyFromObject(handoff)}
	if _, err := r.Reconcile(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	before := reads.Load()
	armed.Store(true)
	err := change(r, request)
	if armed.Load() {
		t.Fatal("no status write failed")
	}
	if _, err := r.Reconcile(context.Background(), request); err != nil {
		t.Fatal(err)
	}
	return reads.Load() - before, err
}

// changeRelay gives the site a relay endpoint, so that its reconcile writes
// a changed report.
func changeRelay(r *SiteReconciler, request reconcile.Request) error {
	r.Relay = func() (string, error) { return "https://relay.example.invalid", nil }
	_, err := r.Reconcile(context.Background(), request)
	return err
}

// liveReport reads the status of the report handoff of unmanagedCell.
func liveReport(t *testing.T) *Observation {
	t.Helper()
	_, admin := cellAPI(t)
	handoff := &MachineAllocationHandoff{}
	if err := admin.Get(context.Background(), ctrlclient.ObjectKey{Namespace: namespace, Name: ReportName(device)}, handoff); err != nil {
		t.Fatal(err)
	}
	return handoff.Status.Observation
}

// TestARefusedStatusWritePutsBackThePublishedEntry: the site sets its
// published entry before a status write. The API server refuses the write,
// so the write did not land. The site puts back the entry of its last
// write, and its next reconcile reads the cache. After a conflict, the retry
// reads the handoff from the API server once. It fails if the site keeps or
// drops the entry of a refused write.
func TestARefusedStatusWritePutsBackThePublishedEntry(t *testing.T) {
	for _, c := range []struct {
		name  string
		fail  func(*MachineAllocationHandoff, func() error) error
		reads int32
	}{
		{name: "the write is forbidden", fail: refuse(t), reads: 0},
		{name: "the write conflicts", fail: conflict(t), reads: 1},
	} {
		t.Run(c.name, func(t *testing.T) {
			if reads, _ := readsAfterAFailedWrite(t, c.fail, changeRelay); reads != c.reads {
				t.Fatalf("the site read the handoff from the API server %d times, want %d", reads, c.reads)
			}
			if report := liveReport(t); report == nil || report.Relay == nil {
				t.Fatalf("the changed report did not land: %+v", report)
			}
		})
	}
}

// TestAnUnknownOutcomeKeepsThePublishedEntry: a status write lands, but the
// site gets no answer, or a timeout. The site cannot know that the write
// landed, so it keeps its published entry. The entry matches the status,
// and the next reconcile reads the cache. It fails if the site puts back the
// entry after every failed write.
func TestAnUnknownOutcomeKeepsThePublishedEntry(t *testing.T) {
	for name, fail := range map[string]func(*MachineAllocationHandoff, func() error) error{
		"the answer is lost":      answerLost,
		"the answer is a timeout": timeout,
	} {
		t.Run(name, func(t *testing.T) {
			if reads, _ := readsAfterAFailedWrite(t, fail, changeRelay); reads != 0 {
				t.Fatalf("the site read the handoff from the API server %d times, want 0", reads)
			}
		})
	}
}

// TestARefusedHoldPutsBackThePublishedEntry: the API server refuses the
// write of a hold. The site puts back the published entry of its last
// report, so its next reconcile of the report reads the cache. It fails if
// the hold's write keeps its entry.
func TestARefusedHoldPutsBackThePublishedEntry(t *testing.T) {
	hold := site.Hold{Name: "httpboot-firmware", Setting: "NWSK006", Digest: "digest-a", Message: "held", Since: time.Now().UTC().Truncate(time.Second)}
	reads, err := readsAfterAFailedWrite(t, refuse(t), func(r *SiteReconciler, _ reconcile.Request) error {
		return r.Hold(context.Background(), device, hold)
	})
	if !apierrors.IsForbidden(err) {
		t.Fatalf("the hold returned %v, want Forbidden", err)
	}
	// The hold itself reads the report from the API server once.
	if reads != 1 {
		t.Fatalf("the site read the report from the API server %d times, want only the hold's own read", reads)
	}
	if report := liveReport(t); report == nil || len(report.Holds) != 0 {
		t.Fatalf("the report carries %+v", report)
	}
}

// writeObservation writes the observation to the handoff's status, as
// another site process does.
func (s *managedSite) writeObservation(name string, observation *Observation) error {
	live := &MachineAllocationHandoff{}
	if err := s.admin.Get(s.ctx, ctrlclient.ObjectKey{Namespace: namespace, Name: name}, live); err != nil {
		return err
	}
	live.Status.Observation = observation
	return s.admin.Status().Update(s.ctx, live)
}

// unknownOutcome is the observation of a site process that found the begun
// record and no journal: it reports the outcome of the assignment unknown.
func unknownOutcome(observation *Observation) *Observation {
	theirs := observation.deepCopy()
	theirs.Result.Phase, theirs.Result.Reason, theirs.Result.Message, theirs.Result.Evidence = ops.PhaseFailed, site.ReasonStep, "the outcome is unknown", nil
	theirs.ObservedAt = time.Now().UTC()
	return theirs
}

// stands fails the test unless the named handoff carries the result of
// unknownOutcome at the fence: the first result, which stands.
func (s *managedSite) stands(name string, fence int64, when string) {
	s.t.Helper()
	var result *custody.SiteResult
	if observation := s.handoff(name).Status.Observation; observation != nil {
		result = observation.Result
	}
	if result == nil || !resultIs(*result, ops.PhaseFailed, site.ReasonStep, fence) {
		s.t.Fatalf("%s, the first result does not stand: %+v", when, result)
	}
}

func resultIs(result custody.SiteResult, phase ops.Phase, reason string, fence int64) bool {
	return result.Phase == phase && result.Reason == reason && result.Fence == fence
}

// TestTheFirstResultOnAHandoffStands: two site processes overlap, and each
// stored its own result for one assignment. The other process writes its
// result between this one's read and its write. The same reconcile reads
// the handoff again. The first result on it stands, as custody keeps the
// first. This process reports that result and never writes its own over it.
func TestTheFirstResultOnAHandoffStands(t *testing.T) {
	var raced atomic.Bool
	s := startSite(t, nil, func(s *managedSite) {
		s.reconciler.Client = onStatusWrite(s.reconciler.Client, func(handoff *MachineAllocationHandoff, write func() error) error {
			if carriesResult(handoff) && raced.CompareAndSwap(false, true) {
				if err := s.writeObservation(handoff.Name, unknownOutcome(handoff.Status.Observation)); err != nil {
					t.Errorf("the other site process could not write its result: %v", err)
				}
			}
			return write()
		})
	})
	failed := reconcileErrors(t)
	assignment := s.wipe(3, "00000000-0000-4000-8000-000000000216")
	name := s.deliverAssignment(assignment)
	eventually(t, "the site reports the handoff's result", func() bool {
		live := s.handoff(name)
		return raced.Load() && carriesResult(live) && !s.reconciler.overwritten(live)
	})
	s.stands(name, assignment.Fence, "after the race")
	before := reconciles(t)
	s.label(name, "example.invalid/touched", "a")
	eventually(t, "the touched handoff is reconciled", func() bool { return reconciles(t) > before })
	s.stands(name, assignment.Fence, "after a later reconcile")
	// The reconciles of one handoff run one at a time, so the reconcile of
	// the race has ended.
	noReconcileError(t, failed)
}

// TestAStopResultLandsAfterAResultThatStands: a run at fence 3 is running
// when another site process writes its own result at fence 3. That result
// stands, and the site keeps it in its store. Then the coordinator stops the
// run with a stop at fence 4. The stop's result lands at fence 4, on the
// stop's own handoff: a handoff carries one operation at one fence. The
// result at fence 3 still stands on the run's handoff.
func TestAStopResultLandsAfterAResultThatStands(t *testing.T) {
	kind := &serving{sent: make(chan struct{})}
	s := startSite(t, kind, nil)
	run := s.wipe(3, "00000000-0000-4000-8000-000000000218")
	running := s.deliverAssignment(run)
	eventually(t, "the run starts", func() bool { return kind.starts.Load() == 1 })
	<-kind.sent
	theirs := s.handoff(running).Status.Observation.deepCopy()
	theirs.Progress = nil
	theirs.Result = &custody.SiteResult{Site: s.runner.Site, Device: "server-example-001", Operation: run.Operation, Fence: run.Fence}
	if err := s.writeObservation(running, unknownOutcome(theirs)); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the site reports the result that stands", func() bool {
		return !s.reconciler.overwritten(s.handoff(running))
	})
	s.stands(running, run.Fence, "before the stop")
	stop := run
	stop.Fence = 4
	stop.Stop = &site.StopAssignment{RunFence: run.Fence}
	stopping := s.deliverAssignment(stop)
	if result := s.result(stopping); !resultIs(result, ops.PhaseSucceeded, custody.ReasonStopped, 4) {
		t.Fatalf("the stop's result = %+v", result)
	}
	eventually(t, "the run stops", func() bool { return kind.stops.Load() == 1 })
	s.stands(running, run.Fence, "after the stop")
}

// beginAt has the site process r begin the handoff's assignment with its
// clock at the given time, so its record names the second a test chose.
func beginAt(r *SiteReconciler, handoff *MachineAllocationHandoff, at time.Time) error {
	r.Now = func() time.Time { return at }
	assignment, err := r.assignment(handoff)
	if err != nil {
		return err
	}
	return r.Begin(context.Background(), assignment)
}

// TestARecordWrittenInTheSameSecondIsNotThisOnes: two site processes begin
// one assignment in the same second. The other process lost the Lease and
// has not noticed, so it runs no manager. It begins the assignment between
// this one's read and its write, so the API server refuses this one's
// write. Its retry finds a record for the same operation, fence and second.
// It must not take that record for its own and run: it stops, its next
// start recovers, and the other process's record stands.
func TestARecordWrittenInTheSameSecondIsNotThisOnes(t *testing.T) {
	_, admin := cellAPI(t)
	store := site.NewStore(nil)
	other := &SiteReconciler{Client: admin, Reader: admin, Namespace: namespace, Cell: cellName, Runner: &site.Runner{Store: store, Results: site.NewResults(store)}, Writer: newWriter(t)}
	var raced atomic.Bool
	kind := &recoverable{}
	s := startSite(t, kind, func(s *managedSite) {
		s.reconciler.Client = onStatusWrite(s.reconciler.Client, func(handoff *MachineAllocationHandoff, write func() error) error {
			if observation := handoff.Status.Observation; observation != nil && observation.Began != nil && raced.CompareAndSwap(false, true) {
				if err := beginAt(other, handoff, observation.Began.At); err != nil {
					t.Errorf("the other site process could not begin: %v", err)
				}
			}
			return write()
		})
	})
	assignment := s.wipe(3, "00000000-0000-4000-8000-000000000219")
	name := s.deliverAssignment(assignment)
	if result := s.result(name); !resultIs(result, ops.PhaseFailed, site.ReasonStep, assignment.Fence) {
		t.Fatalf("result = %+v", result)
	}
	if kind.runs.Load() != 0 || kind.recovers.Load() != 1 {
		t.Fatalf("this process took the other's record for its own: %d runs, %d recoveries", kind.runs.Load(), kind.recovers.Load())
	}
	if began := s.handoff(name).Status.Observation.Began; began == nil || began.Writer != other.Writer {
		t.Fatalf("the handoff's record is %+v, want the other process's", began)
	}
}
