package redfishwork

import (
	"context"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"go.datum.net/fleet/internal/runtimeinstallv2"
	"go.datum.net/fleet/internal/site"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type RuntimeAuthorityV2 struct {
	Provider     client.Reader
	Authority    string
	Project      string
	CheckSources func(context.Context, *custody.Admission, ops.RuntimeInstallationV2Input) error
	Now          func() time.Time
}

func (authority RuntimeAuthorityV2) Current(ctx context.Context, assignment site.Assignment) error {
	invalid := errors.New("runtime v2 assignment is not current authorized custody")
	if authority.Provider == nil || authority.Authority == "" || authority.Project == "" || authority.CheckSources == nil {
		return invalid
	}
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	now := authority.Now
	if now == nil {
		now = time.Now
	}
	if _, _, err := RuntimeExpectedV2(assignment); err != nil || !now().Before(assignment.Deadline) {
		return invalid
	}
	var spec ops.DeviceInstallationSpec
	if json.Unmarshal(assignment.Inputs, &spec) != nil {
		return invalid
	}
	expected, _, network, err := runtimeinstallv2.Validate(spec, runtimeOperationUIDV2(assignment), assignment.Fence)
	if err != nil || network.Device.Authority != authority.Authority || network.Device.Project != authority.Project {
		return invalid
	}
	namespace, name, _ := strings.Cut(assignment.Device, "/")
	var operation ops.DeviceInstallation
	if err := authority.Provider.Get(ctx, client.ObjectKey{Namespace: namespace, Name: assignment.Operation.Name}, &operation); err != nil {
		return err
	}
	digest, err := custody.SpecDigest(operation.Spec)
	if err != nil || digest != assignment.InputDigest || operation.DeletionTimestamp != nil || operation.Spec.DeviceRef.Name != name || operation.Status.Admission == nil || operation.Status.Admission.Fence != assignment.Fence || !operation.Status.Phase.Running() || operation.Labels[ops.LabelInstallationUID] != expected.InstallationIncarnation {
		return invalid
	}
	status := operation.Status
	if operation.UID == "" || operation.CreationTimestamp.IsZero() || operation.CreationTimestamp.Time.After(assignment.AdmittedAt) || status.Fence != assignment.Fence || status.InputDigest != assignment.InputDigest || status.Snapshot == nil || !reflect.DeepEqual(*status.Snapshot, assignment.Snapshot) || status.AdmittedAt == nil || !status.AdmittedAt.Time.Equal(assignment.AdmittedAt) || status.Deadline == nil || !status.Deadline.Time.Equal(assignment.Deadline) {
		return invalid
	}
	var device inventory.Device
	if err := authority.Provider.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &device); err != nil {
		return err
	}
	if device.DeletionTimestamp != nil || device.Spec.Lifecycle != inventory.DeviceActive || string(device.UID) != network.Device.UID || operation.Labels[ops.LabelDeviceUID] != string(device.UID) || device.Generation != assignment.Snapshot.DeviceGeneration {
		return invalid
	}
	bootMatches := false
	for _, iface := range device.Spec.Interfaces {
		if iface.Name == spec.BootInterface && iface.MACAddress == expected.BootPermanentMAC {
			bootMatches = true
		}
	}
	if !bootMatches {
		return invalid
	}
	checkCustody := func() error {
		var held ops.DeviceCustody
		if err := authority.Provider.Get(ctx, client.ObjectKey{Namespace: namespace, Name: name}, &held); err != nil {
			return err
		}
		active := held.Spec.ActiveOperation
		if held.DeletionTimestamp != nil || held.Spec.State != ops.CustodyVerified || held.Labels[ops.LabelDeviceUID] != string(device.UID) || held.Spec.Fence != assignment.Fence || active == nil || !active.Phase.Running() || active.OperationReference != assignment.Operation || active.Fence != assignment.Fence || active.InputDigest != assignment.InputDigest || !reflect.DeepEqual(active.Snapshot, assignment.Snapshot) || !active.Deadline.Time.Equal(assignment.Deadline) || !active.AdmittedAt.Time.Equal(assignment.AdmittedAt) || !now().Before(assignment.Deadline) || ctx.Err() != nil {
			return invalid
		}
		return nil
	}
	if err := checkCustody(); err != nil {
		return err
	}
	if err := authority.CheckSources(ctx, &custody.Admission{Operation: &operation, Device: &device, Reader: authority.Provider}, *spec.RuntimeV2); err != nil {
		return err
	}
	return checkCustody()
}
