// Package networktelemetry computes a replacement plan without contacting hardware.
package networktelemetry

import (
	"maps"
	"slices"
	"time"

	inventory "go.datum.net/fleet/internal/api/inventory/v1alpha1"
)

// Scope is configured by the executor, independently of inventory. TargetRevision
// must change when the authorized endpoint, credential or hardware binding changes.
type Scope struct {
	Authority, Namespace, Name, UID, TargetRevision string
}

type Mapping struct {
	ComponentID, IfName string
	IfIndex             int32
}

// Approval is a trusted, complete reviewed mapping snapshot, not Device metadata.
type Approval struct {
	Scope                      Scope
	Cluster, Site, DeviceLabel string
	VerifiedAt, ValidUntil     time.Time
	Mappings                   []Mapping
}

type Assignment struct {
	Mapping       Mapping
	CounterLabels map[string]string
}

// Plan replaces only the given scope. Empty Ports withdraws counters and info.
type Plan struct {
	Scope         Scope
	DeviceVersion string
	Ports         []Assignment
	InfoLabels    map[string]string
	Expires       time.Time
}

// Desired accepts only a Device read from the scope's authority. There is no
// fallback to catalog templates, component names, ordinals, or prior plans.
func Desired(scope Scope, device *inventory.Device, approval *Approval, now time.Time) Plan {
	plan := Plan{Scope: scope}
	if device != nil && device.Namespace == scope.Namespace && device.Name == scope.Name && string(device.UID) == scope.UID {
		plan.DeviceVersion = device.ResourceVersion
	}
	if device == nil || approval == nil || scope != approval.Scope || scope.Authority == "" || scope.Namespace == "" || scope.Name == "" || scope.UID == "" || scope.TargetRevision == "" ||
		plan.DeviceVersion == "" || device.DeletionTimestamp != nil || inventory.LifecycleOf(device) != inventory.DeviceActive ||
		approval.Cluster == "" || approval.Site == "" || approval.DeviceLabel == "" || approval.VerifiedAt.IsZero() || now.Before(approval.VerifiedAt) || !now.Before(approval.ValidUntil) {
		return plan
	}
	byID := make(map[string]Mapping)
	indexes := make(map[int32]bool)
	names := make(map[string]bool)
	for _, mapping := range approval.Mappings {
		if mapping.ComponentID == "" || mapping.IfName == "" || mapping.IfIndex <= 0 || byID[mapping.ComponentID].ComponentID != "" || indexes[mapping.IfIndex] || names[mapping.IfName] {
			return plan
		}
		byID[mapping.ComponentID] = mapping
		indexes[mapping.IfIndex] = true
		names[mapping.IfName] = true
	}
	ports := make(map[string]bool)
	for _, component := range device.Spec.Components {
		if _, duplicate := ports[component.ID]; duplicate {
			return plan
		}
		ports[component.ID] = component.Type == "NetworkPort"
	}
	identity := map[string]string{"cluster": approval.Cluster, "site": approval.Site, "device": approval.DeviceLabel,
		"resource_namespace": scope.Namespace, "resource_name": scope.Name, "device_uid": scope.UID}
	for _, id := range slices.Compact(slices.Sorted(slices.Values(device.Spec.NetworkTelemetryPorts))) {
		mapping, approved := byID[id]
		if !ports[id] || !approved {
			continue
		}
		labels := maps.Clone(identity)
		labels["component_id"], labels["interface"] = id, mapping.IfName
		plan.Ports = append(plan.Ports, Assignment{Mapping: mapping, CounterLabels: labels})
	}
	if len(plan.Ports) != 0 {
		plan.InfoLabels, plan.Expires = identity, approval.ValidUntil
	}
	return plan
}

// StaffMatches returns exact-name and exact-label matches, not regexes. The
// adapter must preserve each tuple; independent allowlists create a cross product.
func (plan Plan) StaffMatches() []map[string]string {
	var matches []map[string]string
	add := func(name string, labels map[string]string) {
		match := maps.Clone(labels)
		match["__name__"] = name
		matches = append(matches, match)
	}
	for _, port := range plan.Ports {
		add("fleet_network_receive_bytes_total", port.CounterLabels)
		add("fleet_network_transmit_bytes_total", port.CounterLabels)
	}
	if plan.InfoLabels != nil {
		labels := maps.Clone(plan.InfoLabels)
		labels["component_id"], labels["interface"] = "", ""
		add("fleet_network_device_info", labels)
	}
	return matches
}
