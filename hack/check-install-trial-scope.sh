#!/usr/bin/env bash
set -euo pipefail

if [[ $# != 5 ]]; then
  echo "usage: $0 PROVIDER_PROJECT TRIAL_PROJECT NAMESPACE OFFERING CAPACITY" >&2
  exit 2
fi
provider=$1 trial=$2 namespace=$3 offering=$4 capacity=$5
[[ -n $provider && -n $trial && $provider != "$trial" && -n $namespace && -n $offering && -n $capacity ]] || exit 2
read_provider() { datumctl --project "$provider" get "$@" -n "$namespace" -o json; }

product=$(read_provider machineoffering "$offering")
pool=$(jq -ce --arg ns "$namespace" '
  select(.metadata.deletionTimestamp == null and .spec.capacity.reservedOnly == true)
  | .spec.capacity.machineCapacities | select(.namespace == $ns)
  | (.selector // {}) | select((.matchExpressions // [] | length) == 0)
  | (.matchLabels // {})' <<<"$product") || { echo 'Requires a reserved-only offering with a same-namespace matchLabels selector.' >&2; exit 1; }
inventory=$(read_provider machinecapacities)
jq -e --argjson pool "$pool" --arg name "$capacity" --arg project "$trial" '
  {apiGroup:"resourcemanager.miloapis.com",kind:"Project",name:$project} as $tenant
  | [.items[] | (.metadata.labels // {}) as $labels | select(all($pool | to_entries[]; $labels[.key] == .value))] as $matches
  | [$matches[] | select(.metadata.name == $name and .metadata.deletionTimestamp == null and .spec.allocationPolicy == "Enabled" and .spec.deviceRef.name != null)] as $target
  | if ($target|length) != 1 then error("target is not an enabled member of this pool")
    elif ($target[0].spec.reservedFor != null and $target[0].spec.reservedFor != $tenant) then error("target is reserved for another tenant")
    elif any($matches[]; .metadata.name != $name and .spec.reservedFor == $tenant) then error("another pool member is reserved for this project")
    else $target[0] | {capacity:.metadata.name,uid:.metadata.uid,resourceVersion:.metadata.resourceVersion,device:.spec.deviceRef.name,reservation:.spec.reservedFor,reservationReleasePolicy:.spec.reservationReleasePolicy} end' <<<"$inventory"
for resource in machines installations; do
  requests=$(datumctl --project "$trial" get "$resource" -A -o json)
  jq -e --arg resource "$resource" 'if (.items|type) != "array" then error("invalid list") elif (.items|length) != 0 then error("trial project already has \(.items|length) \($resource); use an empty trial project") else true end' <<<"$requests" >/dev/null
done
echo 'Scope preflight passed. No objects changed; this is not install authorization.'
