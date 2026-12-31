package v1alpha1

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"

	"k8s.io/apimachinery/pkg/api/meta"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

// ObservedSpec is the Device spec, at one generation, that discovery
// computed conditions against.
type ObservedSpec struct {
	// Generation is the Device generation the spec was read at.
	Generation int64 `json:"generation"`
	// SHA256 is EvidenceSpecSHA256 of the spec at Generation.
	SHA256 string `json:"sha256"`
}

// EvidenceSpecSHA256 is the SHA-256 digest of every Device spec field
// discovery evidence depends on, which is all of spec except addresses. Host
// addresses are bookkeeping from the inventory source: they say nothing about
// the server's identity, hardware or BMC, so a renumbering must not make a
// BMC read stale. Any other spec change changes the digest.
func EvidenceSpecSHA256(spec *DeviceSpec) string {
	relevant := *spec
	relevant.Addresses = nil
	// A struct of plain fields and maps always marshals; json sorts map keys,
	// so the digest is stable.
	raw, _ := json.Marshal(relevant)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// ConditionCurrent reports whether discovery computed the condition against
// the Device's spec as it now stands. That is so at the Device's generation,
// and also at the generation status.observedSpec records when the spec has
// changed since only in spec.addresses. Without an observedSpec, or with one
// for another generation, only the Device's generation counts.
//
// Readers use it rather than comparing generations, so that an address
// edit does not make evidence stale even before discovery carries its
// conditions to the new generation.
func ConditionCurrent(device *Device, condition *metav1.Condition) bool {
	if condition == nil {
		return false
	}
	if condition.ObservedGeneration == device.Generation {
		return true
	}
	observed := device.Status.ObservedSpec
	return observed != nil && observed.SHA256 != "" && condition.ObservedGeneration == observed.Generation &&
		observed.SHA256 == EvidenceSpecSHA256(&device.Spec)
}

// CurrentCondition returns the Device's condition of the given type when
// ConditionCurrent holds for it, and nil otherwise.
func CurrentCondition(device *Device, kind string) *metav1.Condition {
	condition := meta.FindStatusCondition(device.Status.Conditions, kind)
	if !ConditionCurrent(device, condition) {
		return nil
	}
	return condition
}
