package registration

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	metal "go.datum.net/fleet/internal/api/v1alpha1"
	iam "go.miloapis.com/milo/pkg/apis/iam/v1alpha1"
	admissionv1 "k8s.io/api/admission/v1"
	authenticationv1 "k8s.io/api/authentication/v1"
	authorizationv1 "k8s.io/api/authorization/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/webhook/admission"
)

func capacityRaw(t *testing.T, capacity *metal.MachineCapacity) runtime.RawExtension {
	t.Helper()
	raw, err := json.Marshal(capacity)
	if err != nil {
		t.Fatal(err)
	}
	return runtime.RawExtension{Raw: raw}
}

func clone(capacity *metal.MachineCapacity) *metal.MachineCapacity {
	return capacity.DeepCopyObject().(*metal.MachineCapacity)
}

// Every capacity is governed, whatever its name. Capacity under a name
// other than its DeviceClaim's is refused before anything is read: its
// create and its spec update by the name rule, its status write unless the
// projector makes it. Its delete is judged by the delete rules, so a
// misnamed record left from before the rules can still be removed once it
// is Disabled and nothing uses it.
func TestMisnamedCapacityIsRefused(t *testing.T) {
	handler := &Handler{Projects: []string{"provider"}, Resolve: func(context.Context, string) (Project, error) {
		t.Error("misnamed capacity resolved the provider project")
		return Project{}, errors.New("unavailable")
	}, Authorize: func(context.Context, Project, authenticationv1.UserInfo, authorizationv1.ResourceAttributes) error {
		t.Error("misnamed capacity was authorized against Devices")
		return errors.New("unavailable")
	}}
	synthetic := &metal.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Name: "synthetic-01", Namespace: "default", Labels: map[string]string{"fleet.datumapis.com/capacity-pool": "synthetic"}, Annotations: map[string]string{"example.com/note": "synthetic"}}, Spec: metal.MachineCapacitySpec{DeviceClaimRef: metal.LocalReference{Name: "synthetic-slot"}, DeviceRef: &metal.LocalReference{Name: "synthetic-device"}, AllocationPolicy: "Enabled", ReclaimPolicy: "Retain", CleaningPolicyRef: metal.LocalReference{Name: "synthetic-tenant-reuse-v1"}}}
	changed := clone(synthetic)
	changed.Spec.AllocationPolicy = "Disabled"
	resource := metav1.GroupVersionResource{Group: "metal.datumapis.com", Version: "v1alpha1", Resource: "machinecapacities"}
	requests := map[string]struct {
		request admissionv1.AdmissionRequest
		want    string
	}{
		"create":        {admissionv1.AdmissionRequest{Operation: admissionv1.Create, Object: capacityRaw(t, synthetic)}, "derived from its DeviceClaim"},
		"spec update":   {admissionv1.AdmissionRequest{Operation: admissionv1.Update, Object: capacityRaw(t, changed), OldObject: capacityRaw(t, synthetic)}, "derived from its DeviceClaim"},
		"status update": {admissionv1.AdmissionRequest{Operation: admissionv1.Update, SubResource: "status", Object: capacityRaw(t, changed), OldObject: capacityRaw(t, synthetic)}, "only the capacity projector"},
		"delete":        {admissionv1.AdmissionRequest{Operation: admissionv1.Delete, OldObject: capacityRaw(t, synthetic)}, "disable the capacity before deleting it"},
	}
	for name, test := range requests {
		t.Run(name, func(t *testing.T) {
			request := test.request
			request.Name, request.Namespace, request.Resource = synthetic.Name, synthetic.Namespace, resource
			request.UserInfo = authenticationv1.UserInfo{Username: "operator", Extra: map[string]authenticationv1.ExtraValue{iam.ParentKindExtraKey: {"Project"}, iam.ParentAPIGroupExtraKey: {"resourcemanager.miloapis.com"}, iam.ParentNameExtraKey: {"provider"}}}
			response := handler.Handle(context.Background(), admission.Request{AdmissionRequest: request})
			if response.Allowed || !strings.Contains(response.Result.Message, test.want) {
				t.Fatalf("misnamed capacity: %+v", response.Result)
			}
		})
	}
}

// Registered capacity stays fenced: its registration annotations cannot be
// added, changed or removed, and hand-made capacity cannot adopt them.
func TestMarkerTransitionsAreDenied(t *testing.T) {
	handler, device := fixture(t)
	registration := registrationRequest(t, device)
	var registered metal.MachineCapacity
	if err := json.Unmarshal(registration.Object.Raw, &registered); err != nil {
		t.Fatal(err)
	}
	unmarked := &metal.MachineCapacity{ObjectMeta: metav1.ObjectMeta{Name: "hand-made", Namespace: "default"}, Spec: metal.MachineCapacitySpec{DeviceClaimRef: metal.LocalReference{Name: device.Name}, DeviceRef: &metal.LocalReference{Name: device.Name}, AllocationPolicy: "Disabled", ReclaimPolicy: "Retain"}}
	adopted := clone(unmarked)
	adopted.Annotations = map[string]string{DeviceUIDAnnotation: string(device.UID)}
	enabledAdoption := clone(adopted)
	enabledAdoption.Spec.AllocationPolicy = "Enabled"
	relabeled := clone(&registered)
	relabeled.Labels = map[string]string{"edited": "true"}
	stripped := clone(&registered)
	stripped.Annotations = nil
	changed := clone(&registered)
	changed.Annotations[DeviceUIDAnnotation] = "other"
	partial := clone(&registered)
	delete(partial.Annotations, DeviceUIDAnnotation)
	squatted := clone(unmarked)
	squatted.Name = CapacityName(squatted.Spec.DeviceClaimRef.Name)
	cases := map[string]struct {
		operation   admissionv1.Operation
		subresource string
		object, old *metal.MachineCapacity
	}{
		"marker added":                   {operation: admissionv1.Update, object: adopted, old: unmarked},
		"marker added while enabling":    {operation: admissionv1.Update, object: enabledAdoption, old: unmarked},
		"marker removed":                 {operation: admissionv1.Update, object: stripped, old: &registered},
		"marker changed":                 {operation: admissionv1.Update, object: changed, old: &registered},
		"one marker removed":             {operation: admissionv1.Update, object: partial, old: &registered},
		"marked update of another field": {operation: admissionv1.Update, object: relabeled, old: &registered},
		"marked delete":                  {operation: admissionv1.Delete, old: &registered},
		"marked status when routed":      {operation: admissionv1.Update, subresource: "status", object: &registered, old: &registered},
		"derived name without marker":    {operation: admissionv1.Create, object: squatted},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			request := registration
			request.Operation, request.SubResource = test.operation, test.subresource
			request.Object, request.OldObject = runtime.RawExtension{}, runtime.RawExtension{}
			if test.object != nil {
				request.Object, request.Name = capacityRaw(t, test.object), test.object.Name
			}
			if test.old != nil {
				request.OldObject, request.Name = capacityRaw(t, test.old), test.old.Name
			}
			if response := handler.Handle(context.Background(), request); response.Allowed {
				t.Fatal("inventory-backed capacity escaped the gate")
			}
		})
	}
}
