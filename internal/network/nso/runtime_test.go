package nso

import (
	"context"
	"testing"

	fleetv1 "go.datum.net/fleet/internal/api/v1alpha1"
	networkingv1 "go.datum.net/network-services-operator/api/v1alpha"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

func TestRuntimeReservationUsesExistingAllocationClaim(t *testing.T) {
	ctx := context.Background()
	adapter, api, allocation, machine, recorded := fixture(t)
	uid, _, err := adapter.Ensure(ctx, allocation, machine, machine.Spec.NetworkInterfaces[0], recorded)
	if err != nil {
		t.Fatal(err)
	}
	recorded.Claim.UID = string(uid)
	recorded.Attachment = fleetv1.AttachmentPoint{MACAddress: "52:54:00:77:01:0a", Switch: "switch-example", Port: "port-example"}
	allocation.UID = "allocation-uid"
	allocation.Labels = map[string]string{fleetv1.LabelMachineUID: string(machine.UID)}
	allocation.Status.Phase = fleetv1.AllocationActive
	allocation.Status.Network = &fleetv1.AllocationNetwork{Interfaces: []fleetv1.AllocatedInterface{recorded}}
	var claim networkingv1.NetworkInterfaceClaim
	if err := api.Get(ctx, client.ObjectKey{Namespace: recorded.Claim.Namespace, Name: recorded.Claim.Name}, &claim); err != nil {
		t.Fatal(err)
	}
	claim.Status.Conditions = []metav1.Condition{{Type: networkingv1.NetworkInterfaceClaimAllocated, Status: metav1.ConditionTrue, ObservedGeneration: claim.Generation}}
	claim.Status.Addresses = []networkingv1.NetworkInterfaceAddress{{Family: networkingv1.IPv4Protocol, Address: "192.0.2.10"}}
	if err := api.Status().Update(ctx, &claim); err != nil {
		t.Fatal(err)
	}
	reservation, err := RuntimeReservation(ctx, api, allocation, "primary", "runtime", 2)
	if err != nil || reservation.OwnerUID != string(uid) || reservation.Address != "192.0.2.10" || !reservation.Expires.IsZero() {
		t.Fatalf("reservation=%+v err=%v", reservation, err)
	}
	allocation.Status.Network.Interfaces[0].Claim.UID = "replacement"
	if _, err := RuntimeReservation(ctx, api, allocation, "primary", "runtime", 2); err == nil {
		t.Fatal("claim incarnation mismatch accepted")
	}
	allocation.Status.Network.Interfaces[0].Claim.UID = string(uid)
	claim.Status.Conditions[0].ObservedGeneration++
	if err := api.Status().Update(ctx, &claim); err != nil {
		t.Fatal(err)
	}
	if _, err := RuntimeReservation(ctx, api, allocation, "primary", "runtime", 2); err == nil {
		t.Fatal("stale allocation accepted")
	}
}
