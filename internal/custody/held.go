package custody

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	metal "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/cleaning"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// ErrServerUnknown means that a Device does not say which server it is, by
// its system UUID, its serial number and the serial number of each drive. No
// search for an earlier holder can then show that there was none.
var ErrServerUnknown = errors.New("custody: the Device does not identify its server")

// ErrHeldMarkDropped means that the stored DeviceCustody definition is older
// than spec.held and spec.wipeProof.
var ErrHeldMarkDropped = errors.New("custody: the API server dropped the record of the server's earlier use; roll out the DeviceCustody definition first")

const maxHeldIdentities = 1024

var placeholderIdentities = []string{"unknown", "none", "n/a", "na", "null", "not specified", "not available", "not present", "invalid", "default string", "to be filled by o.e.m.", "system serial number", "serial number",
	"0", "123456789", "0123456789", "03000200-0400-0500-0006-000700080009"}

// identityKey is the form identities are compared in, or "" for a value that
// identifies nothing: a blank, a placeholder, or one character repeated.
func identityKey(value string) string {
	value = strings.ToLower(strings.TrimSpace(value))
	digits := strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			return r
		}
		return -1
	}, value)
	if digits == "" || slices.Contains(placeholderIdentities, value) || (len(digits) > 1 && strings.Trim(digits, digits[:1]) == "") {
		return ""
	}
	return value
}

func addIdentity(known []string, values ...string) []string {
	for _, value := range values {
		if value = identityKey(value); value != "" && !slices.Contains(known, value) {
			known = append(known, value)
		}
	}
	return known
}

func serverOf(device *inventory.Device) ops.HeldServer {
	var server ops.HeldServer
	if device == nil {
		return server
	}
	server.SystemUUIDs = addIdentity(nil, device.Spec.Identity.SystemUUID)
	server.SerialNumbers = addIdentity(nil, device.Spec.Identity.Serial)
	if system := discoveredSystem(device); system != nil {
		server.SerialNumbers = addIdentity(server.SerialNumbers, system.SerialNumber)
	}
	if storage := cleaning.StorageOf(device); storage != nil {
		for _, drive := range storage.Drives {
			server.DriveSerials = addIdentity(server.DriveSerials, drive.SerialNumber)
		}
	}
	return server
}

func serverKnown(device *inventory.Device) error {
	server, storage := serverOf(device), cleaning.StorageOf(device)
	switch {
	case len(server.SystemUUIDs) == 0:
		return fmt.Errorf("%w: it has no system UUID", ErrServerUnknown)
	case len(server.SerialNumbers) == 0:
		return fmt.Errorf("%w: it has no serial number", ErrServerUnknown)
	case storage == nil || len(storage.Drives) == 0:
		return fmt.Errorf("%w: discovery has not read its drives", ErrServerUnknown)
	case slices.ContainsFunc(storage.Drives, func(drive inventory.ObservedDrive) bool { return identityKey(drive.SerialNumber) == "" }):
		return fmt.Errorf("%w: discovery read a drive with no serial number", ErrServerUnknown)
	}
	return nil
}

func sameServer(a, b ops.HeldServer) bool {
	shared := func(a, b []string) bool {
		return slices.ContainsFunc(a, func(value string) bool { return slices.Contains(b, value) })
	}
	return shared(a.SystemUUIDs, b.SystemUUIDs) || shared(a.SerialNumbers, b.SerialNumbers) || shared(a.DriveSerials, b.DriveSerials)
}

func mergeServer(held *ops.HeldServer, server ops.HeldServer) (bool, error) {
	before := len(held.SystemUUIDs) + len(held.SerialNumbers) + len(held.DriveSerials)
	merged := ops.HeldServer{SystemUUIDs: addIdentity(slices.Clone(held.SystemUUIDs), server.SystemUUIDs...),
		SerialNumbers: addIdentity(slices.Clone(held.SerialNumbers), server.SerialNumbers...), DriveSerials: addIdentity(slices.Clone(held.DriveSerials), server.DriveSerials...)}
	if max(len(merged.SystemUUIDs), len(merged.SerialNumbers), len(merged.DriveSerials)) > maxHeldIdentities {
		return false, fmt.Errorf("custody: the server's record of earlier holders names more than %d identities", maxHeldIdentities)
	}
	held.SystemUUIDs, held.SerialNumbers, held.DriveSerials = merged.SystemUUIDs, merged.SerialNumbers, merged.DriveSerials
	return len(held.SystemUUIDs)+len(held.SerialNumbers)+len(held.DriveSerials) != before, nil
}

// holderTrace is one record that an allocation had a server. pending is set
// for an allocation that has not claimed it yet.
type holderTrace struct {
	record, allocation string
	server             ops.HeldServer
	pending            bool
}

// holderTraces returns every record of an allocation other than except that
// names the Device, or that names this server by any of its identities.
func holderTraces(ctx context.Context, reader client.Reader, namespace, name string, server ops.HeldServer, except string) ([]holderTrace, error) {
	var found []holderTrace
	var custodies ops.DeviceCustodyList
	if err := reader.List(ctx, &custodies, client.InNamespace(namespace)); err != nil {
		return nil, err
	}
	for index := range custodies.Items {
		custody := &custodies.Items[index]
		held := custody.Spec.Held
		if held == nil || (custody.Name == name && held.Allocation == except) || (custody.Name != name && !sameServer(*held, server)) {
			continue
		}
		found = append(found, holderTrace{record: "custody " + custody.Name, allocation: held.Allocation, server: *held})
	}
	var allocations metal.MachineAllocationList
	if err := reader.List(ctx, &allocations, client.InNamespace(namespace)); err != nil {
		return nil, err
	}
	for index := range allocations.Items {
		allocation := &allocations.Items[index]
		var pinned ops.HeldServer
		for _, drive := range allocation.Spec.Drives {
			pinned.DriveSerials = addIdentity(pinned.DriveSerials, drive.SerialNumber)
		}
		if allocation.Name == except || (allocation.Spec.DeviceRef.Name != name && !sameServer(pinned, server)) {
			continue
		}
		phase := allocation.Status.Phase
		found = append(found, holderTrace{record: "allocation " + allocation.Name, allocation: allocation.Name, server: pinned,
			pending: phase != metal.AllocationActive && phase != metal.AllocationReleasing && phase != metal.AllocationReleased})
	}
	var installations ops.DeviceInstallationList
	if err := reader.List(ctx, &installations, client.InNamespace(namespace)); err != nil {
		return nil, err
	}
	var wipes ops.DeviceWipeList
	if err := reader.List(ctx, &wipes, client.InNamespace(namespace)); err != nil {
		return nil, err
	}
	operations := make([]ops.Operation, 0, len(installations.Items)+len(wipes.Items))
	for index := range installations.Items {
		operations = append(operations, &installations.Items[index])
	}
	for index := range wipes.Items {
		operations = append(operations, &wipes.Items[index])
	}
	for _, operation := range operations {
		envelope := operation.Envelope()
		holder := envelope.Authority.AllocationRef
		if holder == nil || holder.Name == except {
			continue
		}
		var ranOn ops.HeldServer
		if snapshot := operation.OperationStatus().Snapshot; snapshot != nil {
			ranOn.SystemUUIDs = addIdentity(nil, snapshot.SystemUUID)
			ranOn.SerialNumbers = addIdentity(nil, snapshot.Extra[SnapshotSerialNumber])
		}
		if envelope.DeviceRef.Name == name || sameServer(ranOn, server) {
			found = append(found, holderTrace{record: "operation " + operation.GetName() + " of allocation " + holder.Name, allocation: holder.Name, server: ranOn})
		}
	}
	return found, nil
}

// EarlierHolder returns the record that shows the Device's server, or one of
// its drives, served an allocation other than except, or "" when none does.
// It counts the mark custody keeps of every server an allocation held, an
// allocation in any phase, and an installation or wipe made under another
// allocation. A record counts when it names the Device, or names this server
// by system UUID, serial number or drive, so a server registered again under
// another name is found. A record is never forgotten because it ended: a
// server it names can hold a customer's data, whatever custody says, until a
// wipe proves otherwise.
//
// It returns ErrServerUnknown for a Device with no record that does not say
// which server it is.
func EarlierHolder(ctx context.Context, reader client.Reader, device *inventory.Device, except string) (string, error) {
	found, err := holderTraces(ctx, reader, device.Namespace, device.Name, serverOf(device), except)
	switch {
	case err != nil:
		return "", err
	case len(found) != 0:
		return found[0].record, nil
	}
	return "", serverKnown(device)
}

// heldMark is the mark custody with none needs, from every record there is,
// or nil when no allocation has held the server.
func (c *Coordinator) heldMark(ctx context.Context, name string, holder ops.Holder, device *inventory.Device) (*ops.HeldServer, error) {
	current := ""
	if holder.AllocationRef != nil {
		current = holder.AllocationRef.Name
	}
	server := serverOf(device)
	found, err := holderTraces(ctx, c.Client, c.config().Namespace, name, server, current)
	if err != nil {
		return nil, err
	}
	found = slices.DeleteFunc(found, func(trace holderTrace) bool { return trace.pending })
	mark := ops.HeldServer{Allocation: current}
	if len(found) != 0 {
		mark.Allocation = found[0].allocation
	}
	if mark.Allocation == "" {
		return nil, nil
	}
	for _, known := range append([]holderTrace{{server: server}}, found...) {
		if _, err := mergeServer(&mark, known.server); err != nil {
			return nil, err
		}
	}
	return &mark, nil
}

// markHeld gives custody the mark of a server an allocation held. It adds
// what discovery learned since while an allocation holds the server. A
// server nobody holds is looked up once for each start of the manager, and
// again when discovery learns more of which server it is, because every claim
// writes the mark itself.
func (c *Coordinator) markHeld(ctx context.Context, custody *ops.DeviceCustody, device *inventory.Device) (Outcome, error) {
	holder := custody.Spec.Holder
	if custody.Spec.Held == nil {
		looked := fmt.Sprint(serverOf(device))
		if seen, _ := c.unheld.Load(custody.UID); seen == looked && holder.AllocationRef == nil && device != nil && custody.DeletionTimestamp.IsZero() {
			return Outcome{}, nil
		}
		mark, err := c.heldMark(ctx, custody.Name, holder, device)
		if err != nil {
			return Outcome{}, err
		}
		if mark == nil {
			c.unheld.Store(custody.UID, looked)
			return Outcome{}, nil
		}
		custody.Spec.Held = mark
	} else {
		if holder.AllocationRef == nil || device == nil || custody.Labels[ops.LabelDeviceUID] != string(device.UID) {
			return Outcome{}, nil
		}
		if changed, err := mergeServer(custody.Spec.Held, serverOf(device)); err != nil || !changed {
			return Outcome{}, err
		}
	}
	before := custody.ResourceVersion
	outcome, err := c.writeCustody(ctx, custody)
	if err == nil && custody.ResourceVersion == before {
		latest := &ops.DeviceCustody{}
		if err := c.Client.Get(ctx, client.ObjectKeyFromObject(custody), latest); client.IgnoreNotFound(err) != nil {
			return Outcome{}, err
		} else if err == nil && latest.ResourceVersion == before {
			return Outcome{}, ErrHeldMarkDropped
		}
	}
	return outcome, err
}

// keepsMark asks the API server, without storing anything, whether it would
// keep the mark and the wipe's proof that custody is about to be written with. A conflict decides
// nothing, because the write that follows meets it too.
func (c *Coordinator) keepsMark(ctx context.Context, custody *ops.DeviceCustody) error {
	object, err := runtime.DefaultUnstructuredConverter.ToUnstructured(custody)
	if err != nil {
		return err
	}
	asked := &unstructured.Unstructured{Object: object}
	asked.SetGroupVersionKind(ops.GroupVersion.WithKind("DeviceCustody"))
	if err := c.Client.Update(ctx, asked, client.DryRunAll); apierrors.IsConflict(err) {
		return nil
	} else if err != nil {
		return err
	}
	_, held, err := unstructured.NestedMap(asked.Object, "spec", "held")
	_, proof, proofErr := unstructured.NestedMap(asked.Object, "spec", "wipeProof")
	if err := errors.Join(err, proofErr); err != nil || !held || (custody.Spec.WipeProof != nil && !proof) {
		return errors.Join(ErrHeldMarkDropped, err)
	}
	return nil
}
