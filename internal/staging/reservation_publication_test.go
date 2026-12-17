package staging

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"testing"

	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/event"
	"sigs.k8s.io/multicluster-runtime/pkg/multicluster"

	providerv1 "go.datum.net/fleet/internal/api/provider/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/controller"
	"go.datum.net/fleet/internal/tenancy"
)

// reservedCatalog is a provider project with a reserved-only offering,
// dedicated (small, over pool=dedicated), the ordinary catalog, and one
// capacity in the pool reserved for reservedFor, unreserved when empty.
func reservedCatalog(t *testing.T, reservedFor string, assignments ...*providerv1.MachineOfferingAssignment) client.Client {
	t.Helper()
	dedicated := catalogOffering("dedicated", false, "small")
	dedicated.Spec.Capacity.ReservedOnly = true
	dedicated.Spec.Capacity.MachineCapacities.Selector = metav1.LabelSelector{MatchLabels: map[string]string{"pool": "dedicated"}}
	objects := []client.Object{
		dedicated, catalogOffering("standard", true, "small", "large"),
		sourceProfile("small", 8), sourceProfile("large", 32),
		poolCapacity("capacity-1", "dedicated", reservedFor),
	}
	for _, a := range assignments {
		objects = append(objects, a)
	}
	return fake.NewClientBuilder().WithScheme(catalogScheme(t)).WithObjects(objects...).
		WithStatusSubresource(&providerv1.MachineOffering{}, &providerv1.MachineOfferingAssignment{}).Build()
}

func poolCapacity(name, pool, reservedFor string) *fleetv1.MachineCapacity {
	capacity := &fleetv1.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Namespace: "fleet-provider", Name: name, Labels: map[string]string{"pool": pool}}, Spec: fleetv1.MachineCapacitySpec{DeviceClaimRef: fleetv1.LocalReference{Name: name}, DeviceRef: &fleetv1.LocalReference{Name: name}, AllocationPolicy: "Enabled"}}
	if reservedFor != "" {
		reference := tenancy.Project(reservedFor)
		capacity.Spec.ReservedFor = &reference
	}
	return capacity
}

// setReservation reserves the capacity for project, or clears it.
func setReservation(t *testing.T, provider client.Client, name, project string) {
	t.Helper()
	capacity := &fleetv1.MachineCapacity{}
	if err := provider.Get(context.Background(), client.ObjectKey{Namespace: "fleet-provider", Name: name}, capacity); err != nil {
		t.Fatal(err)
	}
	capacity.Spec.ReservedFor = nil
	if project != "" {
		reference := tenancy.Project(project)
		capacity.Spec.ReservedFor = &reference
	}
	if err := provider.Update(context.Background(), capacity); err != nil {
		t.Fatal(err)
	}
}

func hasClass(t *testing.T, c client.Client, name string) bool {
	t.Helper()
	_, found := catalogOf(t, c).classes[name]
	return found
}

// A reservation publishes the reserved-only class and its profiles into its
// project only; moving it moves the class; clearing it prunes the class and
// the profile copies no other grant needs.
func TestAReservationPublishesMovesAndPrunesTheReservedOnlyClass(t *testing.T) {
	provider := reservedCatalog(t, consumerA.RouteName)
	a, b := consumerCatalog(t), consumerCatalog(t)
	publishFor(t, provider, a, consumerA)
	publishFor(t, provider, b, consumerB)
	if view := catalogOf(t, a); !reflect.DeepEqual(view.classes, map[string][]string{"dedicated": {"small"}}) || !reflect.DeepEqual(view.profiles, []string{"small"}) {
		t.Fatalf("reserved project catalog = %+v", view)
	}
	if published(t, b) != 0 {
		t.Fatalf("a project without a reservation holds %+v", catalogOf(t, b))
	}

	setReservation(t, provider, "capacity-1", consumerB.RouteName)
	publishFor(t, provider, a, consumerA)
	publishFor(t, provider, b, consumerB)
	if published(t, a) != 0 || !hasClass(t, b, "dedicated") {
		t.Fatalf("after the move: a = %+v, b = %+v", catalogOf(t, a), catalogOf(t, b))
	}

	setReservation(t, provider, "capacity-1", "")
	publishFor(t, provider, b, consumerB)
	if published(t, b) != 0 {
		t.Fatalf("after the release b holds %+v", catalogOf(t, b))
	}
}

// An explicit assignment of a reserved-only offering shows the class before
// any reservation, and keeps it when the reservation goes; a suspended one
// does not remove what a reservation grants.
func TestAssignmentsAndReservationsGrantTheReservedOnlyClassTogether(t *testing.T) {
	provider := reservedCatalog(t, "", assigned("early", "dedicated", consumerA.RouteName, nil), assigned("paused", "dedicated", consumerB.RouteName, nil))
	setState(t, provider, "paused", providerv1.AssignmentSuspended)
	a, b := consumerCatalog(t), consumerCatalog(t)
	publishFor(t, provider, a, consumerA)
	publishFor(t, provider, b, consumerB)
	if !hasClass(t, a, "dedicated") || published(t, b) != 0 {
		t.Fatalf("before any reservation: a = %+v, b = %+v", catalogOf(t, a), catalogOf(t, b))
	}
	setReservation(t, provider, "capacity-1", consumerB.RouteName)
	publishFor(t, provider, b, consumerB)
	if !hasClass(t, b, "dedicated") {
		t.Fatal("a suspended assignment hid the class a reservation grants")
	}
	setReservation(t, provider, "capacity-1", "")
	publishFor(t, provider, a, consumerA)
	if !hasClass(t, a, "dedicated") {
		t.Fatal("releasing a reservation pruned a class an assignment still grants")
	}
}

// Taking the reserved server off sale prunes the class from its project and
// from the offering's status, and putting it back on sale publishes it
// again. While the project's Machine holds the server the class stays, until
// the Machine's allocation is Released.
func TestAServerTakenOffSaleWithdrawsTheClassUnlessAMachineHoldsIt(t *testing.T) {
	ctx := context.Background()
	provider := reservedCatalog(t, consumerA.RouteName)
	runtime, a := engaged(t, consumerA)
	projects := lookup{"consumer-a": runtime}
	expect := func(when string, want bool) {
		t.Helper()
		publishFor(t, provider, a, consumerA)
		grants := reconcileOffering(t, provider, projects, "dedicated").Status.Reservations
		if hasClass(t, a, "dedicated") != want || (len(grants) == 1) != want {
			t.Fatalf("%s: catalog = %+v, offering status = %+v; want granted %v", when, catalogOf(t, a), grants, want)
		}
	}
	sell := func(policy string) {
		t.Helper()
		capacity := &fleetv1.MachineCapacity{}
		if err := provider.Get(ctx, client.ObjectKey{Namespace: "fleet-provider", Name: "capacity-1"}, capacity); err != nil {
			t.Fatal(err)
		}
		capacity.Spec.AllocationPolicy = policy
		if err := provider.Update(ctx, capacity); err != nil {
			t.Fatal(err)
		}
	}
	expect("on sale", true)
	sell("Disabled")
	expect("off sale", false)
	sell("Enabled")
	expect("on sale again", true)

	held := dedicatedHold("allocation-1", consumerA)
	if err := provider.Create(ctx, held); err != nil {
		t.Fatal(err)
	}
	sell("Disabled")
	expect("off sale under a Machine", true)
	held.Status.Phase = fleetv1.AllocationReleased
	if err := provider.Update(ctx, held); err != nil {
		t.Fatal(err)
	}
	expect("off sale and Released", false)
}

// dedicatedHold is project's Active allocation of capacity-1 made through
// the reserved-only offering.
func dedicatedHold(name string, project controller.ProjectIdentity) *fleetv1.MachineAllocation {
	return &fleetv1.MachineAllocation{ObjectMeta: metav1.ObjectMeta{Namespace: "fleet-provider", Name: name, Labels: map[string]string{fleetv1.LabelConsumerUID: string(project.UID)}}, Spec: fleetv1.MachineAllocationSpec{
		ConsumerRef: tenancy.Project(project.RouteName), MachineCapacityRef: fleetv1.NamespacedReference{Namespace: "fleet-provider", Name: "capacity-1"}, ReservedOnly: true,
		Accepted: fleetv1.AcceptedContract{MachineOfferingRef: fleetv1.ContentReference{Name: "dedicated"}},
	}, Status: fleetv1.MachineAllocationStatus{Phase: fleetv1.AllocationActive}}
}

// Allocation events request publication only when an allocation made through
// a reserved-only offering appears, goes or is Released, and only for the
// engaged consumer project whose Machine holds it.
func TestHoldingChangesRequestTheProjectThatHoldsTheServer(t *testing.T) {
	a, _ := engaged(t, consumerA)
	p, _ := engaged(t, catalogProvider)
	projects := lookup{"consumer-a": a, multicluster.ClusterName(catalogProvider.RouteName): p}
	active := dedicatedHold("allocation-1", consumerA)
	edited := func(edit func(*fleetv1.MachineAllocation)) *fleetv1.MachineAllocation {
		next := active.DeepCopyObject().(*fleetv1.MachineAllocation)
		edit(next)
		return next
	}
	releasing := edited(func(a *fleetv1.MachineAllocation) { a.Status.Phase = fleetv1.AllocationReleasing })
	released := edited(func(a *fleetv1.MachineAllocation) { a.Status.Phase = fleetv1.AllocationReleased })
	ordinary := edited(func(a *fleetv1.MachineAllocation) { a.Spec.ReservedOnly = false })
	if holdingChange.Update(event.UpdateEvent{ObjectOld: active, ObjectNew: releasing}) || !holdingChange.Update(event.UpdateEvent{ObjectOld: releasing, ObjectNew: released}) {
		t.Fatal("only the Released phase is admitted")
	}
	for _, tc := range []struct {
		name     string
		object   *fleetv1.MachineAllocation
		admitted bool
	}{{"active", active, true}, {"released", released, false}, {"ordinary", ordinary, false}} {
		if holdingChange.Create(event.CreateEvent{Object: tc.object}) != tc.admitted || holdingChange.Delete(event.DeleteEvent{Object: tc.object}) != tc.admitted {
			t.Fatalf("%s: created or deleted is not admitted = %v", tc.name, tc.admitted)
		}
	}
	if got := clusters(holdingPublicationRequests(projects, catalogProvider, released)); !equalStrings(got, []string{"consumer-a"}) {
		t.Fatalf("requests = %v", got)
	}
	for _, project := range []controller.ProjectIdentity{{RouteName: "consumer-c", UID: "consumer-c-uid"}, catalogProvider} {
		if got := holdingPublicationRequests(projects, catalogProvider, dedicatedHold("allocation-1", project)); len(got) != 0 {
			t.Fatalf("an allocation of %s requested %v", project.RouteName, clusters(got))
		}
	}
}

// Capacity events request publication only when a reservation, whether it
// counts, or the pool labels change, for the project that lost the reservation and the one that
// gained it, and never for an unengaged project or the provider.
func TestReservationChangesRequestTheProjectsTheyMove(t *testing.T) {
	a, _ := engaged(t, consumerA)
	b, _ := engaged(t, consumerB)
	p, _ := engaged(t, catalogProvider)
	projects := lookup{"consumer-a": a, "consumer-b": b, multicluster.ClusterName(catalogProvider.RouteName): p}
	forA, forB := poolCapacity("capacity-1", "dedicated", consumerA.RouteName), poolCapacity("capacity-1", "dedicated", consumerB.RouteName)
	unreserved := poolCapacity("capacity-1", "dedicated", "")
	relabelled := forA.DeepCopyObject().(*fleetv1.MachineCapacity)
	relabelled.Labels["pool"] = "shared"
	statusOnly := forA.DeepCopyObject().(*fleetv1.MachineCapacity)
	statusOnly.Status.Conditions = []metav1.Condition{{Type: "Available", Status: metav1.ConditionTrue}}
	disabled := forA.DeepCopyObject().(*fleetv1.MachineCapacity)
	disabled.Spec.AllocationPolicy = "Disabled"
	adopted := disabled.DeepCopyObject().(*fleetv1.MachineCapacity)
	adopted.Spec.Adoption = &fleetv1.MachineAdoption{}
	deleting := forA.DeepCopyObject().(*fleetv1.MachineCapacity)
	now := metav1.Now()
	deleting.DeletionTimestamp = &now
	unreservedDisabled := unreserved.DeepCopyObject().(*fleetv1.MachineCapacity)
	unreservedDisabled.Spec.AllocationPolicy = "Disabled"
	cleaning := forA.DeepCopyObject().(*fleetv1.MachineCapacity)
	cleaning.Spec.CleaningPolicyRef.Name = "another"
	unreservedRelabelled := unreserved.DeepCopyObject().(*fleetv1.MachineCapacity)
	unreservedRelabelled.Labels["pool"] = "shared"

	for _, tc := range []struct {
		name     string
		old, new *fleetv1.MachineCapacity
		admitted bool
		want     []string
	}{
		{"moved", forA, forB, true, []string{"consumer-a", "consumer-b"}},
		{"released", forA, unreserved, true, []string{"consumer-a"}},
		{"reserved", unreserved, forB, true, []string{"consumer-b"}},
		{"relabelled", forA, relabelled, true, []string{"consumer-a"}},
		{"status only", forA, statusOnly, false, nil},
		{"taken off sale", forA, disabled, true, []string{"consumer-a"}},
		{"put on sale", disabled, forA, true, []string{"consumer-a"}},
		{"adopted", disabled, adopted, true, []string{"consumer-a"}},
		{"being deleted", forA, deleting, true, []string{"consumer-a"}},
		{"another cleaning policy", forA, cleaning, false, nil},
		{"unreserved and taken off sale", unreserved, unreservedDisabled, false, nil},
		{"unreserved relabelled", unreserved, unreservedRelabelled, false, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := reservationChange.Update(event.UpdateEvent{ObjectOld: tc.old, ObjectNew: tc.new}); got != tc.admitted {
				t.Fatalf("admitted = %v, want %v", got, tc.admitted)
			}
			if !tc.admitted {
				return
			}
			// The handler maps the old and the new object and enqueues each
			// request once.
			requests := append(reservationPublicationRequests(projects, catalogProvider, tc.old), reservationPublicationRequests(projects, catalogProvider, tc.new)...)
			if got := slices.Compact(clusters(requests)); !equalStrings(got, tc.want) {
				t.Fatalf("requests = %v, want %v", got, tc.want)
			}
		})
	}
	if !reservationChange.Create(event.CreateEvent{Object: forA}) || reservationChange.Create(event.CreateEvent{Object: unreserved}) || !reservationChange.Delete(event.DeleteEvent{Object: forA}) || reservationChange.Delete(event.DeleteEvent{Object: unreserved}) {
		t.Fatal("only a reserved capacity's creation or deletion is admitted")
	}
	for _, project := range []string{"consumer-c", catalogProvider.RouteName} {
		if got := reservationPublicationRequests(projects, catalogProvider, poolCapacity("capacity-1", "dedicated", project)); len(got) != 0 {
			t.Fatalf("a reservation for %s requested %v", project, clusters(got))
		}
	}
	namespaced := poolCapacity("capacity-1", "dedicated", "")
	reference := tenancy.Namespace("consumer-a")
	namespaced.Spec.ReservedFor = &reference
	if got := reservationPublicationRequests(projects, catalogProvider, namespaced); len(got) != 0 {
		t.Fatalf("a Namespace reservation requested %v", clusters(got))
	}
}

func reconcileOffering(t *testing.T, provider client.Client, projects lookup, name string, expected ...error) *providerv1.MachineOffering {
	t.Helper()
	_, err := (OfferingStatus{Projects: projects, Provider: provider, ProviderProject: catalogProvider}).Reconcile(context.Background(), OfferingRequest{Name: name})
	checkReconcileError(t, err, expected)
	current := &providerv1.MachineOffering{}
	if err := provider.Get(context.Background(), client.ObjectKey{Name: name}, current); err != nil {
		t.Fatal(err)
	}
	return current
}

// The offering status lists each project a reserved-only offering reaches
// through reservations and whether its catalog holds the class; an
// unengaged project is listed as such, and an ordinary offering lists none.
func TestOfferingStatusListsTheProjectsReservationsReach(t *testing.T) {
	provider := reservedCatalog(t, consumerA.RouteName)
	if err := provider.Create(context.Background(), poolCapacity("capacity-2", "dedicated", "consumer-c")); err != nil {
		t.Fatal(err)
	}
	if err := provider.Create(context.Background(), poolCapacity("capacity-3", "shared", consumerB.RouteName)); err != nil {
		t.Fatal(err)
	}
	a, aClient := engaged(t, consumerA)
	b, _ := engaged(t, consumerB)
	projects := lookup{"consumer-a": a, "consumer-b": b}

	pending := reconcileOffering(t, provider, projects, "dedicated")
	want := []providerv1.ReservationGrant{
		{Project: "consumer-a", Published: metav1.ConditionFalse, Reason: reasonPublicationPending},
		{Project: "consumer-c", Published: metav1.ConditionFalse, Reason: reasonNotEngaged},
	}
	if !reflect.DeepEqual(pending.Status.Reservations, want) || pending.Status.ObservedGeneration != pending.Generation {
		t.Fatalf("status = %+v", pending.Status)
	}
	publishFor(t, provider, aClient, consumerA)
	done := reconcileOffering(t, provider, projects, "dedicated")
	want[0] = providerv1.ReservationGrant{Project: "consumer-a", Published: metav1.ConditionTrue, Reason: reasonPublished}
	if !reflect.DeepEqual(done.Status.Reservations, want) {
		t.Fatalf("status = %+v", done.Status)
	}
	if ordinary := reconcileOffering(t, provider, projects, "standard"); len(ordinary.Status.Reservations) != 0 {
		t.Fatalf("an ordinary offering lists %+v", ordinary.Status.Reservations)
	}

	// Releasing every reservation empties the list.
	setReservation(t, provider, "capacity-1", "")
	setReservation(t, provider, "capacity-2", "")
	if cleared := reconcileOffering(t, provider, projects, "dedicated"); len(cleared.Status.Reservations) != 0 {
		t.Fatalf("status after release = %+v", cleared.Status)
	}
}

func TestCatalogDeliveryWaitsForCurrentOfferingAccess(t *testing.T) {
	ctx := context.Background()
	provider := reservedCatalog(t, consumerA.RouteName, assigned("grant", "dedicated", consumerA.RouteName, []string{"small"}))
	runtime, consumer := engaged(t, consumerA)
	projects := lookup{"consumer-a": runtime}
	publishFor(t, provider, consumer, consumerA)
	check := func(status metav1.ConditionStatus, reason string) {
		t.Helper()
		assertAssignment(t, reconcileAssignment(t, provider, projects, "grant"), providerv1.ConditionPublished, status, reason)
		grants := reconcileOffering(t, provider, projects, "dedicated").Status.Reservations
		if len(grants) != 1 || grants[0].Published != status || grants[0].Reason != reason {
			t.Fatalf("reservation delivery = %+v; want %s/%s", grants, status, reason)
		}
	}
	check(metav1.ConditionTrue, reasonPublished)
	key := client.ObjectKey{Name: "dedicated"}
	offered := &providerv1.MachineOffering{}
	if err := provider.Get(ctx, key, offered); err != nil {
		t.Fatal(err)
	}
	offered.Generation++
	if err := provider.Update(ctx, offered); err != nil {
		t.Fatal(err)
	}
	check(metav1.ConditionFalse, reasonPublicationPending)
	publishFor(t, provider, consumer, consumerA)
	check(metav1.ConditionTrue, reasonPublished)
	if err := provider.Get(ctx, key, offered); err != nil {
		t.Fatal(err)
	}
	offered.Generation++
	offered.Spec.Access.PowerControl = !offered.Spec.Access.PowerControl
	if err := provider.Update(ctx, offered); err != nil {
		t.Fatal(err)
	}
	check(metav1.ConditionFalse, reasonPublicationPending)
	class := &fleetv1.MachineClass{}
	if err := consumer.Get(ctx, key, class); err != nil {
		t.Fatal(err)
	}
	revision, err := publicationRevision(catalogProvider, offered, *class.Status.ResolvedClass)
	if err != nil {
		t.Fatal(err)
	}
	class.Status.EvaluatedRevision = revision
	if err := consumer.Status().Update(ctx, class); err != nil {
		t.Fatal(err)
	}
	check(metav1.ConditionFalse, reasonPublicationPending)
	publishFor(t, provider, consumer, consumerA)
	check(metav1.ConditionTrue, reasonPublished)
}

// An unreadable catalog is Unknown, never Published, and unreadable
// reservations write nothing and are retried.
func TestOfferingStatusIsUnknownWithoutEvidence(t *testing.T) {
	provider := reservedCatalog(t, consumerA.RouteName)
	unreadable := errors.New("catalog unreadable")
	refused := fake.NewClientBuilder().WithScheme(catalogScheme(t)).WithInterceptorFuncs(interceptor.Funcs{Get: func(context.Context, client.WithWatch, client.ObjectKey, client.Object, ...client.GetOption) error {
		return unreadable
	}}).Build()
	a, _ := engaged(t, consumerA)
	a.Binding.Client = refused
	got := reconcileOffering(t, provider, lookup{"consumer-a": a}, "dedicated", unreadable)
	if want := []providerv1.ReservationGrant{{Project: "consumer-a", Published: metav1.ConditionUnknown, Reason: reasonDeliveryUnknown}}; !reflect.DeepEqual(got.Status.Reservations, want) {
		t.Fatalf("status = %+v", got.Status)
	}

	listErr := errors.New("capacity list refused")
	failing := interceptor.NewClient(provider.(client.WithWatch), interceptor.Funcs{List: func(ctx context.Context, c client.WithWatch, list client.ObjectList, opts ...client.ListOption) error {
		if _, ok := list.(*fleetv1.MachineCapacityList); ok {
			return listErr
		}
		return c.List(ctx, list, opts...)
	}})
	if _, err := (OfferingStatus{Projects: lookup{"consumer-a": a}, Provider: failing, ProviderProject: catalogProvider}).Reconcile(context.Background(), OfferingRequest{Name: "dedicated"}); !errors.Is(err, listErr) {
		t.Fatalf("reconcile = %v, want the list error returned for retry", err)
	}
	if err := (&Publisher{Consumer: consumerCatalog(t), Provider: failing, ProviderProject: catalogProvider, Project: consumerA}).Reconcile(context.Background()); !errors.Is(err, listErr) {
		t.Fatalf("publish = %v, want the list error returned for retry, never a prune", err)
	}
}
