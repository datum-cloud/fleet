package registration

import (
	"context"
	"strings"
	"testing"

	metal "go.datum.net/fleet/internal/api/v1alpha1"
	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

// The Fleet manager's identity inherits the provider role, yet capacity is
// registered by staff: no service identity creates, attaches, changes or
// deletes capacity, while staff and the projector's status write still pass.
func TestServiceIdentitiesCannotChangeCapacity(t *testing.T) {
	handler, device := stageTwo(t)
	handler.Managers = []string{"fleet-manager"}
	as := func(username string, request admission.Request) admission.Request {
		request.UserInfo.Username = username
		return request
	}
	changeable := func(c *metal.MachineCapacity) { c.Spec.ExpectedDelivery = "2030-01-01" }
	unattach := func(c *metal.MachineCapacity) {
		c.Spec.DeviceRef = nil
		c.Spec.ExpectedMachineProfileRef = &metal.LocalReference{Name: "gpu"}
	}
	deletion := func() admission.Request {
		request := plannedRequest(t, device)
		request.Operation, request.OldObject = admissionv1.Delete, request.Object
		return request
	}
	requests := map[string]func() admission.Request{
		"create": func() admission.Request { return plannedRequest(t, device) },
		"attach": func() admission.Request { return attachRequest(t, device, nil, nil) },
		"a changeable field": func() admission.Request {
			return update(t, device, unattach, func(c *metal.MachineCapacity) { unattach(c); changeable(c) })
		},
		"disabling": func() admission.Request {
			return update(t, device, enable, func(c *metal.MachineCapacity) { enable(c); c.Spec.AllocationPolicy = "Disabled" })
		},
		"delete": deletion,
	}
	for name, build := range requests {
		for _, service := range []string{"fleet-manager", "capacity-projector"} {
			t.Run(service+" is refused "+name, func(t *testing.T) {
				response := handler.Handle(context.Background(), as(service, build()))
				if response.Allowed || !strings.Contains(response.Result.Message, "service identities cannot change it") {
					t.Fatalf("a service identity changed capacity: %+v", response.Result)
				}
			})
		}
		t.Run("staff is not refused "+name, func(t *testing.T) {
			response := handler.Handle(context.Background(), as("operator", build()))
			if !response.Allowed {
				t.Fatalf("staff was refused: %+v", response.Result)
			}
		})
	}
	t.Run("the projector's status write is still admitted", func(t *testing.T) {
		request := registrationRequest(t, device)
		request.Operation, request.SubResource, request.OldObject = admissionv1.Update, "status", request.Object
		request.UserInfo = authenticationv1.UserInfo{Username: "capacity-projector", Extra: request.UserInfo.Extra}
		if response := handler.Handle(context.Background(), request); !response.Allowed {
			t.Fatalf("the projector's status write: %+v", response.Result)
		}
	})
	t.Run("the manager's status write is still refused", func(t *testing.T) {
		request := registrationRequest(t, device)
		request.Operation, request.SubResource, request.OldObject = admissionv1.Update, "status", request.Object
		request.UserInfo.Username = "fleet-manager"
		if response := handler.Handle(context.Background(), request); response.Allowed {
			t.Fatal("the manager wrote capacity status")
		}
	})
}
