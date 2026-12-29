package staging

import (
	"context"
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	resourcemanagerv1alpha1 "go.miloapis.com/milo/pkg/apis/resourcemanager/v1alpha1"
	corev1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/rest"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	ctrlcluster "sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/config"
	ctrlmanager "sigs.k8s.io/controller-runtime/pkg/manager"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/controller-runtime/pkg/reconcile"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"

	"go.datum.net/fleet/internal/allocation"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/controller"
	"go.datum.net/fleet/internal/manager"
	"go.datum.net/fleet/internal/multiclustertest"
	"go.datum.net/fleet/internal/projectdiscovery"
	"go.datum.net/fleet/internal/tenancy"
)

// The tests here each wait on a manager and their own API server, so they run
// in parallel: one after another they bring this package close to go test's
// ten-minute timeout.

// recordedQuota is one claim per Machine, as Milo's is, and counts the
// claims it took back.
type recordedQuota struct {
	mu       sync.Mutex
	held     map[string]bool
	released int
}

func (q *recordedQuota) Acquire(_ context.Context, machine allocation.Machine) (string, error) {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.held == nil {
		q.held = map[string]bool{}
	}
	q.held[allocation.Name(machine)] = true
	return "claim-" + allocation.Name(machine), nil
}

func (q *recordedQuota) Release(_ context.Context, machine allocation.Machine) error {
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.held[allocation.Name(machine)] {
		delete(q.held, allocation.Name(machine))
		q.released++
	}
	return nil
}

func (q *recordedQuota) counts() (held, released int) {
	q.mu.Lock()
	defer q.mu.Unlock()
	return len(q.held), q.released
}

// bind creates a Machine and drives the handler until it holds a server.
func (s *stack) bind(handler Handler, name string) (*fleetv1.Machine, *fleetv1.MachineAllocation) {
	s.t.Helper()
	claim := s.claim(name)
	drive(s.t, s.ctx, handler, consumerProject, claim, 2)
	assertCondition(s.t, s.get(claim), "Bound", "True", "MachineAllocationActive")
	held, err := s.allocator.Get(s.ctx, machineIdentity(consumerProject, claim))
	if err != nil || held == nil {
		s.t.Fatalf("allocation = %v, %v", held, err)
	}
	return claim, held
}

// stripAndDelete removes the protection finalizer and deletes the Machine,
// so it disappears at once.
func (s *stack) stripAndDelete(claim *fleetv1.Machine) {
	s.t.Helper()
	current := s.get(claim)
	current.Finalizers = nil
	if err := s.public.Update(s.ctx, current); err != nil {
		s.t.Fatal(err)
	}
	if err := s.public.Delete(s.ctx, current); err != nil {
		s.t.Fatal(err)
	}
	if err := s.public.Get(s.ctx, client.ObjectKeyFromObject(claim), &fleetv1.Machine{}); !apierrors.IsNotFound(err) {
		s.t.Fatalf("the Machine did not disappear: %v", err)
	}
}

// settle drives the handler for a gone Machine until its release finishes.
func (s *stack) settle(handler Handler, claim *fleetv1.Machine) {
	s.t.Helper()
	s.until("the orphaned allocation is released", func() bool {
		out := handler.ReconcileEvent(s.ctx, projectRequest(consumerProject, claim))
		if out.RetryError != nil {
			s.t.Logf("release: %v", out.RetryError)
			return false
		}
		held, err := s.allocator.Get(s.ctx, machineIdentity(consumerProject, claim))
		return err == nil && held != nil && held.Status.Phase == fleetv1.AllocationReleased
	})
}

// TestAMachineDeletedWithoutItsFinalizerReleasesItsServer is the way a
// server could be stranded: the Machine disappears at once, and nothing but
// its allocation remains.
func TestAMachineDeletedWithoutItsFinalizerReleasesItsServer(t *testing.T) {
	t.Parallel()
	s := startStack(t)
	quota := &recordedQuota{}
	s.allocator.Quota = quota
	device := s.server(1)
	handler := s.handler()
	claim, held := s.bind(handler, "stripped")
	s.stripAndDelete(claim)

	s.settle(handler, claim)

	if left, released := quota.counts(); left != 0 || released != 1 {
		t.Fatalf("quota claims left = %d, released = %d", left, released)
	}
	s.until("custody has no holder", func() bool { return s.custody(device.Name).Spec.Holder.Type == ops.HolderNone })
	var wipes ops.DeviceWipeList
	if err := s.admin.List(s.ctx, &wipes, client.InNamespace(providerNamespace)); err != nil || len(wipes.Items) != 1 || wipes.Items[0].Status.Phase != ops.PhaseSucceeded {
		t.Fatalf("wipes = %+v, %v; want one that succeeded", wipes.Items, err)
	}
	if wipes.Items[0].Spec.Authority.AllocationRef.Name != held.Name {
		t.Fatalf("wipe authority = %+v", wipes.Items[0].Spec.Authority)
	}
}

// project is a consumer project's own API server with the catalog the
// publisher writes for it, which a manager can engage.
func (s *stack) project() *multiclustertest.Project {
	s.t.Helper()
	project := stagingProject(s.t, consumerProject.RouteName, &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default", UID: types.UID("namespace-" + consumerProject.UID)}})
	s.publish(project.Client, consumerProject)
	return project
}

// startManager runs fresh lifecycle controllers over the provider project, as
// a manager that has just started does, with the consumer project engaged
// afterwards. projectUID is the incarnation Milo reports for the project.
// The returned function stops it.
func (s *stack) startManager(consumer *multiclustertest.Project, projectUID types.UID) func() {
	s.t.Helper()
	ctx, cancel := context.WithCancel(s.ctx)
	scheme := stagingScheme(s.t)
	root := fake.NewClientBuilder().WithScheme(scheme).WithObjects(
		&resourcemanagerv1alpha1.Project{ObjectMeta: metav1.ObjectMeta{Name: consumerProject.RouteName, UID: projectUID}},
		&resourcemanagerv1alpha1.Project{ObjectMeta: metav1.ObjectMeta{Name: providerProject.RouteName, UID: providerProject.UID}},
	).Build()
	resolve := func(ctx context.Context, name multicluster.ClusterName) (controller.ProjectIdentity, error) {
		return manager.ResolveProjectIdentity(ctx, root, consumerProject.AuthorityID, string(name))
	}
	verifierFor := func(expected controller.ProjectIdentity) manager.ProjectVerifier {
		return manager.ProjectVerifierFunc(func(ctx context.Context, project controller.ProjectIdentity) error {
			current, err := resolve(ctx, multicluster.ClusterName(expected.RouteName))
			if err != nil || current != expected || project != expected {
				return manager.ErrProjectIdentityUnavailable
			}
			return nil
		})
	}
	discovery := multiclustertest.NewProvider()
	projects := manager.NewProjects(resolve, verifierFor)
	mgr, _, err := projectdiscovery.NewManager(&rest.Config{Host: "https://host.example.test"}, discovery, ctrlmanager.Options{
		Scheme: scheme, Cache: manager.ProjectCacheOptions(), Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
	}, projects.Aware)
	if err != nil {
		s.t.Fatal(err)
	}
	provider, err := ctrlcluster.New(s.config, func(options *ctrlcluster.Options) {
		options.Scheme = stackScheme(s.t)
		options.Cache = manager.ProjectCacheOptions()
	})
	if err != nil {
		s.t.Fatal(err)
	}
	template := Handler{Allocator: s.allocator, Provider: provider.GetClient(), ProviderProject: providerProject, Now: time.Now}
	if err := manager.Setup(ctx, mgr, projects, manager.SetupOptions{HandlersFor: ConsumerHandlers(manager.DefaultHandlers, template),
		// The stack's release controller reads through the same API.
		ProviderProject: providerProject, ProviderCluster: provider, ProviderVerifier: verifierFor(providerProject), ReleaseCluster: provider}); err != nil {
		s.t.Fatal(err)
	}
	if err := SetupOrphans(mgr, projects, provider, s.allocator); err != nil {
		s.t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	var once sync.Once
	stop := func() {
		once.Do(func() {
			cancel()
			if err := <-done; err != nil {
				s.t.Errorf("manager: %v", err)
			}
		})
	}
	s.t.Cleanup(stop)
	// The provider's allocations are listed well before the project engages,
	// so only its engagement can ask about them again.
	time.Sleep(time.Second)
	discovery.Engage(s.t, ctx, consumer)
	return stop
}

// bindIn creates a Machine in the consumer project and drives a handler
// until it holds a server.
func (s *stack) bindIn(project *multiclustertest.Project, name string) (*fleetv1.Machine, *fleetv1.MachineAllocation) {
	s.t.Helper()
	handler := s.handlerFor(project.Client, consumerProject)
	claim := s.claimIn(project.Client, name, profileName)
	drive(s.t, s.ctx, handler, consumerProject, claim, 2)
	assertCondition(s.t, s.getIn(project.Client, claim), "Bound", metav1.ConditionTrue, "MachineAllocationActive")
	held, err := s.allocator.Get(s.ctx, machineIdentity(consumerProject, claim))
	if err != nil || held == nil {
		s.t.Fatalf("allocation = %v, %v", held, err)
	}
	return claim, held
}

// strip removes the Machine's protection finalizer, sets any others, and
// deletes it.
func (s *stack) strip(public client.Client, claim *fleetv1.Machine, others ...string) {
	s.t.Helper()
	current := s.getIn(public, claim)
	current.Finalizers = others
	if err := public.Update(s.ctx, current); err != nil {
		s.t.Fatal(err)
	}
	if err := public.Delete(s.ctx, current); err != nil {
		s.t.Fatal(err)
	}
}

func (s *stack) phase(held *fleetv1.MachineAllocation) string {
	s.t.Helper()
	current := &fleetv1.MachineAllocation{}
	if err := s.admin.Get(s.ctx, client.ObjectKeyFromObject(held), current); err != nil {
		s.t.Fatal(err)
	}
	return current.Status.Phase
}

// stays runs coordinator passes for a while and fails as soon as the
// allocation stops being Active.
func (s *stack) stays(held *fleetv1.MachineAllocation, device string) {
	s.t.Helper()
	for deadline := time.Now().Add(2 * time.Second); time.Now().Before(deadline); time.Sleep(20 * time.Millisecond) {
		if err := s.loop.Pass(s.ctx); err != nil {
			s.t.Logf("pass: %v", err)
		}
		if phase := s.phase(held); phase != fleetv1.AllocationActive {
			s.t.Fatalf("the allocation became %s", phase)
		}
		if holder := s.custody(device).Spec.Holder; holder.Type != ops.HolderAllocation {
			s.t.Fatalf("custody holder = %+v", holder)
		}
	}
}

func (s *stack) wipes() []ops.DeviceWipe {
	s.t.Helper()
	var wipes ops.DeviceWipeList
	if err := s.admin.List(s.ctx, &wipes, client.InNamespace(providerNamespace)); err != nil {
		s.t.Fatal(err)
	}
	return wipes.Items
}

// assertReleasedOnce fails unless the server was cleaned by one wipe, given
// back, and its one quota claim taken back.
func (s *stack) assertReleasedOnce(held *fleetv1.MachineAllocation, device string, quota *recordedQuota) {
	s.t.Helper()
	s.until("custody has no holder", func() bool { return s.custody(device).Spec.Holder.Type == ops.HolderNone })
	if phase := s.phase(held); phase != fleetv1.AllocationReleased {
		s.t.Fatalf("allocation = %s", phase)
	}
	if wipes := s.wipes(); len(wipes) != 1 || wipes[0].Status.Phase != ops.PhaseSucceeded {
		s.t.Fatalf("wipes = %+v; want one that succeeded", wipes)
	}
	if left, released := quota.counts(); left != 0 || released != 1 {
		s.t.Fatalf("quota claims left = %d, released = %d", left, released)
	}
}

// TestAStartingManagerReleasesAnOrphanedAllocation: the Machine disappeared
// while no manager ran, so no event will ever name it. A manager finds the
// allocation, waits for its project to engage, and releases it once, however
// often it starts after that.
func TestAStartingManagerReleasesAnOrphanedAllocation(t *testing.T) {
	t.Parallel()
	s := startStack(t)
	quota := &recordedQuota{}
	s.allocator.Quota = quota
	device := s.server(1)
	project := s.project()
	claim, held := s.bindIn(project, "orphaned")
	s.strip(project.Client, claim)

	stop := s.startManager(project, consumerProject.UID)
	s.until("the orphaned allocation is released", func() bool { return s.phase(held) == fleetv1.AllocationReleased })
	s.assertReleasedOnce(held, device.Name, quota)
	fence := s.custody(device.Name).Spec.Fence
	stop()

	s.startManager(project, consumerProject.UID)
	for range 50 {
		if err := s.loop.Pass(s.ctx); err != nil {
			t.Logf("pass: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	s.assertReleasedOnce(held, device.Name, quota)
	if got := s.custody(device.Name).Spec.Fence; got != fence {
		t.Fatalf("custody fence = %d after a restart, was %d", got, fence)
	}
}

// TestARestartedManagerFinishesAnOrphansRelease stops the manager once the
// release has started and before it can finish.
func TestARestartedManagerFinishesAnOrphansRelease(t *testing.T) {
	t.Parallel()
	s := startStack(t)
	quota := &recordedQuota{}
	s.allocator.Quota = quota
	device := s.server(1)
	project := s.project()
	claim, held := s.bindIn(project, "interrupted")
	s.strip(project.Client, claim)

	// No coordinator pass runs, so the release cannot get past its start.
	stop := s.startManager(project, consumerProject.UID)
	multiclustertest.Eventually(t, "the release starts", func() bool { return s.phase(held) == fleetv1.AllocationReleasing })
	stop()
	if phase := s.phase(held); phase != fleetv1.AllocationReleasing {
		t.Fatalf("allocation = %s before the restart", phase)
	}

	s.startManager(project, consumerProject.UID)
	s.until("the release finishes", func() bool { return s.phase(held) == fleetv1.AllocationReleased })
	s.assertReleasedOnce(held, device.Name, quota)
}

// TestNothingIsReleasedForAMachineThatStillExists runs the manager over a
// live bound Machine, then over one that is being deleted while another
// holder's finalizer keeps it. Neither is released until it is gone.
func TestNothingIsReleasedForAMachineThatStillExists(t *testing.T) {
	t.Parallel()
	s := startStack(t)
	quota := &recordedQuota{}
	s.allocator.Quota = quota
	device := s.server(1)
	project := s.project()
	claim, held := s.bindIn(project, "present")

	stop := s.startManager(project, consumerProject.UID)
	s.stays(held, device.Name)
	stop()

	s.strip(project.Client, claim, "example.com/hold")
	s.startManager(project, consumerProject.UID)
	s.stays(held, device.Name)
	if left, released := quota.counts(); left != 1 || released != 0 || len(s.wipes()) != 0 {
		t.Fatalf("quota claims = %d held, %d released, wipes = %d", left, released, len(s.wipes()))
	}

	gone := s.getIn(project.Client, claim)
	gone.Finalizers = nil
	if err := project.Client.Update(s.ctx, gone); err != nil {
		t.Fatal(err)
	}
	s.until("the allocation is released once the Machine is gone", func() bool { return s.phase(held) == fleetv1.AllocationReleased })
	s.assertReleasedOnce(held, device.Name, quota)
}

// A project recreated under the same name cannot say what the one before it
// held, so nothing is released through it.
func TestNothingIsReleasedThroughARecreatedProject(t *testing.T) {
	t.Parallel()
	s := startStack(t)
	device := s.server(1)
	project := s.project()
	claim, held := s.bindIn(project, "previous")
	s.strip(project.Client, claim)

	s.startManager(project, types.UID(uid(12)))
	s.stays(held, device.Name)
}

// readerFunc answers a live read with one outcome.
type readerFunc struct {
	client.Reader
	get func(context.Context, client.ObjectKey, client.Object) error
}

func (r readerFunc) Get(ctx context.Context, key client.ObjectKey, object client.Object, _ ...client.GetOption) error {
	return r.get(ctx, key, object)
}

// TestNothingIsReleasedUnlessALiveReadShowsTheMachineGone covers a cache that
// no longer shows the Machine while the API server cannot say, or says it is
// still there.
func TestNothingIsReleasedUnlessALiveReadShowsTheMachineGone(t *testing.T) {
	t.Parallel()
	s := startStack(t)
	device := s.server(1)
	handler := s.handler()
	claim, held := s.bind(handler, "cached")
	// A cache that has lost the Machine.
	cache := interceptor.NewClient(s.public.(client.WithWatch), interceptor.Funcs{Get: func(ctx context.Context, c client.WithWatch, key client.ObjectKey, object client.Object, opts ...client.GetOption) error {
		if _, ok := object.(*fleetv1.Machine); ok {
			return apierrors.NewNotFound(fleetv1.GroupVersion.WithResource("machines").GroupResource(), key.Name)
		}
		return c.Get(ctx, key, object, opts...)
	}})
	handler.Public = cache
	unavailable := errors.New("the project is unreachable")
	// A project that does not serve Machines also answers NotFound, without
	// naming one.
	unserved := &apierrors.StatusError{ErrStatus: metav1.Status{Status: metav1.StatusFailure, Code: 404, Reason: metav1.StatusReasonNotFound, Message: "the server could not find the requested resource"}}
	for name, test := range map[string]struct {
		live client.Reader
		want error
	}{
		"the read fails":             {readerFunc{get: func(context.Context, client.ObjectKey, client.Object) error { return unavailable }}, unavailable},
		"Machines are not served":    {readerFunc{get: func(context.Context, client.ObjectKey, client.Object) error { return unserved }}, unserved},
		"the Machine is still there": {s.public, nil},
	} {
		handler.Live = test.live
		out := handler.ReconcileEvent(s.ctx, projectRequest(consumerProject, claim))
		if !errors.Is(out.RetryError, test.want) {
			t.Fatalf("%s: %v, want %v", name, out.RetryError, test.want)
		}
		if phase := s.phase(held); phase != fleetv1.AllocationActive {
			t.Fatalf("%s: the allocation became %s", name, phase)
		}
	}
	handler.Live = nil
	if out := handler.ReconcileEvent(s.ctx, projectRequest(consumerProject, claim)); out.RetryError == nil || s.phase(held) != fleetv1.AllocationActive {
		t.Fatalf("without a live reader: %v, %s", out.RetryError, s.phase(held))
	}
	s.stays(held, device.Name)
}

// A Machine recreated under the same name is another Machine: the one before
// it is released, and the new one is allocated the server it left.
func TestAMachineRecreatedUnderTheNameDoesNotKeepTheEarlierOnesServer(t *testing.T) {
	t.Parallel()
	s := startStack(t)
	quota := &recordedQuota{}
	s.allocator.Quota = quota
	device := s.server(1)
	handler := s.handler()
	claim, held := s.bind(handler, "reused")
	s.stripAndDelete(claim)
	again := s.claim("reused")

	s.settle(handler, claim)
	s.assertReleasedOnce(held, device.Name, quota)
	drive(t, s.ctx, handler, consumerProject, again, 2)
	assertCondition(t, s.get(again), "Bound", metav1.ConditionTrue, "MachineAllocationActive")
}

// A Machine that never reached allocation is deleted as before, and a quota
// claim it was waiting with is taken back, with or without its finalizer.
func TestAWaitingMachinesQuotaIsReleasedWhenItGoes(t *testing.T) {
	t.Parallel()
	s := startStack(t)
	quota := &recordedQuota{}
	s.allocator.Quota = quota
	handler := s.handler()
	kept, stripped := s.claim("waiting"), s.claim("waiting-stripped")
	for _, claim := range []*fleetv1.Machine{kept, stripped} {
		drive(t, s.ctx, handler, consumerProject, claim, 2)
		assertCondition(t, s.get(claim), "Bound", metav1.ConditionFalse, "InsufficientCapacity")
	}
	if left, _ := quota.counts(); left != 2 {
		t.Fatalf("quota claims = %d", left)
	}
	if err := s.public.Delete(s.ctx, s.get(kept)); err != nil {
		t.Fatal(err)
	}
	s.stripAndDelete(stripped)
	for _, claim := range []*fleetv1.Machine{kept, stripped} {
		drive(t, s.ctx, handler, consumerProject, claim, 1)
		if err := s.public.Get(s.ctx, client.ObjectKeyFromObject(claim), &fleetv1.Machine{}); !apierrors.IsNotFound(err) {
			t.Fatalf("%s was not deleted: %v", claim.Name, err)
		}
	}
	if left, released := quota.counts(); left != 0 || released != 2 {
		t.Fatalf("quota claims left = %d, released = %d", left, released)
	}
}

// TestAnEngagedProjectsOrphansAreRetriedOnlyByOneMeans runs the check a
// project's engagement starts over that project's allocations. A release in
// progress is retried without an error, and a failure beside one is returned
// alone: controller-runtime ignores a result that comes with an error.
func TestAnEngagedProjectsOrphansAreRetriedOnlyByOneMeans(t *testing.T) {
	t.Parallel()
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	failed := errors.New("the release failed")
	var checked []string
	machines := manager.HandlerFunc(func(_ context.Context, request manager.ProjectRequest) manager.Outcome {
		checked = append(checked, request.Name)
		switch request.Name {
		case "failing":
			return manager.Outcome{RetryError: failed}
		case "releasing":
			return manager.Outcome{RetryError: errReleasing}
		}
		return manager.Outcome{}
	})
	projects := manager.NewProjects(
		func(context.Context, multicluster.ClusterName) (controller.ProjectIdentity, error) {
			return consumerProject, nil
		},
		func(controller.ProjectIdentity) manager.ProjectVerifier {
			return manager.ProjectVerifierFunc(func(context.Context, controller.ProjectIdentity) error { return nil })
		})
	// The manager is never started, so nothing but the test reconciles.
	mgr, _, err := projectdiscovery.NewManager(&rest.Config{Host: "https://host.example.test"}, multiclustertest.NewProvider(), ctrlmanager.Options{
		Scheme: stagingScheme(t), Cache: manager.ProjectCacheOptions(), Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
		Controller: config.Controller{SkipNameValidation: ptr.To(true)},
	}, projects.Aware)
	if err != nil {
		t.Fatal(err)
	}
	if err := manager.Setup(ctx, mgr, projects, manager.SetupOptions{HandlersFor: func(manager.ProjectBinding) (manager.Handlers, error) {
		return manager.Handlers{Machine: machines, Installation: manager.BlockedHandler, MachineProjector: manager.BlockedHandler, InstallationProjector: manager.BlockedHandler}, nil
	}}); err != nil {
		t.Fatal(err)
	}
	name := multicluster.ClusterName(consumerProject.RouteName)
	if err := projects.Engage(ctx, name, stagingProject(t, consumerProject.RouteName).NewCluster()); err != nil {
		t.Fatal(err)
	}
	for scenario, test := range map[string]struct {
		machines []string
		requeue  bool
		want     error
	}{
		"nothing left":                    {machines: []string{"released"}},
		"in progress":                     {machines: []string{"releasing", "released"}, requeue: true},
		"a failure":                       {machines: []string{"failing"}, want: failed},
		"a failure after one in progress": {machines: []string{"releasing", "failing"}, want: failed},
		"a failure before one":            {machines: []string{"failing", "releasing"}, want: failed},
	} {
		t.Run(scenario, func(t *testing.T) {
			provider := fake.NewClientBuilder().WithScheme(stagingScheme(t))
			for index, machine := range test.machines {
				provider.WithObjects(&fleetv1.MachineAllocation{
					// The list is in name order.
					ObjectMeta: metav1.ObjectMeta{Namespace: providerNamespace, Name: string(rune('a' + index)), Labels: map[string]string{
						fleetv1.LabelConsumerUID: string(consumerProject.UID), fleetv1.LabelMachineUID: uid(700 + index)}},
					Spec: fleetv1.MachineAllocationSpec{ConsumerRef: tenancy.Project(consumerProject.RouteName), MachineRef: fleetv1.AllocatedMachineReference{Namespace: "default", Name: machine}},
				})
			}
			checked = nil
			check := orphans{projects: projects, allocator: &allocation.Allocator{Namespace: providerNamespace, Provider: provider.Build()}}
			result, err := check.Reconcile(ctx, orphanRequest{Project: name})
			if !errors.Is(err, test.want) || result != (reconcile.Result{Requeue: test.requeue}) {
				t.Fatalf("result = %+v, %v; want Requeue %t, %v", result, err, test.requeue, test.want)
			}
			if !slices.Equal(checked, test.machines) {
				t.Fatalf("checked %v; want every orphan, %v", checked, test.machines)
			}
		})
	}
}
