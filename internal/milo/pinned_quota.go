package milo

import (
	"context"
	"slices"

	"go.datum.net/fleet/internal/allocation"
	quota "go.miloapis.com/milo/pkg/apis/quota/v1alpha1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	apiMeta "k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

// PinnedQuota serves only the claim lifetime recorded by a trusted binding.
// It never creates or repairs a claim. Release must be called only after
// terminal release evidence, not as compensation for a failed bind.
type PinnedQuota struct {
	Quota
	Machine  allocation.Machine
	ClaimUID types.UID
}

func (pin PinnedQuota) read(ctx context.Context, machine allocation.Machine) (client.Client, *quota.ResourceClaim, error) {
	if pin.Consumers == nil || machine != pin.Machine || pin.ClaimUID == "" {
		return nil, nil, ErrQuotaInvalid
	}
	api, err := pin.client(ctx, machine)
	if err != nil {
		return nil, nil, err
	}
	claim := &quota.ResourceClaim{}
	if err := api.Get(ctx, client.ObjectKey{Name: ClaimName(machine), Namespace: machine.Namespace}, claim); err != nil {
		return api, nil, err
	}
	if claim.UID != pin.ClaimUID || !matches(machine, claim) || claim.ResourceVersion == "" {
		return nil, nil, ErrQuotaInvalid
	}
	return api, claim, nil
}

func (pin PinnedQuota) Acquire(ctx context.Context, machine allocation.Machine) (string, error) {
	_, claim, err := pin.read(ctx, machine)
	if err != nil {
		return "", err
	}
	granted := apiMeta.FindStatusCondition(claim.Status.Conditions, quota.ResourceClaimGranted)
	allocations := claim.Status.Allocations
	if claim.DeletionTimestamp != nil || !slices.Contains(claim.Finalizers, QuotaFinalizer) || claim.Generation <= 0 || claim.Status.ObservedGeneration != claim.Generation || granted == nil || granted.Status != metav1.ConditionTrue || (granted.ObservedGeneration != 0 && granted.ObservedGeneration != claim.Generation) || len(allocations) != 1 || allocations[0].ResourceType != MachineQuotaResource || allocations[0].Status != "Granted" || allocations[0].AllocatedAmount != 1 {
		return "", ErrQuotaUnknown
	}
	return claim.Name, nil
}

func (pin PinnedQuota) Release(ctx context.Context, machine allocation.Machine) error {
	api, claim, err := pin.read(ctx, machine)
	if api != nil && apierrors.IsNotFound(err) {
		return nil
	}
	if err != nil {
		return err
	}
	if claim.DeletionTimestamp == nil {
		if err := api.Delete(ctx, claim, client.Preconditions{UID: &claim.UID, ResourceVersion: &claim.ResourceVersion}); err != nil {
			return err
		}
	} else if index := slices.Index(claim.Finalizers, QuotaFinalizer); index >= 0 {
		claim.Finalizers = slices.Delete(claim.Finalizers, index, index+1)
		if err := api.Update(ctx, claim); err != nil {
			return err
		}
	}
	return ErrQuotaPending
}
