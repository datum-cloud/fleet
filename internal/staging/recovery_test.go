package staging

import (
	"context"
	"errors"
	"testing"
	"time"

	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	ctrl "sigs.k8s.io/controller-runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	ctrlcluster "sigs.k8s.io/controller-runtime/pkg/cluster"
	"sigs.k8s.io/controller-runtime/pkg/config"
	metricsserver "sigs.k8s.io/controller-runtime/pkg/metrics/server"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"

	"go.datum.net/fleet/internal/allocation"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/controller"
	"go.datum.net/fleet/internal/manager"
	"go.datum.net/fleet/internal/tenancy"
)

// startRecoverer runs the recoverer as the manager wires it, with the release
// controller's cache apart from the provider's.
func (s *stack) startRecoverer() {
	s.t.Helper()
	mgr, err := ctrl.NewManager(s.config, ctrl.Options{Scheme: stackScheme(s.t), Metrics: metricsserver.Options{BindAddress: "0"}, HealthProbeBindAddress: "0",
		Controller: config.Controller{SkipNameValidation: ptr.To(true)}})
	if err != nil {
		s.t.Fatal(err)
	}
	clusters := make([]ctrlcluster.Cluster, 2)
	for index := range clusters {
		if clusters[index], err = ctrlcluster.New(s.config, func(options *ctrlcluster.Options) { options.Scheme = stackScheme(s.t) }); err != nil {
			s.t.Fatal(err)
		}
	}
	if err := mgr.Add(clusters[0]); err != nil {
		s.t.Fatal(err)
	}
	if err := SetupRecovery(s.ctx, mgr, clusters[0], clusters[1], s.allocator, &Departures{}); err != nil {
		s.t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(s.ctx)
	done := make(chan error, 1)
	go func() { done <- mgr.Start(ctx) }()
	s.t.Cleanup(func() {
		cancel()
		if err := <-done; err != nil {
			s.t.Errorf("recoverer manager: %v", err)
		}
	})
}

// eventually polls without a coordinator pass, so only a controller's watches
// can make done hold.
func (s *stack) eventually(what string, done func() bool) {
	s.t.Helper()
	deadline := time.Now().Add(30 * time.Second)
	for !done() {
		if time.Now().After(deadline) {
			s.t.Fatalf("timed out waiting until %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// boundAllocation binds a Machine and returns its allocation.
func (s *stack) boundAllocation(name string) *fleetv1.MachineAllocation {
	s.t.Helper()
	claim := s.claim(name)
	drive(s.t, s.ctx, s.handler(), consumerProject, claim, 2)
	record, err := s.allocator.Get(s.ctx, machineIdentity(consumerProject, claim))
	if err != nil || record == nil || record.Status.Phase != fleetv1.AllocationActive {
		s.t.Fatalf("allocation = %+v, %v", record, err)
	}
	return record
}

// endAllocation marks the allocation Released under a custody claim that
// still holds its server, as a claim that landed after its release ended
// does. moved also moves the fence, as an admitted operation does.
func (s *stack) endAllocation(record *fleetv1.MachineAllocation, moved bool) {
	s.t.Helper()
	if moved {
		state := s.custody(record.Spec.DeviceRef.Name)
		state.Spec.Fence++
		if err := s.admin.Update(s.ctx, state); err != nil {
			s.t.Fatal(err)
		}
	}
	current := &fleetv1.MachineAllocation{}
	if err := s.admin.Get(s.ctx, client.ObjectKeyFromObject(record), current); err != nil {
		s.t.Fatal(err)
	}
	current.Status.Phase = fleetv1.AllocationReleased
	if err := s.admin.Status().Update(s.ctx, current); err != nil {
		s.t.Fatal(err)
	}
}

// TestTheReclaimerUndoesALateClaim ends an allocation whose claim still holds
// the server. From watches alone, the reclaimer gives back a server nothing ran
// on since the claim, and keeps one whose fence moved.
func TestTheReclaimerUndoesALateClaim(t *testing.T) {
	s := startStack(t)
	clean, used := s.server(1), s.server(2)
	first := s.boundAllocation("first")
	second := s.boundAllocation("second")
	if first.Spec.DeviceRef.Name == second.Spec.DeviceRef.Name {
		t.Fatal("the fixture bound one server twice")
	}
	byDevice := map[string]*fleetv1.MachineAllocation{first.Spec.DeviceRef.Name: first, second.Spec.DeviceRef.Name: second}
	s.startReclaimer()
	s.endAllocation(byDevice[used.Name], true)
	s.endAllocation(byDevice[clean.Name], false)
	s.eventually("the reclaimer gives back the server nothing ran on", func() bool { return s.custody(clean.Name).Spec.Holder.Type == ops.HolderNone })
	time.Sleep(time.Second)
	if holder := s.custody(used.Name).Spec.Holder; holder.Type != ops.HolderAllocation || holder.AllocationRef.Name != byDevice[used.Name].Name {
		t.Fatalf("a server whose fence moved was given back: %+v", holder)
	}
}

// TestARecoveryRunsFromWatches recovers a server held for an ended allocation
// with only the recoverer's watches and the coordinator's passes.
func TestARecoveryRunsFromWatches(t *testing.T) {
	s := startStack(t)
	device := s.server(1)
	record := s.boundAllocation("stranded")
	s.endAllocation(record, true)
	s.startRecoverer()
	state := s.custody(device.Name)
	recovery := &ops.DeviceReleaseRecovery{
		ObjectMeta: metav1.ObjectMeta{Name: "recovery-from-watches", Namespace: providerNamespace, Labels: map[string]string{ops.LabelDeviceUID: string(device.UID)}},
		Spec: ops.DeviceReleaseRecoverySpec{
			OperationEnvelope: ops.OperationEnvelope{Creator: ops.Creator{Username: "operator@example.com"}, DeviceRef: ops.DeviceReference{Name: device.Name},
				Authority: ops.Authority{ServiceRequest: &ops.ServiceRequest{Reason: "synthetic recovery"}}},
			ExpectedSystemUUID: device.Spec.Identity.SystemUUID, AllocationRef: ops.LocalReference{Name: record.Name},
			ExpectedHolder: state.Spec.Holder.Type, ExpectedFence: state.Spec.Fence,
		},
	}
	s.create(recovery)
	s.until("the recovery succeeds", func() bool {
		if err := s.admin.Get(s.ctx, client.ObjectKeyFromObject(recovery), recovery); err != nil {
			t.Fatal(err)
		}
		if phase := recovery.Status.Phase; phase == ops.RecoveryFailed || phase == ops.RecoveryCancelled {
			t.Fatalf("recovery = %+v", recovery.Status)
		}
		return recovery.Status.Phase == ops.RecoverySucceeded && len(recovery.Finalizers) == 0
	})
	if state := s.custody(device.Name); !allocation.Free(state, device) {
		t.Fatalf("custody = %+v", state.Spec)
	}
}

// TestARecoveredMachineIsNeverBoundAgain marks a bound Machine's allocation as
// a staff recovery does. The Machine says its server is gone, without why, and
// keeps saying so.
func TestARecoveredMachineIsNeverBoundAgain(t *testing.T) {
	s := startStack(t)
	s.number(s.server(1).Name, numbered...)
	claim := s.claim("recovered")
	handler := s.handler()
	drive(t, s.ctx, handler, consumerProject, claim, 2)
	assertAddresses(t, s.get(claim), numberedMachine)
	record, err := s.allocator.Get(s.ctx, machineIdentity(consumerProject, claim))
	if err != nil || record == nil {
		t.Fatalf("allocation = %v, %v", record, err)
	}
	apiMeta.SetStatusCondition(&record.Status.Conditions, metav1.Condition{Type: allocation.ConditionRecovered, Status: metav1.ConditionTrue, Reason: allocation.ReasonStaffRecovery, Message: "synthetic"})
	if err := s.admin.Status().Update(s.ctx, record); err != nil {
		t.Fatal(err)
	}
	drive(t, s.ctx, handler, consumerProject, claim, 2)
	got := s.get(claim)
	for _, kind := range []string{"Bound", "Ready"} {
		assertCondition(t, got, kind, metav1.ConditionFalse, allocation.ReasonRecoveredByStaff)
		if condition := apiMeta.FindStatusCondition(got.Status.Conditions, kind); condition.Message != recoveringMessage {
			t.Fatalf("%s message = %q", kind, condition.Message)
		}
	}
	if got.Status.AllocatedHardware != nil {
		t.Fatalf("a recovered Machine holds hardware: %+v", got.Status.AllocatedHardware)
	}
	assertAddresses(t, got, nil)
}

// TestARecoveryReadsTheMachineLive asks the consumer's control plane, not a
// cache, whether a Machine asks for its release, and only through the
// project incarnation the allocation records.
func TestARecoveryReadsTheMachineLive(t *testing.T) {
	ctx := context.Background()
	owner := allocation.Machine{Consumer: tenancy.Project(consumerProject.RouteName), ConsumerUID: consumerProject.UID, Namespace: "default", Name: "machine-1", UID: types.UID(uid(601))}
	machine := func(id types.UID, finalizers ...string) *fleetv1.Machine {
		return &fleetv1.Machine{ObjectMeta: metav1.ObjectMeta{Namespace: owner.Namespace, Name: owner.Name, UID: id, Finalizers: finalizers}}
	}
	deleting := machine(owner.UID, "example.com/hold")
	deleting.DeletionTimestamp = ptr.To(metav1.Now())
	unreachable := interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
		return errors.New("synthetic unreachable control plane")
	}}
	for _, test := range []struct {
		name      string
		objects   []client.Object
		funcs     *interceptor.Funcs
		project   *controller.ProjectIdentity
		unbound   bool
		requested bool
		unknown   bool
	}{
		{name: "live", objects: []client.Object{machine(owner.UID)}},
		{name: "gone", requested: true},
		{name: "recreated", objects: []client.Object{machine(types.UID(uid(602)))}, requested: true},
		{name: "deleting", objects: []client.Object{deleting}, requested: true},
		{name: "unreadable", objects: []client.Object{machine(owner.UID)}, funcs: &unreachable, unknown: true},
		{name: "not engaged", unbound: true, unknown: true},
		{name: "another incarnation", project: &controller.ProjectIdentity{AuthorityID: consumerProject.AuthorityID, RouteName: consumerProject.RouteName, UID: types.UID(uid(12))}, unknown: true},
	} {
		t.Run(test.name, func(t *testing.T) {
			builder := fake.NewClientBuilder().WithScheme(stackScheme(t)).WithObjects(test.objects...)
			if test.funcs != nil {
				builder = builder.WithInterceptorFuncs(*test.funcs)
			}
			var binding *manager.ProjectBinding
			if !test.unbound {
				project := consumerProject
				if test.project != nil {
					project = *test.project
				}
				binding = &manager.ProjectBinding{ClusterName: multicluster.ClusterName(project.RouteName), Project: project, Live: builder.Build()}
			}
			requested, err := machineReleased(ctx, binding, owner)
			if requested != test.requested || (err != nil) != test.unknown {
				t.Fatalf("released = %v, %v; want %v, unknown %v", requested, err, test.requested, test.unknown)
			}
		})
	}
	if _, err := MachineReleases(nil)(ctx, owner); err == nil {
		t.Fatal("a reader with no projects told")
	}
}
