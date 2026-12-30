package allocation

import (
	"context"
	"net/netip"
	"sort"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"sigs.k8s.io/controller-runtime/pkg/client"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
)

// BoundAddresses reads the Device the allocation binds, in the provider
// namespace, and returns its host addresses as the Machine shows them. It
// reads the Device itself rather than anything the allocation pinned, so a
// renumbering in the inventory source reaches the Machine. A Device that is
// gone, or that is not the one the allocation bound, shows none.
func BoundAddresses(ctx context.Context, reader client.Reader, namespace string, record *fleetv1.MachineAllocation) ([]fleetv1.MachineAddress, error) {
	if record == nil || record.Spec.DeviceRef.Name == "" {
		return nil, nil
	}
	device := &inventory.Device{}
	switch err := reader.Get(ctx, client.ObjectKey{Namespace: namespace, Name: record.Spec.DeviceRef.Name}, device); {
	case apierrors.IsNotFound(err):
		return nil, nil
	case err != nil:
		return nil, err
	}
	if string(device.UID) != record.Labels[fleetv1.LabelDeviceUID] {
		return nil, nil
	}
	return MachineAddresses(device.Spec.Addresses), nil
}

// MachineAddresses converts a Device's CIDR addresses into Machine
// addresses: the bare IP, its prefix length, family and primary mark. An
// entry that does not parse, or whose family does not match its address, is
// skipped; CRD validation refuses both. The result is sorted primary first,
// then IPv4 before IPv6, then by address and prefix length, so an unchanged
// list always compares equal. It is nil when nothing remains.
func MachineAddresses(addresses []inventory.DeviceAddress) []fleetv1.MachineAddress {
	type parsed struct {
		prefix  netip.Prefix
		primary bool
	}
	var rows []parsed
	for _, address := range addresses {
		prefix, err := netip.ParsePrefix(address.Address)
		if err != nil || prefix.Addr().Zone() != "" || prefix.Addr().Is4In6() {
			continue
		}
		if family(prefix.Addr()) != address.Family {
			continue
		}
		rows = append(rows, parsed{prefix: prefix, primary: address.Primary})
	}
	if len(rows) == 0 {
		return nil
	}
	sort.SliceStable(rows, func(i, j int) bool {
		left, right := rows[i], rows[j]
		if left.primary != right.primary {
			return left.primary
		}
		if left.prefix.Addr().Is4() != right.prefix.Addr().Is4() {
			return left.prefix.Addr().Is4()
		}
		if compared := left.prefix.Addr().Compare(right.prefix.Addr()); compared != 0 {
			return compared < 0
		}
		return left.prefix.Bits() < right.prefix.Bits()
	})
	out := make([]fleetv1.MachineAddress, 0, len(rows))
	for _, row := range rows {
		out = append(out, fleetv1.MachineAddress{
			Address:      row.prefix.Addr().String(),
			PrefixLength: int32(row.prefix.Bits()),
			Family:       family(row.prefix.Addr()),
			Primary:      row.primary,
		})
	}
	return out
}

func family(address netip.Addr) string {
	if address.Is4() {
		return inventory.AddressFamilyIPv4
	}
	return inventory.AddressFamilyIPv6
}
