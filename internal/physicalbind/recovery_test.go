package physicalbind

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"go.datum.net/fleet/internal/allocation"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	providerapi "go.datum.net/fleet/internal/api/provider/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	capacityregistration "go.datum.net/fleet/internal/capacity"
	"go.datum.net/fleet/internal/controller"
	"go.datum.net/fleet/internal/manager"
	"go.datum.net/fleet/internal/milo"
	"go.datum.net/fleet/internal/registration"
	"go.datum.net/fleet/internal/staging"
	"go.datum.net/fleet/internal/tenancy"
	iam "go.miloapis.com/milo/pkg/apis/iam/v1alpha1"
	quota "go.miloapis.com/milo/pkg/apis/quota/v1alpha1"
	services "go.miloapis.com/service-catalog/api/v1alpha1"
	admissionv1 "k8s.io/api/admission/v1"
	authentication "k8s.io/api/authentication/v1"
	authorization "k8s.io/api/authorization/v1"
	core "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/utils/ptr"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

func TestPhysicalBindRecoversExactSelection(t *testing.T) {
	ctx := t.Context()
	scheme := runtime.NewScheme()
	for _, add := range []func(*runtime.Scheme) error{core.AddToScheme, metal.AddToScheme, providerapi.AddToScheme, inventory.AddToScheme, ops.AddToScheme, services.AddToScheme, quota.AddToScheme} {
		if err := add(scheme); err != nil {
			t.Fatal(err)
		}
	}
	provider := controller.ProjectIdentity{AuthorityID: "authority", RouteName: "provider", UID: "provider-uid"}
	consumer := controller.ProjectIdentity{AuthorityID: "authority", RouteName: "customer", UID: "customer-uid"}
	reserved := tenancy.Project(consumer.RouteName)
	meta := func(ns, name string) metav1.ObjectMeta {
		return metav1.ObjectMeta{Namespace: ns, Name: name, UID: types.UID("uid-" + name), Generation: 1}
	}
	ref := func(name string) metal.LocalReference { return metal.LocalReference{Name: name} }
	device := &inventory.Device{ObjectMeta: meta("assets", "server")}
	custody := &ops.DeviceCustody{ObjectMeta: meta("assets", "server"), Spec: ops.DeviceCustodySpec{DeviceRef: ops.DeviceReference{Name: device.Name}, Fence: 9, Holder: ops.Holder{Type: ops.HolderNone}}}
	custody.UID = "custody-uid"
	custody.Labels = map[string]string{ops.LabelDeviceUID: string(device.UID)}
	location := ref("west")
	capacity := &metal.MachineCapacity{ObjectMeta: meta("assets", "capacity"), Spec: metal.MachineCapacitySpec{ReservedFor: &reserved, AllocationPolicy: "Enabled", LocationRef: &location, DeviceRef: ref(device.Name)}}
	profile := &metal.MachineProfile{ObjectMeta: meta("", "profile")}
	offered := &providerapi.MachineOffering{ObjectMeta: meta("", "class"), Spec: providerapi.MachineOfferingSpec{ProfilePolicy: metal.ProfilePolicy{AllowedProfiles: []metal.LocalReference{ref(profile.Name)}}, Capacity: providerapi.CapacityPolicy{ReservedOnly: true, MachineCapacities: providerapi.MachineSelector{Namespace: "assets"}}}}
	providerAPI := fake.NewClientBuilder().WithScheme(scheme).WithObjects(device, custody, capacity, profile, offered).Build()
	entitlement := &services.ServiceEntitlement{ObjectMeta: meta("", milo.EntitlementName), Spec: services.ServiceEntitlementSpec{ServiceRef: services.ServiceRef{Name: milo.EntitlementName}}, Status: services.ServiceEntitlementStatus{ServiceName: milo.ServiceName, Phase: services.EntitlementPhaseActive, ObservedGeneration: 1, Conditions: []metav1.Condition{{Type: services.ConditionTypeReady, Status: metav1.ConditionTrue, ObservedGeneration: 1}, {Type: services.ConditionTypeSuspended, Status: metav1.ConditionFalse, ObservedGeneration: 1}}}}
	allowed := true
	collectionCreateAllowed := true
	consumerAPI := fake.NewClientBuilder().WithScheme(scheme).WithObjects(entitlement).WithStatusSubresource(&metal.MachineClass{}, &metal.MachineProfile{}).WithInterceptorFuncs(interceptor.Funcs{Create: func(ctx context.Context, api client.WithWatch, obj client.Object, opts ...client.CreateOption) error {
		if sar, ok := obj.(*authorization.SubjectAccessReview); ok {
			attributes := sar.Spec.ResourceAttributes
			sar.Status.Allowed = allowed && (collectionCreateAllowed || attributes.Verb != "create" || attributes.Resource != "machines" || attributes.Name != "")
			return nil
		}
		if obj.GetUID() == "" {
			obj.SetUID(types.UID("published-" + obj.GetName()))
			obj.SetGeneration(1)
		}
		return api.Create(ctx, obj, opts...)
	}}).Build()
	publisher := staging.Publisher{Provider: providerAPI, Consumer: consumerAPI, ProviderProject: provider, Project: consumer}
	if err := publisher.Reconcile(ctx); err != nil {
		t.Fatal(err)
	}
	resolve := func(_ context.Context, name string) (registration.Project, error) {
		switch name {
		case provider.RouteName:
			return registration.Project{Identity: provider, Client: providerAPI}, nil
		case consumer.RouteName:
			return registration.Project{Identity: consumer, Client: consumerAPI}, nil
		}
		return registration.Project{}, errors.New("unknown project")
	}
	journal := Journal{Verifier: Verifier{Resolve: resolve, Provider: provider, DeviceNamespace: "assets"}}
	actor := authentication.UserInfo{Username: "caller", UID: "caller-uid", Extra: map[string]authentication.ExtraValue{iam.ParentAPIGroupExtraKey: {tenancy.ProjectGroup}, iam.ParentKindExtraKey: {tenancy.ProjectKind}, iam.ParentNameExtraKey: {consumer.RouteName}}}
	machine := &metal.Machine{ObjectMeta: meta("ns", "machine"), Spec: metal.MachineSpec{Creator: &metal.MachineCreator{Username: actor.Username, UID: actor.UID}, MachineClassRef: ref(offered.Name), MachineProfileRef: ref(profile.Name), LocationRef: location}}
	machine.Finalizers = []string{allocation.MachineFinalizer}
	machine.CreationTimestamp = metav1.NewTime(time.Now().UTC().Truncate(time.Second))
	raw, err := json.Marshal(machine)
	if err != nil {
		t.Fatal(err)
	}
	request := admission.Request{AdmissionRequest: admissionv1.AdmissionRequest{UID: "review-uid", Name: machine.Name, Namespace: machine.Namespace, Operation: admissionv1.Create, UserInfo: actor, Resource: metav1.GroupVersionResource{Group: metal.GroupVersion.Group, Version: metal.GroupVersion.Version, Resource: "machines"}, Object: runtime.RawExtension{Raw: raw}}}
	review := &registration.Handler{Projects: []string{provider.RouteName}, Resolve: resolve, Authorize: registration.Authorize}
	request.DryRun = ptr.To(true)
	if journal.Capture(ctx, review, request) == nil {
		t.Fatal("retained dry run")
	}
	request.DryRun = nil
	allowed = false
	if journal.Capture(ctx, review, request) == nil {
		t.Fatal("retained denied caller")
	}
	allowed = true
	if err := journal.Capture(ctx, review, request); err != nil {
		t.Fatal(err)
	}
	if err := consumerAPI.Create(ctx, machine); err != nil {
		t.Fatal(err)
	}
	tenant := manager.ProjectConsumer(consumer, consumerAPI)
	identity := allocation.MachineOf(tenant, machine)
	adapter := milo.Quota{Consumers: tenancy.ResolverFunc(func(context.Context, metal.TypedReference) (tenancy.Consumer, error) { return tenant, nil })}
	if _, err := adapter.Acquire(ctx, identity); !errors.Is(err, milo.ErrQuotaPending) {
		t.Fatal(err)
	}
	var claim quota.ResourceClaim
	if err := consumerAPI.Get(ctx, client.ObjectKey{Namespace: machine.Namespace, Name: milo.ClaimName(identity)}, &claim); err != nil {
		t.Fatal(err)
	}
	claim.Status.ObservedGeneration = 1
	claim.Status.Conditions = []metav1.Condition{{Type: quota.ResourceClaimGranted, Status: metav1.ConditionTrue, ObservedGeneration: 1}}
	claim.Status.Allocations = []quota.ResourceClaimAllocationStatus{{ResourceType: milo.MachineQuotaResource, Status: "Granted", AllocatedAmount: 1}}
	if err := consumerAPI.Update(ctx, &claim); err != nil {
		t.Fatal(err)
	}
	pin := func(api client.Reader, obj client.Object, key client.ObjectKey) ObjectPin {
		t.Helper()
		if err := api.Get(ctx, key, obj); err != nil {
			t.Fatal(err)
		}
		return ObjectPin{ObjectKey: key, UID: obj.GetUID(), ResourceVersion: obj.GetResourceVersion()}
	}
	providerPin := func(obj client.Object) ObjectPin { return pin(providerAPI, obj, client.ObjectKeyFromObject(obj)) }
	inputs := Inputs{Consumer: consumer, Provider: provider, Machine: pin(consumerAPI, machine, client.ObjectKeyFromObject(machine)), Class: pin(consumerAPI, &metal.MachineClass{}, client.ObjectKey{Name: offered.Name}), Profile: pin(consumerAPI, &metal.MachineProfile{}, client.ObjectKey{Name: profile.Name}), Offering: providerPin(offered), SourceProfile: providerPin(profile), Capacity: providerPin(capacity), Device: providerPin(device), Custody: providerPin(custody), CustodyFence: custody.Spec.Fence, EntitlementUID: entitlement.UID, ClaimUID: claim.UID}
	if journal.RetainSelection(ctx, inputs, actor) == nil {
		t.Fatal("accepted name-only capacity reservation")
	}
	patch, err := ReservationPatch(provider, consumer, inputs.Capacity)
	if err != nil {
		t.Fatal(err)
	}
	if err := providerAPI.Patch(ctx, capacity, patch); err != nil {
		t.Fatal(err)
	}
	if err := providerAPI.Patch(ctx, capacity, patch); err == nil {
		t.Fatal("reissued a decision against a stale provider revision")
	}
	if journal.RetainSelection(ctx, inputs, actor) == nil {
		t.Fatal("accepted evidence from a later revision")
	}
	inputs.Capacity = providerPin(capacity)
	capacity.Annotations = map[string]string{capacityregistration.RegisteredDeviceUID: "prior-device-uid"}
	if err := providerAPI.Update(ctx, capacity); err != nil {
		t.Fatal(err)
	}
	inputs.Capacity = providerPin(capacity)
	if err := journal.RetainSelection(ctx, inputs, actor); err == nil || err.Error() != "capacity was registered for a different Device UID" {
		t.Fatalf("accepted replacement Device or failed for the wrong reason: %v", err)
	}
	capacity.Annotations[capacityregistration.RegisteredDeviceUID] = string(device.UID)
	if err := providerAPI.Update(ctx, capacity); err != nil {
		t.Fatal(err)
	}
	inputs.Capacity = providerPin(capacity)
	if err := journal.RetainSelection(ctx, inputs, actor); err != nil {
		t.Fatal(err)
	}
	restarted := Journal{Verifier: journal.Verifier}
	key := IntentKey{provider, consumer, machine.UID}
	got, err := restarted.RecoverSelection(ctx, key, actor)
	if err != nil || got != inputs {
		t.Fatalf("recover: %+v %v", got, err)
	}
	collectionCreateAllowed = false
	if _, err := restarted.RecoverSelection(ctx, key, actor); err == nil {
		t.Fatal("named permission substituted for revoked Machine collection create")
	}
	collectionCreateAllowed = true
	allowed = false
	if _, err := restarted.RecoverSelection(ctx, key, actor); err == nil {
		t.Fatal("replayed revoked authority")
	}
	allowed = true
	custody.Spec.Fence++
	if err := providerAPI.Update(ctx, custody); err != nil {
		t.Fatal(err)
	}
	if _, err := restarted.RecoverSelection(ctx, key, actor); err == nil {
		t.Fatal("adopted new custody revision")
	}
}
