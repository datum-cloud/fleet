package milo

import (
	"errors"
	quota "go.miloapis.com/milo/pkg/apis/quota/v1alpha1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"sigs.k8s.io/controller-runtime/pkg/client"
	"testing"
)

func TestPinnedQuotaCannotAcquireOrReleaseReplacement(t *testing.T) {
	ctx := t.Context()
	api := quotaClient(t)
	claim := desired(machine)
	claim.Generation = 1
	claim.Status.ObservedGeneration = 1
	claim.Status.Conditions = []metav1.Condition{{Type: quota.ResourceClaimGranted, Status: metav1.ConditionTrue, ObservedGeneration: 1}}
	claim.Status.Allocations = []quota.ResourceClaimAllocationStatus{{ResourceType: MachineQuotaResource, Status: "Granted", AllocatedAmount: 1}}
	if err := api.Create(ctx, claim); err != nil {
		t.Fatal(err)
	}
	pin := PinnedQuota{Quota: Quota{Consumers: consumers(api, machine.ConsumerUID)}, Machine: machine, ClaimUID: "predecessor"}
	if _, err := pin.Acquire(ctx, machine); !errors.Is(err, ErrQuotaInvalid) {
		t.Fatal(err)
	}
	if err := pin.Release(ctx, machine); !errors.Is(err, ErrQuotaInvalid) {
		t.Fatal(err)
	}
	var live quota.ResourceClaim
	if err := api.Get(ctx, client.ObjectKeyFromObject(claim), &live); err != nil || live.DeletionTimestamp != nil {
		t.Fatalf("replacement touched: %v", err)
	}
	pin.ClaimUID = live.UID
	if _, err := pin.Acquire(ctx, machine); err != nil {
		t.Fatal(err)
	}
	if err := pin.Release(ctx, machine); !errors.Is(err, ErrQuotaPending) {
		t.Fatal(err)
	}
	if _, err := pin.Acquire(ctx, machine); !errors.Is(err, ErrQuotaUnknown) {
		t.Fatal(err)
	}
	if err := pin.Release(ctx, machine); !errors.Is(err, ErrQuotaPending) {
		t.Fatal(err)
	}
	if err := pin.Release(ctx, machine); err != nil {
		t.Fatal(err)
	}
	if _, err := pin.Acquire(ctx, machine); err == nil {
		t.Fatal("missing claim acquired")
	}
	var claims quota.ResourceClaimList
	if err := api.List(ctx, &claims); err != nil || len(claims.Items) != 0 {
		t.Fatalf("claim recreated: %v", err)
	}
}
