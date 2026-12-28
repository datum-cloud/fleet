package registration

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	iam "go.miloapis.com/milo/pkg/apis/iam/v1alpha1"
	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"sigs.k8s.io/controller-runtime/pkg/client/fake"
	"sigs.k8s.io/controller-runtime/pkg/client/interceptor"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// plannedRequest is the create of planned capacity for the fixture's slot:
// no Device, no Device pins, a client operation ID and an expected profile.
func plannedRequest(t *testing.T, device *inventory.Device) admission.Request {
	t.Helper()
	request := registrationRequest(t, device)
	changeCapacity(&request, func(c *metal.MachineCapacity) {
		c.Spec.DeviceRef = nil
		c.Spec.ExpectedMachineProfileRef = &metal.LocalReference{Name: "gpu"}
		c.Annotations = map[string]string{OperationAnnotation: "client-planned"}
	})
	return request
}

// planned is the stored planned capacity plannedRequest creates.
func planned(t *testing.T, device *inventory.Device) metal.MachineCapacity {
	t.Helper()
	var capacity metal.MachineCapacity
	if err := json.Unmarshal(plannedRequest(t, device).Object.Raw, &capacity); err != nil {
		t.Fatal(err)
	}
	return capacity
}

// attachRequest is the update that attaches the Device to the planned
// capacity: the Device reference and the Device's UID and resourceVersion,
// nothing else.
func attachRequest(t *testing.T, device *inventory.Device, before func(*metal.MachineCapacity), mutate func(*metal.MachineCapacity)) admission.Request {
	t.Helper()
	previous := planned(t, device)
	if before != nil {
		before(&previous)
	}
	next := *previous.DeepCopyObject().(*metal.MachineCapacity)
	next.Spec.DeviceRef = &metal.LocalReference{Name: device.Name}
	next.Annotations[DeviceUIDAnnotation] = string(device.UID)
	next.Annotations[DeviceVersionAnnotation] = device.ResourceVersion
	if mutate != nil {
		mutate(&next)
	}
	request := registrationRequest(t, device)
	request.Operation, request.Object, request.OldObject = admissionv1.Update, capacityRaw(t, &next), capacityRaw(t, &previous)
	return request
}

func TestPlannedCreate(t *testing.T) {
	t.Run("is admitted for an existing claim and profile", func(t *testing.T) {
		handler, device := fixture(t)
		var reviewed []string
		handler.Authorize = func(_ context.Context, _ Project, _ authenticationv1.UserInfo, attributes authorizationv1.ResourceAttributes) error {
			reviewed = append(reviewed, attributes.Verb+" "+attributes.Resource+" "+attributes.Name)
			return nil
		}
		// A planned create may carry its pool, Location, reservation and
		// expected delivery, as an installed one may carry the first three.
		request := plannedRequest(t, device)
		changeCapacity(&request, func(c *metal.MachineCapacity) {
			c.Labels = map[string]string{PoolLabel: "gpu-reserved"}
			c.Spec.LocationRef = &metal.LocalReference{Name: "example-location"}
			c.Spec.ReservedFor = &metal.TypedReference{APIGroup: "resourcemanager.miloapis.com", Kind: "Project", Name: "consumer-example"}
			c.Spec.ExpectedDelivery = "2027-03-01"
		})
		if response := handler.Handle(context.Background(), request); !response.Allowed {
			t.Fatalf("planned create denied: %+v", response.Result)
		}
		want := []string{"create machinecapacities ", "reserve machinecapacities ", "get deviceclaims slot-a01", "get machineprofiles gpu"}
		if strings.Join(reviewed, ",") != strings.Join(want, ",") {
			t.Fatalf("reviewed %v, want %v", reviewed, want)
		}
	})
	for name, test := range map[string]struct {
		mutate func(*Handler, *admission.Request)
		want   string
	}{
		"a missing claim": {func(handler *Handler, _ *admission.Request) {
			if err := providerClient(t, handler).Delete(context.Background(), &inventory.DeviceClaim{ObjectMeta: metav1.ObjectMeta{Name: "slot-a01", Namespace: "default"}}); err != nil {
				t.Fatal(err)
			}
		}, "DeviceClaim slot-a01 does not exist"},
		"no expected profile": {func(_ *Handler, request *admission.Request) {
			changeCapacity(request, func(c *metal.MachineCapacity) { c.Spec.ExpectedMachineProfileRef = nil })
		}, "requires expectedMachineProfileRef"},
		"a missing profile": {func(_ *Handler, request *admission.Request) {
			changeCapacity(request, func(c *metal.MachineCapacity) { c.Spec.ExpectedMachineProfileRef.Name = "absent" })
		}, "expected MachineProfile absent does not exist"},
		"Enabled": {func(_ *Handler, request *admission.Request) {
			changeCapacity(request, func(c *metal.MachineCapacity) { c.Spec.AllocationPolicy = "Enabled" })
		}, "only Disabled/Retain"},
		"invented Device pins": {func(_ *Handler, request *admission.Request) {
			changeCapacity(request, func(c *metal.MachineCapacity) { c.Annotations[DeviceUIDAnnotation] = "device-1" })
		}, "pins no Device"},
		"no operation ID": {func(_ *Handler, request *admission.Request) {
			changeCapacity(request, func(c *metal.MachineCapacity) { c.Annotations = nil })
		}, "pins no Device"},
		"an authored name": {func(_ *Handler, request *admission.Request) {
			changeCapacity(request, func(c *metal.MachineCapacity) { c.Name = "authored-name" })
		}, "derived from its DeviceClaim"},
		"an HTTPS install target": {func(_ *Handler, request *admission.Request) {
			changeCapacity(request, func(c *metal.MachineCapacity) {
				c.Spec.HTTPSInstall = &metal.HTTPSInstallTarget{BootInterface: "primary", TargetDiskSerial: "EXAMPLE0001"}
			})
		}, "no HTTPS install target"},
		"no permission to read the claim": {func(handler *Handler, _ *admission.Request) {
			handler.Authorize = func(_ context.Context, _ Project, _ authenticationv1.UserInfo, attributes authorizationv1.ResourceAttributes) error {
				if attributes.Resource == "deviceclaims" {
					return errors.New("current get permission on deviceclaims is required")
				}
				return nil
			}
		}, "permission on deviceclaims"},
		"an unreadable claim": {func(handler *Handler, _ *admission.Request) {
			project, _ := handler.Resolve(context.Background(), "provider")
			failing := interceptor.NewClient(project.Client.(client.WithWatch), interceptor.Funcs{Get: func(ctx context.Context, api client.WithWatch, key client.ObjectKey, object client.Object, options ...client.GetOption) error {
				if _, ok := object.(*inventory.DeviceClaim); ok {
					return errors.New("unavailable")
				}
				return api.Get(ctx, key, object, options...)
			}})
			handler.Resolve = func(context.Context, string) (Project, error) {
				return Project{Identity: project.Identity, Client: failing}, nil
			}
		}, "DeviceClaim is unavailable"},
	} {
		t.Run("is refused with "+name, func(t *testing.T) {
			handler, device := fixture(t)
			request := plannedRequest(t, device)
			test.mutate(handler, &request)
			if response := handler.Handle(context.Background(), request); response.Allowed || !strings.Contains(response.Result.Message, test.want) {
				t.Fatalf("planned create with %s: %+v", name, response.Result)
			}
		})
	}
}

func TestAttach(t *testing.T) {
	t.Run("is admitted for the only matching Device at the slot", func(t *testing.T) {
		handler, device := fixture(t)
		reserved := func(c *metal.MachineCapacity) {
			c.Labels = map[string]string{PoolLabel: "gpu-reserved"}
			c.Spec.ReservedFor = &metal.TypedReference{APIGroup: "resourcemanager.miloapis.com", Kind: "Project", Name: "consumer-example"}
			c.Spec.LocationRef = &metal.LocalReference{Name: "example-location"}
		}
		// A Retired Device and an unidentified one at the same slot are not
		// candidates.
		api := providerClient(t, handler)
		retired := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "retired", Namespace: "default", UID: "device-retired"}, Spec: inventory.DeviceSpec{ClaimRef: device.Spec.ClaimRef, Lifecycle: inventory.DeviceRetired, Identity: inventory.DeviceIdentity{Model: "test", Serial: "RETIRED-1", SystemUUID: "22222222-2222-2222-2222-222222222222"}}}
		panel := &inventory.Device{ObjectMeta: metav1.ObjectMeta{Name: "panel", Namespace: "default", UID: "device-panel"}, Spec: inventory.DeviceSpec{ClaimRef: device.Spec.ClaimRef, Identity: inventory.DeviceIdentity{Model: "test", Unidentified: true, UnidentifiedReason: "patch panel"}}}
		for _, object := range []client.Object{retired, panel} {
			if err := api.Create(context.Background(), object); err != nil {
				t.Fatal(err)
			}
		}
		if response := handler.Handle(context.Background(), attachRequest(t, device, reserved, nil)); !response.Allowed {
			t.Fatalf("attach denied: %+v", response.Result)
		}
	})
	for name, test := range map[string]struct {
		setup  func(*Handler, *inventory.Device)
		mutate func(*metal.MachineCapacity)
		want   string
	}{
		"a different model": {setup: func(handler *Handler, _ *inventory.Device) {
			claim := &inventory.DeviceClaim{}
			api := providerClient(t, handler)
			if err := api.Get(context.Background(), client.ObjectKey{Namespace: "default", Name: "slot-a01"}, claim); err != nil {
				t.Fatal(err)
			}
			claim.Spec.DeviceTypeRef = inventory.LocalReference{Name: "example-2u"}
			if err := api.Update(context.Background(), claim); err != nil {
				t.Fatal(err)
			}
		}, want: "Device server is hardware model test, but the slot expects example-2u"},
		"a second candidate at the slot": {setup: func(handler *Handler, device *inventory.Device) {
			second := device.DeepCopyObject().(*inventory.Device)
			second.Name, second.UID, second.ResourceVersion = "second", "device-second", ""
			second.Spec.Identity.Serial, second.Spec.Identity.SystemUUID = "SERIAL-SECOND", "44444444-4444-4444-4444-444444444444"
			if err := providerClient(t, handler).Create(context.Background(), second); err != nil {
				t.Fatal(err)
			}
		}, want: "another identified Device (second) is recorded at DeviceClaim slot-a01"},
		"a Retired Device": {setup: func(handler *Handler, device *inventory.Device) {
			device.Spec.Lifecycle = inventory.DeviceRetired
			if err := providerClient(t, handler).Update(context.Background(), device); err != nil {
				t.Fatal(err)
			}
		}, want: "selected Device is Retired"},
		"an unidentified Device": {setup: func(handler *Handler, device *inventory.Device) {
			device.Spec.Identity = inventory.DeviceIdentity{Model: "test", Unidentified: true, UnidentifiedReason: "no serial"}
			if err := providerClient(t, handler).Update(context.Background(), device); err != nil {
				t.Fatal(err)
			}
		}, want: "non-placeholder serial"},
		"a stale Device version": {mutate: func(c *metal.MachineCapacity) { c.Annotations[DeviceVersionAnnotation] = "0" }, want: "incarnation or version changed"},
		"no Device pins": {mutate: func(c *metal.MachineCapacity) {
			delete(c.Annotations, DeviceUIDAnnotation)
			delete(c.Annotations, DeviceVersionAnnotation)
		}, want: "requires its exact UID and resourceVersion"},
		"a missing claim": {setup: func(handler *Handler, _ *inventory.Device) {
			if err := providerClient(t, handler).Delete(context.Background(), &inventory.DeviceClaim{ObjectMeta: metav1.ObjectMeta{Name: "slot-a01", Namespace: "default"}}); err != nil {
				t.Fatal(err)
			}
		}, want: "DeviceClaim slot-a01 does not exist"},
		"a reservation change in the same write": {mutate: func(c *metal.MachineCapacity) {
			c.Spec.ReservedFor = &metal.TypedReference{APIGroup: "resourcemanager.miloapis.com", Kind: "Project", Name: "consumer-example"}
		}, want: "change nothing else in the same write"},
		"a pool change in the same write": {mutate: func(c *metal.MachineCapacity) { c.Labels = map[string]string{PoolLabel: "general"} }, want: "change nothing else in the same write"},
		"a Location change in the same write": {mutate: func(c *metal.MachineCapacity) {
			c.Spec.LocationRef = &metal.LocalReference{Name: "example-location"}
		}, want: "change nothing else in the same write"},
		"enabling in the same write": {mutate: enable, want: "change nothing else in the same write"},
		"a new operation ID":         {mutate: func(c *metal.MachineCapacity) { c.Annotations[OperationAnnotation] = "other" }, want: "change nothing else in the same write"},
	} {
		t.Run("is refused for "+name, func(t *testing.T) {
			handler, device := fixture(t)
			if test.setup != nil {
				test.setup(handler, device)
			}
			if err := providerClient(t, handler).Get(context.Background(), client.ObjectKeyFromObject(device), device); err != nil {
				t.Fatal(err)
			}
			response := handler.Handle(context.Background(), attachRequest(t, device, nil, test.mutate))
			if response.Allowed || !strings.Contains(response.Result.Message, test.want) {
				t.Fatalf("attach of %s: %+v", name, response.Result)
			}
		})
	}
	t.Run("is refused for a Device of another claim", func(t *testing.T) {
		handler, device := fixture(t)
		other := device.DeepCopyObject().(*inventory.Device)
		other.Name, other.UID, other.ResourceVersion = "elsewhere", "device-elsewhere", ""
		other.Spec.ClaimRef.Name = "slot-b02"
		other.Spec.Identity.Serial, other.Spec.Identity.SystemUUID = "SERIAL-ELSEWHERE", "33333333-3333-3333-3333-333333333333"
		if err := providerClient(t, handler).Create(context.Background(), other); err != nil {
			t.Fatal(err)
		}
		request := attachRequest(t, device, nil, func(c *metal.MachineCapacity) {
			c.Spec.DeviceRef.Name = other.Name
			c.Annotations[DeviceUIDAnnotation], c.Annotations[DeviceVersionAnnotation] = string(other.UID), other.ResourceVersion
		})
		if response := handler.Handle(context.Background(), request); response.Allowed || !strings.Contains(response.Result.Message, "does not belong to the capacity's DeviceClaim") {
			t.Fatalf("attach of a Device of another claim: %+v", response.Result)
		}
	})
	t.Run("is refused for a Device that already backs capacity", func(t *testing.T) {
		handler, device := fixture(t)
		earlier := &metal.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Name: "earlier-record", Namespace: "default"}, Spec: metal.MachineCapacitySpec{DeviceClaimRef: metal.LocalReference{Name: "earlier-record"}, DeviceRef: &metal.LocalReference{Name: device.Name}, AllocationPolicy: "Disabled", ReclaimPolicy: "Retain"}}
		if err := providerClient(t, handler).Create(context.Background(), earlier); err != nil {
			t.Fatal(err)
		}
		if response := handler.Handle(context.Background(), attachRequest(t, device, nil, nil)); response.Allowed || !strings.Contains(response.Result.Message, "already backs capacity earlier-record") {
			t.Fatalf("attach of a Device backing other capacity: %+v", response.Result)
		}
	})
	t.Run("is refused without update permission", func(t *testing.T) {
		handler, device := fixture(t)
		handler.Authorize = func(_ context.Context, _ Project, _ authenticationv1.UserInfo, attributes authorizationv1.ResourceAttributes) error {
			if attributes.Verb == "update" {
				return errors.New("current update permission on machinecapacities is required")
			}
			return nil
		}
		if response := handler.Handle(context.Background(), attachRequest(t, device, nil, nil)); response.Allowed {
			t.Fatal("attach admitted without update permission")
		}
	})
}

// An attached Device can be neither changed nor cleared, whatever else the
// update does.
func TestAttachedDeviceIsFixed(t *testing.T) {
	for name, mutate := range map[string]func(*metal.MachineCapacity){
		"changed": func(c *metal.MachineCapacity) { c.Spec.DeviceRef = &metal.LocalReference{Name: "another-server"} },
		"cleared": func(c *metal.MachineCapacity) {
			c.Spec.DeviceRef = nil
			c.Spec.ExpectedMachineProfileRef = &metal.LocalReference{Name: "gpu"}
		},
	} {
		for _, state := range []func(*metal.MachineCapacity){func(*metal.MachineCapacity) {}, enable} {
			t.Run(name, func(t *testing.T) {
				handler, device := stageTwo(t)
				request := update(t, device, state, func(c *metal.MachineCapacity) {
					state(c)
					mutate(c)
				})
				if response := handler.Handle(context.Background(), request); response.Allowed || !strings.Contains(response.Result.Message, "deviceRef is set once") {
					t.Fatalf("attached Device %s: %+v", name, response.Result)
				}
			})
		}
	}
	t.Run("the expectations are frozen once attached", func(t *testing.T) {
		handler, device := stageTwo(t)
		request := update(t, device, nil, func(c *metal.MachineCapacity) { c.Spec.ExpectedDelivery = "2027-03-01" })
		if response := handler.Handle(context.Background(), request); response.Allowed || response.Result.Message != mutationDisabled {
			t.Fatalf("an expectation changed after attach: %+v", response.Result)
		}
	})
}

// plannedUpdate is an update of planned capacity from old to the mutated copy.
func plannedUpdate(t *testing.T, device *inventory.Device, old, next func(*metal.MachineCapacity)) admission.Request {
	t.Helper()
	previous := planned(t, device)
	if old != nil {
		old(&previous)
	}
	changed := *previous.DeepCopyObject().(*metal.MachineCapacity)
	next(&changed)
	request := registrationRequest(t, device)
	request.Operation, request.Object, request.OldObject = admissionv1.Update, capacityRaw(t, &changed), capacityRaw(t, &previous)
	return request
}

func TestPlannedUpdates(t *testing.T) {
	reserve := func(c *metal.MachineCapacity) {
		c.Spec.ReservedFor = &metal.TypedReference{APIGroup: "resourcemanager.miloapis.com", Kind: "Project", Name: "consumer-example"}
	}
	for name, test := range map[string]struct {
		old, next func(*metal.MachineCapacity)
	}{
		"setting the pool of reserved capacity": {reserve, func(c *metal.MachineCapacity) { c.Labels = map[string]string{PoolLabel: "gpu-reserved"} }},
		"setting the pool":                      {nil, func(c *metal.MachineCapacity) { c.Labels = map[string]string{PoolLabel: "gpu-reserved"} }},
		"setting the Location":                  {nil, func(c *metal.MachineCapacity) { c.Spec.LocationRef = &metal.LocalReference{Name: "example-location"} }},
		"setting the expected delivery":         {nil, func(c *metal.MachineCapacity) { c.Spec.ExpectedDelivery = "2027-03-01" }},
		"setting a cleaning policy":             {nil, func(c *metal.MachineCapacity) { c.Spec.CleaningPolicyRef.Name = "tenant-reuse" }},
		"an unchanged apply":                    {nil, func(*metal.MachineCapacity) {}},
	} {
		t.Run(name+" is admitted", func(t *testing.T) {
			handler, device := fixture(t)
			handler.Authorize = tripwireAuthorize(t, "a planned edit that changes no expected profile")
			if response := handler.Handle(context.Background(), plannedUpdate(t, device, test.old, test.next)); !response.Allowed {
				t.Fatalf("%s: %+v", name, response.Result)
			}
		})
	}
	for name, test := range map[string]struct {
		old, next func(*metal.MachineCapacity)
	}{
		"reserving":                  {nil, reserve},
		"clearing a reservation":     {reserve, func(c *metal.MachineCapacity) { c.Spec.ReservedFor = nil }},
		"setting the release policy": {reserve, func(c *metal.MachineCapacity) { c.Spec.ReservationReleasePolicy = metal.ReservationReleaseReclaim }},
	} {
		t.Run(name+" asks for the reserve permission and nothing else", func(t *testing.T) {
			handler, device := fixture(t)
			reviewed := reviews(handler, nil)
			if response := handler.Handle(context.Background(), plannedUpdate(t, device, test.old, test.next)); !response.Allowed {
				t.Fatalf("%s: %+v", name, response.Result)
			}
			if got := strings.Join(*reviewed, ","); got != "reserve machinecapacities slot-a01" {
				t.Fatalf("reviewed %s", got)
			}
		})
	}
	t.Run("changing the expected profile reads it", func(t *testing.T) {
		handler, device := fixture(t)
		if err := providerClient(t, handler).Create(context.Background(), &metal.MachineProfile{ObjectMeta: metav1.ObjectMeta{Name: "gpu-large"}}); err != nil {
			t.Fatal(err)
		}
		if response := handler.Handle(context.Background(), plannedUpdate(t, device, nil, func(c *metal.MachineCapacity) { c.Spec.ExpectedMachineProfileRef.Name = "gpu-large" })); !response.Allowed {
			t.Fatalf("changing to an existing profile: %+v", response.Result)
		}
		if response := handler.Handle(context.Background(), plannedUpdate(t, device, nil, func(c *metal.MachineCapacity) { c.Spec.ExpectedMachineProfileRef.Name = "absent" })); response.Allowed || !strings.Contains(response.Result.Message, "does not exist") {
			t.Fatalf("changing to a missing profile: %+v", response.Result)
		}
	})
	for name, test := range map[string]struct {
		next func(*metal.MachineCapacity)
		want string
	}{
		"enabling": {func(c *metal.MachineCapacity) { enable(c) }, "no Device is attached"},
		"an HTTPS install target": {func(c *metal.MachineCapacity) {
			c.Spec.HTTPSInstall = &metal.HTTPSInstallTarget{BootInterface: "primary", TargetDiskSerial: "EXAMPLE0001"}
		}, "no HTTPS install target"},
		"clearing the profile": {func(c *metal.MachineCapacity) { c.Spec.ExpectedMachineProfileRef = nil }, "requires expectedMachineProfileRef"},
		"pinning a Device":     {func(c *metal.MachineCapacity) { c.Annotations[DeviceUIDAnnotation] = "device-1" }, mutationDisabled},
		"another label":        {func(c *metal.MachineCapacity) { c.Labels = map[string]string{"edited": "true"} }, mutationDisabled},
	} {
		t.Run(name+" is refused", func(t *testing.T) {
			handler, device := fixture(t)
			if response := handler.Handle(context.Background(), plannedUpdate(t, device, nil, test.next)); response.Allowed || !strings.Contains(response.Result.Message, test.want) {
				t.Fatalf("%s: %+v", name, response.Result)
			}
		})
	}
	t.Run("a reserved planned capacity is deleted without reading a Device", func(t *testing.T) {
		handler, device := fixture(t)
		handler.Authorize = func(_ context.Context, _ Project, _ authenticationv1.UserInfo, attributes authorizationv1.ResourceAttributes) error {
			if attributes.Resource == "devices" {
				t.Errorf("a Device read was authorized for planned capacity: %+v", attributes)
			}
			return nil
		}
		capacity := planned(t, device)
		reserve(&capacity)
		request := registrationRequest(t, device)
		request.Operation, request.OldObject, request.Object = admissionv1.Delete, capacityRaw(t, &capacity), runtime.RawExtension{}
		if response := handler.Handle(context.Background(), request); !response.Allowed {
			t.Fatalf("reserved planned capacity could not be deleted: %+v", response.Result)
		}
	})
}

func TestClaimDeletionGuard(t *testing.T) {
	deletion := func(t *testing.T, device *inventory.Device) admission.Request {
		t.Helper()
		request := registrationRequest(t, device)
		request.Name, request.Operation, request.Object = device.Spec.ClaimRef.Name, admissionv1.Delete, runtime.RawExtension{}
		request.Resource = metav1.GroupVersionResource{Group: inventory.GroupVersion.Group, Version: "v1alpha1", Resource: "deviceclaims"}
		return request
	}
	t.Run("a claim no capacity names is deleted", func(t *testing.T) {
		handler, device := fixture(t)
		if response := handler.guardClaimDeletion(context.Background(), deletion(t, device)); !response.Allowed {
			t.Fatalf("an unnamed claim: %+v", response.Result)
		}
	})
	t.Run("a claim a capacity names is kept", func(t *testing.T) {
		handler, device := fixture(t)
		capacity := planned(t, device)
		if err := providerClient(t, handler).Create(context.Background(), &capacity); err != nil {
			t.Fatal(err)
		}
		if response := handler.guardClaimDeletion(context.Background(), deletion(t, device)); response.Allowed || !strings.Contains(response.Result.Message, "capacity slot-a01 names the DeviceClaim") {
			t.Fatalf("a named claim: %+v", response.Result)
		}
	})
	t.Run("a claim in a namespace being deleted is deleted", func(t *testing.T) {
		handler, device := fixture(t)
		api := providerClient(t, handler)
		ctx := context.Background()
		teardown := &corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "teardown", Finalizers: []string{"kubernetes"}}}
		if err := api.Create(ctx, teardown); err != nil {
			t.Fatal(err)
		}
		capacity := planned(t, device)
		capacity.Namespace = teardown.Name
		if err := api.Create(ctx, &capacity); err != nil {
			t.Fatal(err)
		}
		request := deletion(t, device)
		request.Namespace = teardown.Name
		if response := handler.guardClaimDeletion(ctx, request); response.Allowed {
			t.Fatal("a named claim was deleted before its namespace was")
		}
		if err := api.Delete(ctx, teardown); err != nil {
			t.Fatal(err)
		}
		if response := handler.guardClaimDeletion(ctx, request); !response.Allowed {
			t.Fatalf("a claim in a deleting namespace: %+v", response.Result)
		}
		// The exemption is the namespace's, not the project's: a claim that
		// capacity names in a live namespace is still kept.
		if err := api.Create(ctx, func() *metal.MachineCapacity { c := planned(t, device); return &c }()); err != nil {
			t.Fatal(err)
		}
		if response := handler.guardClaimDeletion(ctx, deletion(t, device)); response.Allowed {
			t.Fatal("a named claim in a live namespace was deleted")
		}
	})
	t.Run("an unreadable namespace refuses", func(t *testing.T) {
		handler, device := fixture(t)
		request := deletion(t, device)
		request.Namespace = "absent"
		if response := handler.guardClaimDeletion(context.Background(), request); response.Allowed || !strings.Contains(response.Result.Message, "namespace is unavailable") {
			t.Fatalf("a claim whose namespace cannot be read: %+v", response.Result)
		}
	})
	t.Run("an unreadable capacity list refuses", func(t *testing.T) {
		handler, device := fixture(t)
		project, _ := handler.Resolve(context.Background(), "provider")
		handler.Resolve = func(context.Context, string) (Project, error) {
			return Project{Identity: project.Identity, Client: interceptor.NewClient(fake.NewClientBuilder().WithScheme(testScheme(t)).WithObjects(&corev1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "default"}}).Build(), interceptor.Funcs{List: func(context.Context, client.WithWatch, client.ObjectList, ...client.ListOption) error {
				return errors.New("unavailable")
			}})}, nil
		}
		if response := handler.guardClaimDeletion(context.Background(), deletion(t, device)); response.Allowed || !strings.Contains(response.Result.Message, "capacities that may name") {
			t.Fatal("a claim was deleted without reading the capacities")
		}
	})
	t.Run("a project outside the scope is refused before any read", func(t *testing.T) {
		handler, device := fixture(t)
		handler.Resolve = func(context.Context, string) (Project, error) {
			t.Error("an out-of-scope claim delete resolved its project")
			return Project{}, errors.New("unexpected")
		}
		request := deletion(t, device)
		request.UserInfo.Extra[iam.ParentNameExtraKey] = authenticationv1.ExtraValue{"consumer"}
		if response := handler.guardClaimDeletion(context.Background(), request); response.Allowed || !strings.Contains(response.Result.Message, "outside the configured provider registration scope") {
			t.Fatalf("an out-of-scope claim delete: %+v", response.Result)
		}
	})
	t.Run("another resource is refused", func(t *testing.T) {
		handler, device := fixture(t)
		request := deletion(t, device)
		request.Resource.Resource = "devices"
		if response := handler.guardClaimDeletion(context.Background(), request); response.Allowed {
			t.Fatal("the guard admitted another resource")
		}
	})
}
