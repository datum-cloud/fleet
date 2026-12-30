package registration

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/tenancy"
	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// reviews records the permissions the handler asks about, as "verb resource
// name", and answers reserve with the given error and every other with yes.
func reviews(handler *Handler, reserve error) *[]string {
	asked := &[]string{}
	handler.Authorize = func(_ context.Context, _ Project, _ authenticationv1.UserInfo, attributes authorizationv1.ResourceAttributes) error {
		*asked = append(*asked, attributes.Verb+" "+attributes.Resource+" "+attributes.Name)
		if attributes.Verb == "reserve" {
			return reserve
		}
		return nil
	}
	return asked
}

func reservedFor(name string) func(*metal.MachineCapacity) {
	return func(c *metal.MachineCapacity) {
		project := tenancy.Project(name)
		c.Spec.ReservedFor = &project
	}
}

func releasing(policy string) func(*metal.MachineCapacity) {
	return func(c *metal.MachineCapacity) { c.Spec.ReservationReleasePolicy = policy }
}

func all(changes ...func(*metal.MachineCapacity)) func(*metal.MachineCapacity) {
	return func(c *metal.MachineCapacity) {
		for _, change := range changes {
			change(c)
		}
	}
}

func unreserved(c *metal.MachineCapacity) { c.Spec.ReservedFor = nil }

// TestAReservationChangeNeedsTheReservePermission: a caller who may do
// everything else to capacity is refused each write that changes who the
// server is for, and is admitted with the reserve permission on that capacity.
func TestAReservationChangeNeedsTheReservePermission(t *testing.T) {
	type change struct{ old, next func(*metal.MachineCapacity) }
	changes := map[string]change{
		"reserving":                   {func(*metal.MachineCapacity) {}, reservedFor("consumer-example")},
		"moving a reservation":        {reservedFor("consumer-example"), reservedFor("consumer-other")},
		"clearing a reservation":      {reservedFor("consumer-example"), unreserved},
		"reclaiming":                  {reservedFor("consumer-example"), releasing(metal.ReservationReleaseReclaim)},
		"no longer reclaiming":        {all(reservedFor("consumer-example"), releasing(metal.ReservationReleaseReclaim)), releasing(metal.ReservationReleaseRetain)},
		"dropping the release policy": {all(reservedFor("consumer-example"), releasing(metal.ReservationReleaseReclaim)), releasing("")},
		"clearing and reclaiming":     {reservedFor("consumer-example"), all(unreserved, releasing(metal.ReservationReleaseReclaim))},
		"reclaiming while unreserved": {func(*metal.MachineCapacity) {}, releasing(metal.ReservationReleaseReclaim)},
		"reserving enabled capacity":  {enable, reservedFor("consumer-example")},
		"adopting":                    {reservedDisabled, adopted},
		"changing an adoption": {adopted, func(c *metal.MachineCapacity) {
			adopted(c)
			c.Spec.Adoption.Hardware.CPU.Cores = 32
		}},
		"clearing an adoption": {adopted, cleared},
		// A reservation hidden in an edit the caller may make on its own.
		"a Location with a reservation": {func(*metal.MachineCapacity) {}, func(c *metal.MachineCapacity) {
			c.Spec.LocationRef = &metal.LocalReference{Name: "example-location"}
			reservedFor("consumer-example")(c)
		}},
	}
	for name, test := range changes {
		for _, refusal := range []error{errors.New("current reserve permission on machinecapacities is required"), ErrAuthorizationUnavailable} {
			t.Run(name+" is refused: "+refusal.Error(), func(t *testing.T) {
				handler, device := stageTwo(t)
				asked := reviews(handler, refusal)
				response := handler.Handle(context.Background(), update(t, device, test.old, test.next))
				if response.Allowed || !strings.Contains(response.Result.Message, refusal.Error()) {
					t.Fatalf("%s: %+v", name, response.Result)
				}
				if !strings.Contains(response.Result.Message, "metal.datumapis.com-capacity-reserver") {
					t.Fatalf("the refusal does not name the role to ask for: %q", response.Result.Message)
				}
				if got := strings.Join(*asked, ","); got != "reserve machinecapacities slot-a01" {
					t.Fatalf("reviewed %q before refusing", got)
				}
			})
		}
		t.Run(name+" is admitted with the permission", func(t *testing.T) {
			handler, device := stageTwo(t)
			asked := reviews(handler, nil)
			if response := handler.Handle(context.Background(), update(t, device, test.old, test.next)); !response.Allowed {
				t.Fatalf("%s: %+v", name, response.Result)
			}
			if !slices.Contains(*asked, "reserve machinecapacities slot-a01") {
				t.Fatalf("reviewed %v", *asked)
			}
		})
	}
	t.Run("an unavailable project refuses", func(t *testing.T) {
		handler, device := stageTwo(t)
		handler.Resolve = func(context.Context, string) (Project, error) { return Project{}, errors.New("unavailable") }
		if response := handler.Handle(context.Background(), update(t, device, nil, reservedFor("consumer-example"))); response.Allowed {
			t.Fatal("a reservation was admitted without a review")
		}
	})
}

// TestCreatingReservedCapacityNeedsTheReservePermission: a create that sets a
// reservation or Reclaim asks for it before it reads the claim or the Device;
// Retain, which the CRD writes on every create, does not.
func TestCreatingReservedCapacityNeedsTheReservePermission(t *testing.T) {
	for name, test := range map[string]struct {
		mutate func(*metal.MachineCapacity)
		asks   bool
	}{
		"no reservation":         {func(*metal.MachineCapacity) {}, false},
		"the defaulted Retain":   {releasing(metal.ReservationReleaseRetain), false},
		"a reservation":          {reservedFor("consumer-example"), true},
		"Reclaim":                {releasing(metal.ReservationReleaseReclaim), true},
		"a reservation, Reclaim": {all(reservedFor("consumer-example"), releasing(metal.ReservationReleaseReclaim)), true},
	} {
		for _, kind := range []string{"installed", "planned"} {
			t.Run(kind+" capacity with "+name, func(t *testing.T) {
				handler, device := fixture(t)
				request := registrationRequest(t, device)
				if kind == "planned" {
					request = plannedRequest(t, device)
				}
				changeCapacity(&request, test.mutate)
				asked := reviews(handler, errors.New("reserve is required"))
				response := handler.Handle(context.Background(), request)
				if response.Allowed == test.asks || slices.Contains(*asked, "reserve machinecapacities ") != test.asks {
					t.Fatalf("allowed %v after reviewing %v: %+v", response.Allowed, *asked, response.Result)
				}
				if test.asks && len(*asked) != 2 {
					t.Fatalf("reviewed %v before refusing", *asked)
				}
				reviews(handler, nil)
				if response := handler.Handle(context.Background(), request); !response.Allowed {
					t.Fatalf("with the permission: %+v", response.Result)
				}
			})
		}
	}
}

// deletion is the delete of planned capacity in the given state.
func deletion(t *testing.T, device *inventory.Device, state func(*metal.MachineCapacity)) admission.Request {
	t.Helper()
	request := plannedRequest(t, device)
	changeCapacity(&request, state)
	request.Operation, request.OldObject, request.Object = admissionv1.Delete, request.Object, runtime.RawExtension{}
	return request
}

// TestDeletingReservedCapacityNeedsTheReservePermission: a delete ends the
// reservation or adoption the capacity carries, so it asks for the permission
// beside delete, before it reads the Device or the allocations.
func TestDeletingReservedCapacityNeedsTheReservePermission(t *testing.T) {
	for name, state := range map[string]func(*metal.MachineCapacity){
		"reserved":                      reservedFor("consumer-example"),
		"adopted":                       adopted,
		"adopted without a reservation": all(adopted, unreserved),
	} {
		for _, refusal := range []error{errors.New("current reserve permission on machinecapacities is required"), ErrAuthorizationUnavailable} {
			t.Run(name+" is refused: "+refusal.Error(), func(t *testing.T) {
				handler, device := stageTwo(t)
				asked := reviews(handler, refusal)
				response := handler.Handle(context.Background(), deletion(t, device, state))
				if response.Allowed || !strings.Contains(response.Result.Message, refusal.Error()) {
					t.Fatalf("%+v", response.Result)
				}
				if got := strings.Join(*asked, ","); got != "delete machinecapacities slot-a01,reserve machinecapacities slot-a01" {
					t.Fatalf("reviewed %q before refusing", got)
				}
			})
		}
		t.Run(name+" is admitted with the permission", func(t *testing.T) {
			handler, device := stageTwo(t)
			reviews(handler, nil)
			if response := handler.Handle(context.Background(), deletion(t, device, state)); !response.Allowed {
				t.Fatalf("%+v", response.Result)
			}
		})
	}
}

// TestOtherWritesOfReservedCapacityNeedNoReservePermission covers every other
// write of capacity that is already reserved, by staff and by Fleet. Fleet has
// one writer of MachineCapacity, the capacity projector, and it writes status;
// the manager and the projector are refused every other write, so no Fleet
// identity needs the permission.
func TestOtherWritesOfReservedCapacityNeedNoReservePermission(t *testing.T) {
	reserved := all(reservedFor("consumer-example"), releasing(metal.ReservationReleaseReclaim))
	handler, device := stageTwo(t)
	status := func() admission.Request {
		request := update(t, device, reserved, func(c *metal.MachineCapacity) {
			c.Status.Conditions = []metav1.Condition{{Type: "Available", Status: metav1.ConditionFalse, Reason: "NotHealthy"}}
		})
		request.SubResource, request.UserInfo.Username = "status", "capacity-projector"
		return request
	}
	unreservedDeletion := func() admission.Request {
		// A release policy left behind by an ended reservation is not one.
		return deletion(t, device, all(reserved, unreserved))
	}
	for name, request := range map[string]admission.Request{
		"an unchanged apply":             update(t, device, reserved, func(*metal.MachineCapacity) {}),
		"the default on an older record": update(t, device, reservedFor("consumer-example"), releasing(metal.ReservationReleaseRetain)),
		"putting it up for sale":         update(t, device, reserved, enable),
		"taking it off sale":             update(t, device, all(enable, reserved), func(c *metal.MachineCapacity) { c.Spec.AllocationPolicy = "Disabled" }),
		"setting the Location":           update(t, device, reserved, func(c *metal.MachineCapacity) { c.Spec.LocationRef = &metal.LocalReference{Name: "example-location"} }),
		"setting the install target": update(t, device, reserved, func(c *metal.MachineCapacity) {
			c.Spec.HTTPSInstall = &metal.HTTPSInstallTarget{BootInterface: "primary", TargetDiskSerial: "EXAMPLE0001"}
		}),
		"a change reason":                update(t, device, reserved, func(c *metal.MachineCapacity) { c.Annotations[ChangeReasonAnnotation] = "example" }),
		"moving adopted capacity's pool": update(t, device, adopted, func(c *metal.MachineCapacity) { c.Labels = map[string]string{PoolLabel: "general"} }),
		"attaching the Device":           attachRequest(t, device, reserved, nil),
		"deleting unreserved capacity":   unreservedDeletion(),
		"the projector's status write":   status(),
	} {
		t.Run(name, func(t *testing.T) {
			asked := reviews(handler, errors.New("reserve is required"))
			if response := handler.Handle(context.Background(), request); !response.Allowed {
				t.Fatalf("%s: %+v", name, response.Result)
			}
			for _, review := range *asked {
				if strings.HasPrefix(review, "reserve ") {
					t.Fatalf("%s asked for %s", name, review)
				}
			}
		})
	}
}
