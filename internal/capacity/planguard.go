package capacity

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// Disqualified is a Device that a change of the stored plans takes off sale.
type Disqualified struct {
	Device string
	// Reason is why it is no longer Prepared: custody.ReasonNoCurrentPlan,
	// custody.ReasonPlanAmbiguous or custody.ReasonPlanChanged.
	Reason string
}

// UnreadableError is a list Disqualifies could not read. It wraps the cause.
type UnreadableError struct {
	Resource schema.GroupResource
	Err      error
}

func (e *UnreadableError) Error() string { return fmt.Sprintf("list %s: %v", e.Resource, e.Err) }
func (e *UnreadableError) Unwrap() error { return e.Err }

// Disqualifies returns the namespace's Devices, sorted by name, whose
// qualification counts now and would not once change is applied to the stored
// plans. It decides as the projector does. A server does not count when
// discovery found another identity than the Device records, or when current
// discovery shows another BMC key than commissioning recorded. Old discovery
// is temporary, so a server with it counts.
//
// Every list is read once, first, and one that cannot be read is an
// *UnreadableError: the projector reads forbidden allocations as not
// Prepared, which here would hide a server that is on sale.
func Disqualifies(ctx context.Context, reader client.Reader, namespace string, change func([]ops.DeviceCommissioningPlan) []ops.DeviceCommissioningPlan) ([]Disqualified, error) {
	var devices inventory.DeviceList
	var plans ops.DeviceCommissioningPlanList
	var commissionings ops.DeviceCommissioningList
	var allocations metal.MachineAllocationList
	for _, read := range []struct {
		resource schema.GroupResource
		into     client.ObjectList
	}{
		{schema.GroupResource{Group: inventory.GroupVersion.Group, Resource: "devices"}, &devices},
		{schema.GroupResource{Group: ops.GroupVersion.Group, Resource: "devicecommissioningplans"}, &plans},
		{schema.GroupResource{Group: ops.GroupVersion.Group, Resource: "devicecommissionings"}, &commissionings},
		{schema.GroupResource{Group: metal.GroupVersion.Group, Resource: "machineallocations"}, &allocations},
	} {
		if err := reader.List(ctx, read.into, client.InNamespace(namespace)); err != nil {
			return nil, &UnreadableError{Resource: read.resource, Err: err}
		}
	}
	before := planReader{plans: plans.Items, commissionings: commissionings.Items, allocations: allocations.Items}
	after := before
	after.plans = change(slices.Clone(plans.Items))
	var out []Disqualified
	for index := range devices.Items {
		device := &devices.Items[index]
		if inventory.LifecycleOf(device) == inventory.DeviceRetired || !device.DeletionTimestamp.IsZero() || inventory.CapacityBackingError(device) != nil || custody.IdentityMismatched(device) {
			continue
		}
		prepared, healthy, err := qualified(ctx, before, device)
		if err != nil {
			return nil, err
		}
		if prepared.Status != metav1.ConditionTrue || healthy.Reason == custody.ReasonIdentityChanged {
			continue
		}
		if prepared, _, err = qualified(ctx, after, device); err != nil {
			return nil, err
		}
		if prepared.Status != metav1.ConditionTrue {
			out = append(out, Disqualified{Device: device.Name, Reason: prepared.Reason})
		}
	}
	slices.SortFunc(out, func(a, b Disqualified) int { return strings.Compare(a.Device, b.Device) })
	return out, nil
}

// qualified projects the Device's Prepared and Healthy conditions.
func qualified(ctx context.Context, reader client.Reader, device *inventory.Device) (prepared, healthy metav1.Condition, err error) {
	var in custody.CapacityInputs
	if err := (&Projector{Reader: reader}).qualification(ctx, device, &in); err != nil {
		return prepared, healthy, err
	}
	conditions := custody.ProjectCapacity(in).Conditions
	return *apiMeta.FindStatusCondition(conditions, custody.ConditionPrepared), *apiMeta.FindStatusCondition(conditions, custody.ConditionHealthy), nil
}

// planReader answers qualification's lists from memory, for one set of
// plans. The items are shared, not copied, and qualification only reads them.
type planReader struct {
	plans          []ops.DeviceCommissioningPlan
	commissionings []ops.DeviceCommissioning
	allocations    []metal.MachineAllocation
}

func (r planReader) List(_ context.Context, list client.ObjectList, _ ...client.ListOption) error {
	switch list := list.(type) {
	case *ops.DeviceCommissioningPlanList:
		list.Items = r.plans
	case *ops.DeviceCommissioningList:
		list.Items = r.commissionings
	case *metal.MachineAllocationList:
		list.Items = r.allocations
	default:
		return fmt.Errorf("the plan guard did not read %T", list)
	}
	return nil
}

func (planReader) Get(context.Context, client.ObjectKey, client.Object, ...client.GetOption) error {
	return errors.New("the plan guard reads only lists")
}
