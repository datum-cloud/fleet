package registration

import (
	"errors"
	"strings"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ObservedCompletionUUID evaluates discovery evidence only. It does not check
// caller authority, reserve an identity, mutate the Device or admit capacity.
func ObservedCompletionUUID(device *inventory.Device, now time.Time) (string, error) {
	if device == nil || device.UID == "" || device.ResourceVersion == "" || device.Generation < 1 || device.DeletionTimestamp != nil || inventory.LifecycleOf(device) != inventory.DeviceActive || device.Spec.ClaimRef.Name == "" || device.Spec.Identity.SystemUUID != "" || device.Spec.BMC == nil || device.Spec.BMC.Endpoint == "" {
		return "", errors.New("expected an active, persisted, serial-only Device with a claim and BMC endpoint")
	}
	discovery := device.Status.Discovery
	if discovery == nil || discovery.Inventory == nil || discovery.LastAttemptAt == nil || discovery.LastAttemptEndpoint != device.Spec.BMC.Endpoint {
		return "", errors.New("no complete observation for the current endpoint")
	}
	read := discovery.Inventory
	age := now.Sub(read.ObservedAt.Time)
	if read.Endpoint != device.Spec.BMC.Endpoint || !read.ObservedAt.Equal(discovery.LastAttemptAt) || age < 0 || age > 15*time.Minute || len(read.Systems) == 0 {
		return "", errors.New("latest attempt must have freshly observed the server at the current endpoint")
	}
	for _, kind := range []string{inventory.ConditionAuthenticated, inventory.ConditionDiscovered, inventory.ConditionIdentityMatched, inventory.ConditionPublicKeyUnique} {
		condition := meta.FindStatusCondition(device.Status.Conditions, kind)
		if condition == nil || condition.Status != metav1.ConditionTrue || condition.ObservedGeneration != device.Generation {
			return "", errors.New("missing current discovery condition: " + kind)
		}
	}
	// A server may report more than one System, such as a GPU baseboard
	// beside the host. The host is the one System that reports the recorded
	// serial, and no other System may share its UUID.
	var system *inventory.ObservedSystem
	for i := range read.Systems {
		if read.Systems[i].SerialNumber != device.Spec.Identity.Serial {
			continue
		}
		if system != nil {
			return "", errors.New("more than one observed system reports the inventory serial")
		}
		system = &read.Systems[i]
	}
	if system == nil {
		return "", errors.New("observed serial differs from inventory")
	}
	for i := range read.Systems {
		if &read.Systems[i] != system && strings.EqualFold(read.Systems[i].UUID, system.UUID) {
			return "", errors.New("another observed system reports the same UUID")
		}
	}
	candidate := *device
	candidate.Spec.Identity.SystemUUID = system.UUID
	if !eligible(&candidate) {
		return "", errors.New("serial and observed UUID do not satisfy registration identity requirements")
	}
	return system.UUID, nil
}
