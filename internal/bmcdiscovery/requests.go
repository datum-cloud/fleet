package bmcdiscovery

import (
	"context"
	"time"

	"sigs.k8s.io/controller-runtime/pkg/client"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

const RequestDeviceIndex = "spec.deviceRef.name"

func RequestDevice(o client.Object) []string {
	installation, ok := o.(*ops.DeviceInstallation)
	if !ok || installation.Spec.DeviceRef.Name == "" {
		return nil
	}
	return []string{installation.Spec.DeviceRef.Name}
}

func WantsRefresh(status ops.OperationStatus) bool {
	return status.Phase == ops.PhasePending && status.Reason == custody.ReasonDiscoveryNotCurrent
}

func (r *Reconciler) refreshRequested(ctx context.Context, device *inventory.Device) (bool, error) {
	if r.Requests == nil {
		return false, nil
	}
	var list ops.DeviceInstallationList
	if err := r.Requests.List(ctx, &list, client.InNamespace(device.Namespace), client.MatchingFields{RequestDeviceIndex: device.Name}); err != nil {
		return false, err
	}
	var since time.Time
	for index := range list.Items {
		installation := &list.Items[index]
		if installation.Labels[ops.LabelDeviceUID] != string(device.UID) || !WantsRefresh(installation.Status) {
			continue
		}
		if created := installation.CreationTimestamp.Time; created.After(since) {
			since = created
		}
	}
	if since.IsZero() {
		return false, nil
	}
	discovery := device.Status.Discovery
	return discovery == nil || discovery.LastAttemptAt == nil || discovery.LastAttemptAt.Time.Before(since), nil
}
