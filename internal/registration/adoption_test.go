package registration

import (
	"context"
	"strings"
	"testing"

	admissionv1 "k8s.io/api/admission/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/tenancy"
)

// reservedDisabled is registered capacity reserved for a project, with a
// resolving cleaning policy, not on sale: where an adoption starts.
func reservedDisabled(c *metal.MachineCapacity) {
	project := tenancy.Project("consumer-example")
	c.Spec.CleaningPolicyRef.Name, c.Spec.ReservedFor = "tenant-reuse", &project
}

// cleared is reservedDisabled with no adoption. The update helper applies
// the next state on top of the previous one, so it clears explicitly.
func cleared(c *metal.MachineCapacity) {
	reservedDisabled(c)
	c.Spec.Adoption = nil
}

// adopted is reservedDisabled with an adoption.
func adopted(c *metal.MachineCapacity) {
	reservedDisabled(c)
	c.Spec.Adoption = &metal.MachineAdoption{Hardware: metal.Hardware{CPU: metal.HardwareCPU{Architecture: "amd64", Cores: 24}, Memory: metal.HardwareMemory{Capacity: "128Gi"}}}
}

// allocationOn records an allocation of the fixture server in the given
// phase, adopted or not, in the provider project.
func allocationOn(t *testing.T, handler *Handler, device *inventory.Device, name, phase string, adoption bool) {
	t.Helper()
	allocation := &metal.MachineAllocation{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: "default", Labels: map[string]string{metal.LabelDeviceUID: string(device.UID)}},
		Spec:   metal.MachineAllocationSpec{MachineCapacityRef: metal.NamespacedReference{Namespace: "default", Name: CapacityName(device.Spec.ClaimRef.Name)}, DeviceRef: metal.AllocatedDeviceReference{Name: device.Name}},
		Status: metal.MachineAllocationStatus{Phase: phase}}
	if adoption {
		allocation.Spec.Adoption = &metal.MachineAdoption{}
	}
	if err := providerClient(t, handler).Create(context.Background(), allocation); err != nil {
		t.Fatal(err)
	}
}

func TestAnAdoptionIsAdmittedOnReservedDisabledCapacity(t *testing.T) {
	handler, device := stageTwo(t)
	if response := handler.Handle(context.Background(), update(t, device, reservedDisabled, adopted)); !response.Allowed {
		t.Fatalf("a valid adoption was denied: %+v", response.Result)
	}
	if response := handler.Handle(context.Background(), update(t, device, adopted, cleared)); !response.Allowed {
		t.Fatalf("clearing an unbound adoption was denied: %+v", response.Result)
	}
	// A Released allocation that adopted nothing does not hold the
	// capacity.
	allocationOn(t, handler, device, "alloc-earlier", metal.AllocationReleased, false)
	if response := handler.Handle(context.Background(), update(t, device, reservedDisabled, adopted)); !response.Allowed {
		t.Fatalf("an adoption after an ordinary release was denied: %+v", response.Result)
	}
}

func TestAnAdoptionIsRefusedForEachInvalidCombination(t *testing.T) {
	for name, test := range map[string]struct {
		from, to func(*metal.MachineCapacity)
		setup    func(*testing.T, *Handler, *inventory.Device)
		want     string
	}{
		"Enabled": {reservedDisabled, func(c *metal.MachineCapacity) {
			adopted(c)
			enable(c)
		}, nil, "stays Disabled"},
		"enabling adopted capacity": {adopted, func(c *metal.MachineCapacity) {
			adopted(c)
			enable(c)
		}, nil, "stays Disabled"},
		"the Reclaim release policy": {reservedDisabled, func(c *metal.MachineCapacity) {
			adopted(c)
			c.Spec.ReservationReleasePolicy = metal.ReservationReleaseReclaim
		}, nil, "Retain"},
		"no reservation": {reservedDisabled, func(c *metal.MachineCapacity) {
			adopted(c)
			c.Spec.ReservedFor = nil
		}, nil, "reservedFor"},
		"a Namespace reservation": {reservedDisabled, func(c *metal.MachineCapacity) {
			adopted(c)
			c.Spec.ReservedFor = &metal.TypedReference{Kind: "Namespace", Name: "consumer-example"}
		}, nil, "reservedFor"},
		"no cleaning policy": {reservedDisabled, func(c *metal.MachineCapacity) {
			adopted(c)
			c.Spec.CleaningPolicyRef.Name = ""
		}, nil, "cleaning policy"},
		"an unresolved cleaning policy": {reservedDisabled, func(c *metal.MachineCapacity) {
			adopted(c)
			c.Spec.CleaningPolicyRef.Name = "missing"
		}, nil, "does not"},
		"no CPU": {reservedDisabled, func(c *metal.MachineCapacity) {
			adopted(c)
			c.Spec.Adoption.Hardware.CPU = metal.HardwareCPU{}
		}, nil, "CPU"},
		"no memory": {reservedDisabled, func(c *metal.MachineCapacity) {
			adopted(c)
			c.Spec.Adoption.Hardware.Memory.Capacity = "lots"
		}, nil, "memory"},
		"an inactive Device": {reservedDisabled, adopted, func(t *testing.T, handler *Handler, device *inventory.Device) {
			setLifecycle(t, handler, device, inventory.DeviceDecommissioning)
		}, "Active"},
		"setting it while bound": {reservedDisabled, adopted, func(t *testing.T, handler *Handler, device *inventory.Device) {
			allocationOn(t, handler, device, "alloc-bound", metal.AllocationActive, false)
		}, "holds the capacity"},
		"clearing it while bound": {adopted, cleared, func(t *testing.T, handler *Handler, device *inventory.Device) {
			allocationOn(t, handler, device, "alloc-bound", metal.AllocationActive, true)
		}, "holds the capacity"},
		"changing it while bound": {adopted, func(c *metal.MachineCapacity) {
			adopted(c)
			c.Spec.Adoption.Hardware.CPU.Cores = 48
		}, func(t *testing.T, handler *Handler, device *inventory.Device) {
			allocationOn(t, handler, device, "alloc-bound", metal.AllocationActive, true)
		}, "holds the capacity"},
		"adopting a released adoption again": {reservedDisabled, adopted, func(t *testing.T, handler *Handler, device *inventory.Device) {
			allocationOn(t, handler, device, "alloc-adopted", metal.AllocationReleased, true)
		}, "adopted this Device before"},
	} {
		t.Run(name, func(t *testing.T) {
			handler, device := stageTwo(t)
			if test.setup != nil {
				test.setup(t, handler, device)
			}
			response := handler.Handle(context.Background(), update(t, device, test.from, test.to))
			if response.Allowed || !strings.Contains(response.Result.Message, test.want) {
				t.Fatalf("%s: %+v, want a denial naming %q", name, response.Result, test.want)
			}
		})
	}
}

// TestABoundAdoptionKeepsItsMachineWhenTheReservationClears clears the
// reservation of bound adopted capacity: admitted, as the Retain policy
// keeps the Machine on its server.
func TestABoundAdoptionKeepsItsMachineWhenTheReservationClears(t *testing.T) {
	handler, device := stageTwo(t)
	allocationOn(t, handler, device, "alloc-bound", metal.AllocationActive, true)
	unreserved := func(c *metal.MachineCapacity) {
		adopted(c)
		c.Spec.ReservedFor = nil
	}
	if response := handler.Handle(context.Background(), update(t, device, adopted, unreserved)); !response.Allowed {
		t.Fatalf("clearing the reservation of bound adopted capacity was denied: %+v", response.Result)
	}
}

func TestAnAdoptionIsRefusedOnCreateAndOnPlannedCapacity(t *testing.T) {
	handler, device := stageTwo(t)
	request := registrationRequest(t, device)
	changeCapacity(&request, func(c *metal.MachineCapacity) {
		c.Spec.Adoption = &metal.MachineAdoption{Hardware: metal.Hardware{CPU: metal.HardwareCPU{Architecture: "amd64", Cores: 24}, Memory: metal.HardwareMemory{Capacity: "128Gi"}}}
	})
	if response := handler.Handle(context.Background(), request); response.Allowed || !strings.Contains(response.Result.Message, "update of registered capacity") {
		t.Fatalf("an adoption at registration: %+v", response.Result)
	}
	previous := planned(t, device)
	next := *previous.DeepCopyObject().(*metal.MachineCapacity)
	adopted(&next)
	request = registrationRequest(t, device)
	request.Operation, request.Object, request.OldObject = admissionv1.Update, capacityRaw(t, &next), capacityRaw(t, &previous)
	if response := handler.Handle(context.Background(), request); response.Allowed || !strings.Contains(response.Result.Message, "planned capacity adopts nothing") {
		t.Fatalf("an adoption of planned capacity: %+v", response.Result)
	}
}
