package multiplane

import (
	"context"
	"fmt"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	meta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"

	"go.datum.net/fleet/internal/allocation"
	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleet "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
)

// The failure scenarios of #174's acceptance tests. Each phase checks one
// outcome through the provider project API and never writes custody.

// AdmitInstallSecond creates consumer B's installation and returns
// ErrAdmittedUnknown once custody admitted it.
func (r *Runner) AdmitInstallSecond(ctx context.Context) error { return r.admitIndex(ctx, 1) }

// ReallocateSecond allocates consumer B's Machine again after the customer
// created it anew, so the Redfish suite runs a later cycle of the same
// server. The new Machine is protected first, as Allocate protects the
// first ones.
func (r *Runner) ReallocateSecond(ctx context.Context) error {
	b, err := r.request(ctx, 1)
	if err != nil {
		return err
	}
	if err := b.protect(ctx); err != nil {
		return err
	}
	return r.Reuse(ctx)
}

// InstallSecond installs consumer B's Machine and publishes it Ready.
func (r *Runner) InstallSecond(ctx context.Context) error { return r.InstallIndex(ctx, 1) }

// TenantIsolation runs while consumer A holds the Device and consumer B
// holds nothing. B's project serves no Device API, and an installation the
// Metal provider names for B's allocation, which never held the Device, is
// refused by custody admission for HolderMismatch before anything is
// delivered, with custody's fence unchanged. The holder check is the guard
// this proves.
func (r *Runner) TenantIsolation(ctx context.Context) error {
	if err := r.Consumers[1].API.List(ctx, &ops.DeviceCustodyList{}); !meta.IsNoMatchError(err) && !apierrors.IsNotFound(err) {
		return fmt.Errorf("%w: a consumer project serves Device custody: %v", errTerminal, err)
	}
	if err := r.Consumers[1].API.List(ctx, &ops.DeviceInstallationList{}); !meta.IsNoMatchError(err) && !apierrors.IsNotFound(err) {
		return fmt.Errorf("%w: a consumer project serves Device operations: %v", errTerminal, err)
	}
	q, err := r.request(ctx, 1)
	if err != nil {
		return err
	}
	before := &ops.DeviceCustody{}
	if err := r.Provider.API.Get(ctx, client.ObjectKey{Namespace: DeviceNamespace, Name: Device}, before); err != nil {
		return err
	}
	if before.Spec.Holder.Type != ops.HolderAllocation {
		return fmt.Errorf("%w: consumer A does not hold the Device", errTerminal)
	}
	var install fleet.Installation
	if err := q.project.API.Get(ctx, client.ObjectKey{Namespace: Namespace, Name: "debian-pxe"}, &install); err != nil {
		return err
	}
	device := &inventory.Device{}
	if err := r.Provider.API.Get(ctx, client.ObjectKey{Namespace: DeviceNamespace, Name: Device}, device); err != nil {
		return err
	}
	unheld := allocation.Name(q.alloc.Machine)
	consumer, err := r.Resolve(ctx, q.alloc.Machine.Consumer)
	if err != nil {
		return err
	}
	resolved, err := ImageCatalog(r.Provider.API).Resolve(ctx, consumer, &install)
	if err != nil {
		return err
	}
	// B's allocation takes this name once B reuses the Device, so the refused
	// installation names a synthetic Installation UID to keep its name apart
	// from B's later installation. It labels the current Device incarnation,
	// as the Metal provider does, so admission reaches the holder check.
	const request = "00000000-0000-4000-8000-000000000174"
	operation := &ops.DeviceInstallation{}
	key := client.ObjectKey{Namespace: DeviceNamespace, Name: custody.InstallationName(unheld, request)}
	if err := r.Provider.API.Get(ctx, key, operation); apierrors.IsNotFound(err) {
		operation = &ops.DeviceInstallation{
			ObjectMeta: metav1.ObjectMeta{Name: key.Name, Namespace: key.Namespace, Labels: map[string]string{
				ops.LabelDeviceUID: string(device.UID), ops.LabelInstallationUID: request}},
			Spec: ops.DeviceInstallationSpec{
				OperationEnvelope: ops.OperationEnvelope{Creator: r.Allocator.ProviderCreator, DeviceRef: ops.DeviceReference{Name: device.Name},
					Authority: ops.Authority{AllocationRef: &ops.LocalReference{Name: unheld}}},
				Image: ops.ImageInput{Name: resolved.Name, Digest: resolved.Definition.Digest, FirmwareModes: resolved.Definition.FirmwareModes}, BootInterface: "primary", TargetDisks: []string{"disk-0"}, Delivery: ops.DeliveryInput{Method: ops.DeliveryNetworkBoot},
			},
		}
		if err := r.Provider.API.Create(ctx, operation); err != nil {
			return err
		}
	} else if err != nil {
		return err
	}
	switch phase := operation.Status.Phase; {
	case phase == ops.PhaseFailed && operation.Status.Reason == custody.ReasonHolderMismatch:
	case phase.Ended() || phase.Running():
		return fmt.Errorf("%w: the unheld installation is %s: %s", errTerminal, phase, operation.Status.Reason)
	default:
		return fmt.Errorf("%w: the unheld installation is %q", errPending, phase)
	}
	after := &ops.DeviceCustody{}
	if err := r.Provider.API.Get(ctx, client.ObjectKey{Namespace: DeviceNamespace, Name: Device}, after); err != nil {
		return err
	}
	if after.Spec.Fence != before.Spec.Fence || after.Spec.ActiveOperation != nil || operation.Status.Fence != 0 {
		return fmt.Errorf("%w: the refused installation changed custody", errTerminal)
	}
	fmt.Println("tenant-isolation: consumer B's project has no Device API; an installation for its unheld allocation was refused for HolderMismatch with the fence unchanged")
	return nil
}
