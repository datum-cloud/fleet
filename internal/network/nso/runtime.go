package nso

import (
	"context"
	"errors"
	"net/netip"
	"regexp"
	"strings"

	ops "go.datum.net/fleet/internal/api/operations/v1alpha1"
	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	"go.datum.net/fleet/internal/bootnet"
	"go.datum.net/fleet/internal/custody"
	networkingv1 "go.datum.net/network-services-operator/api/v1alpha"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func RuntimeReservation(ctx context.Context, reader client.Reader, allocation *fleetv1.MachineAllocation, iface, scope string, subnetID uint32) (bootnet.Reservation, error) {
	invalid := errors.New("runtime DHCP requires the allocation's current allocated IPv4 interface claim")
	if reader == nil || allocation.UID == "" || allocation.DeletionTimestamp != nil || allocation.Status.Phase != fleetv1.AllocationActive || allocation.Status.Network == nil || !bootnet.ValidInstance(scope) || subnetID == 0 {
		return bootnet.Reservation{}, invalid
	}
	var recorded *fleetv1.AllocatedInterface
	for index := range allocation.Status.Network.Interfaces {
		candidate := &allocation.Status.Network.Interfaces[index]
		if candidate.Name == iface {
			if recorded != nil {
				return bootnet.Reservation{}, invalid
			}
			recorded = candidate
		}
	}
	if recorded == nil || recorded.Claim.UID == "" || recorded.Claim.Name != ClaimName(allocation.Name, iface) || recorded.Claim.Namespace != recorded.Network.Namespace {
		return bootnet.Reservation{}, invalid
	}
	var claim networkingv1.NetworkInterfaceClaim
	if err := reader.Get(ctx, client.ObjectKey{Namespace: recorded.Claim.Namespace, Name: recorded.Claim.Name}, &claim); err != nil {
		return bootnet.Reservation{}, err
	}
	if string(claim.UID) != recorded.Claim.UID || claim.DeletionTimestamp != nil || claim.Labels[AllocationLabel] != allocation.Name || allocation.Labels[fleetv1.LabelMachineUID] == "" || claim.Labels[MachineUIDLabel] != allocation.Labels[fleetv1.LabelMachineUID] || claim.Spec.Network.Name != recorded.Network.Name || claim.Spec.InterfaceName != iface || claim.Spec.AttachmentMode != PhysicalMode {
		return bootnet.Reservation{}, invalid
	}
	condition := apiMeta.FindStatusCondition(claim.Status.Conditions, networkingv1.NetworkInterfaceClaimAllocated)
	if condition == nil || condition.Status != metav1.ConditionTrue || condition.ObservedGeneration != claim.Generation {
		return bootnet.Reservation{}, invalid
	}
	mac, ok := bootnet.NormalizeMAC(recorded.Attachment.MACAddress)
	if !ok || recorded.Attachment.Switch == "" || recorded.Attachment.Port == "" {
		return bootnet.Reservation{}, invalid
	}
	address := ""
	for _, assigned := range claim.Status.Addresses {
		parsed, err := netip.ParseAddr(assigned.Address)
		if err != nil || !parsed.Is4() || parsed.IsUnspecified() || address != "" {
			return bootnet.Reservation{}, invalid
		}
		address = parsed.String()
	}
	if address == "" {
		return bootnet.Reservation{}, invalid
	}
	return bootnet.Reservation{Scope: scope, SubnetID: subnetID, Purpose: "runtime", OwnerUID: string(claim.UID), MAC: mac, Address: address}, nil
}

func CheckRuntimeNetwork(reader client.Reader, policy ...func(context.Context, *custody.Admission, ops.RuntimeNetworkInput) error) func(context.Context, *custody.Admission, ops.RuntimeNetworkInput) error {
	return func(ctx context.Context, admission *custody.Admission, input ops.RuntimeNetworkInput) error {
		if len(policy) != 1 || policy[0] == nil {
			return errors.New("runtime installation requires trusted disk, incarnation and scope policy")
		}
		if err := policy[0](ctx, admission, input); err != nil {
			return err
		}
		operation, ok := admission.Operation.(*ops.DeviceInstallation)
		if !ok || operation.Spec.Authority.AllocationRef == nil || !regexp.MustCompile(`^sha256:[a-f0-9]{64}$`).MatchString(input.ConfigDigest) {
			return errors.New("invalid runtime installation input")
		}
		if input.InstallationIncarnation == "" || input.InstallationIncarnation != operation.Labels[ops.LabelInstallationUID] || !strings.HasPrefix(input.Disk, "/dev/disk/by-id/") || strings.ContainsAny(input.Disk, "\x00\r\n") || strings.Contains(input.Disk, "/../") || input.Firmware != "bios" && input.Firmware != "uefi" {
			return errors.New("runtime installation metadata differs from admitted identity")
		}
		var allocation fleetv1.MachineAllocation
		if err := admission.Reader.Get(ctx, client.ObjectKey{Namespace: operation.Namespace, Name: operation.Spec.Authority.AllocationRef.Name}, &allocation); err != nil {
			return err
		}
		if allocation.Annotations[ops.RetainNetworkClaimsAnnotation] != "true" || allocation.Spec.DeviceRef.Name != operation.Spec.DeviceRef.Name || allocation.Labels[fleetv1.LabelDeviceUID] != string(admission.Device.UID) || input.Interface != operation.Spec.BootInterface {
			return errors.New("runtime handoff requires retained claims on the admitted device interface")
		}
		reservation, err := RuntimeReservation(ctx, reader, &allocation, input.Interface, input.Scope, input.SubnetID)
		if err != nil {
			return err
		}
		if reservation.OwnerUID != input.Claim.UID || reservation.Address != input.Address {
			return errors.New("runtime claim address or incarnation differs")
		}
		for _, recorded := range allocation.Status.Network.Interfaces {
			if recorded.Name == input.Interface && (recorded.Claim.Namespace != input.Claim.Namespace || recorded.Claim.Name != input.Claim.Name) {
				return errors.New("runtime claim reference differs")
			}
		}
		return nil
	}
}
