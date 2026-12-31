package v1alpha1

import (
	"errors"
	"regexp"
	"slices"
	"strings"
)

var (
	// ErrUnidentifiedDevice means a Device was recorded without hardware
	// identity and cannot back MachineCapacity.
	ErrUnidentifiedDevice = errors.New("device has no recorded hardware identity and cannot back machine capacity")
	// ErrDeviceIdentityMissing means a Device carries neither a serial nor a
	// system UUID, for example a legacy record whose only identity was pruned.
	ErrDeviceIdentityMissing = errors.New("device has no serial or system UUID and cannot back machine capacity")
)

// CapacityBackingError reports why a Device cannot back a MachineCapacity, or
// nil when this basic identity check passes. Registration applies additional
// paired-identity, alias, incarnation and authorization checks. Recorded identity
// is matching evidence: a nil result is not verification or allocator eligibility.
func CapacityBackingError(device *Device) error {
	if device == nil {
		return ErrDeviceIdentityMissing
	}
	identity := device.Spec.Identity
	if identity.Unidentified || identity.UnidentifiedReason != "" {
		return ErrUnidentifiedDevice
	}
	if identity.Serial == "" && identity.SystemUUID == "" {
		return ErrDeviceIdentityMissing
	}
	return nil
}

var (
	systemUUIDPattern  = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)
	placeholderSerials = []string{"unknown", "none", "n/a", "default string", "to be filled by o.e.m."}
	placeholderUUIDs   = []string{"00000000-0000-0000-0000-000000000000", "ffffffff-ffff-ffff-ffff-ffffffffffff"}
)

// MissingIdentity names each part of the identity registration requires that
// the Device does not record, or records as a placeholder. It is empty when
// the identity is complete. A Device needs no provider host reference, but one
// it has must be whole.
func MissingIdentity(device *Device) []string {
	if errors.Is(CapacityBackingError(device), ErrUnidentifiedDevice) {
		return []string{"a hardware identity"}
	}
	var missing []string
	switch serial := strings.ToLower(strings.TrimSpace(device.Spec.Identity.Serial)); {
	case serial == "":
		missing = append(missing, "a serial")
	case slices.Contains(placeholderSerials, serial):
		missing = append(missing, "a serial that is not a placeholder")
	}
	switch uuid := device.Spec.Identity.SystemUUID; {
	case uuid == "":
		missing = append(missing, "a system UUID")
	case !systemUUIDPattern.MatchString(uuid) || slices.Contains(placeholderUUIDs, uuid):
		missing = append(missing, "a valid system UUID")
	}
	if reference := device.Spec.ProviderHostRef; reference != nil && (strings.TrimSpace(reference.System) == "" || strings.TrimSpace(reference.Type) == "" || strings.TrimSpace(reference.ID) == "") {
		missing = append(missing, "a complete provider host reference")
	}
	return missing
}
