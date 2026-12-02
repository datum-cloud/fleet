package site

import (
	"context"
	"errors"
	"fmt"
	"os"
	"reflect"
	"strings"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/custody"
	"k8s.io/client-go/dynamic"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

type FirstUse struct {
	ExclusiveIdleFirstUse bool   `json:"exclusiveIdleFirstUse"`
	Evidence              string `json:"evidence"`
	DeviceRevision        string `json:"deviceResourceVersion"`
	CustodyUID            string `json:"custodyUID"`
	CustodyRevision       string `json:"custodyResourceVersion"`
}

func (review FirstUse) valid() bool {
	return review.ExclusiveIdleFirstUse && strings.TrimSpace(review.Evidence) != "" && review.DeviceRevision != "" && review.CustodyUID != "" && review.CustodyRevision != ""
}

func verifyFirstUse(ctx context.Context, fleet client.Reader, entry MemberEnrollment) error {
	namespace, name, _ := strings.Cut(entry.Binding.Device, "/")
	key := client.ObjectKey{Namespace: namespace, Name: name}
	var asset inventory.Device
	if err := fleet.Get(ctx, key, &asset); err != nil {
		return err
	}
	if string(asset.UID) != entry.Binding.UID || asset.ResourceVersion != entry.FirstUse.DeviceRevision || asset.DeletionTimestamp != nil || inventory.LifecycleOf(&asset) != inventory.DeviceActive || asset.Spec.BMC == nil || asset.Spec.BMC.Endpoint != entry.Target.Endpoint || asset.Spec.Identity.SystemUUID != entry.Target.SystemUUID {
		return errors.New("Device revision, lifecycle or physical target differs from first-use review")
	}
	var held ops.DeviceCustody
	if err := fleet.Get(ctx, key, &held); err != nil {
		return err
	}
	pristine := ops.DeviceCustodySpec{DeviceRef: ops.DeviceReference{Name: name}, State: ops.CustodyUnverified, Holder: ops.Holder{Type: ops.HolderNone}}
	if string(held.UID) != entry.FirstUse.CustodyUID || held.ResourceVersion != entry.FirstUse.CustodyRevision || held.Labels[ops.LabelDeviceUID] != entry.Binding.UID || held.DeletionTimestamp != nil || !reflect.DeepEqual(held.Spec, pristine) {
		return errors.New("custody does not match the reviewed pristine Unverified/None revision")
	}
	var allocations metal.MachineAllocationList
	if err := fleet.List(ctx, &allocations, client.InNamespace(namespace)); err != nil {
		return err
	}
	for _, allocation := range allocations.Items {
		if allocation.Spec.DeviceRef.Name == name || allocation.Labels[ops.LabelDeviceUID] == entry.Binding.UID {
			return errors.New("Device has allocation history")
		}
	}
	registry, err := custody.DefaultRegistry()
	if err != nil {
		return err
	}
	for _, kind := range registry.Kinds() {
		list := kind.NewList()
		if err := fleet.List(ctx, list, client.InNamespace(namespace)); err != nil {
			return err
		}
		for _, operation := range kind.Items(list) {
			if operation.Envelope().DeviceRef.Name == name || operation.GetLabels()[ops.LabelDeviceUID] == entry.Binding.UID {
				return fmt.Errorf("Device has %s history", kind.GVK.Kind)
			}
		}
	}
	return nil
}

func bootstrapJournal(ctx context.Context, api dynamic.ResourceInterface, fleet, credentials client.Reader, directory, root string, entry MemberEnrollment) (MemberEnrollment, error) {
	store, err := OpenStore(root, nil)
	if err != nil {
		return entry, err
	}
	if _, err := os.Lstat(store.deviceDir(entry.Binding.Device)); !errors.Is(err, os.ErrNotExist) {
		return entry, errors.New("cannot exclude existing filesystem Device history")
	}
	if err := verifyFirstUse(ctx, fleet, entry); err != nil {
		return entry, err
	}
	if err := verifyCredentialBinding(ctx, credentials, entry); err != nil {
		return entry, err
	}
	if err := writeAtomic(directory, "first-use-pending.json", entry); err != nil {
		return entry, err
	}
	entry, err = initializeJournal(ctx, api, entry)
	if err != nil {
		return entry, err
	}
	if err := verifyFirstUse(ctx, fleet, entry); err != nil {
		return entry, err
	}
	return entry, verifyCredentialBinding(ctx, credentials, entry)
}
