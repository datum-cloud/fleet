#!/usr/bin/env bash
set -euo pipefail
root=${ROOT:-$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)}
overlay="$root/config/site/dhcp/isolated-example"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
# The base itself must deny its Pod all traffic, whatever an overlay adds.
kustomize build "$root/config/site/dhcp/isolated" > "$work/base.yaml"
kustomize build "$overlay" > "$work/render.yaml"
yq -o=json '.' "$work/render.yaml" | jq -s '.' > "$work/render.json"
yq -o=json '.' "$work/base.yaml" | jq -s '.' > "$work/base.json"
for name in base render; do
  jq -e '
    ([.[] | select(.kind == "StatefulSet") | .spec.template.metadata.labels] | .[0]) as $labels |
    [.[] | select(.kind == "NetworkPolicy") | .spec] ==
      [{podSelector: {matchLabels: $labels}, policyTypes: ["Ingress", "Egress"], ingress: [], egress: []}]
  ' "$work/$name.json" > /dev/null || {
    echo "FAIL: the isolated $name must hold one NetworkPolicy, denying the DHCP Pod all ingress and egress" >&2
    exit 1
  }
done
jq -e '
  length > 0 and
  ([.[] | select(.kind == "Namespace") | .metadata.name] == ["fleet-dhcp-proof"]) and
  all(.[]; .kind == "Namespace" or .metadata.namespace == "fleet-dhcp-proof") and
  all(.[]; .kind != "Secret") and
  ([.[] | select(.kind == "StatefulSet")] | length == 1) and
  all(.[] | select(.kind == "Service"); .spec.clusterIP == "None" and (.spec.type // "ClusterIP") == "ClusterIP") and
  all(.[] | select(.kind == "StatefulSet");
    .spec.replicas == 1 and
    .spec.template.spec.automountServiceAccountToken == false and
    (.spec.template.spec.hostNetwork // false) == false and
    .spec.template.spec.securityContext.runAsNonRoot == true and
    .spec.template.spec.securityContext.runAsUser == 100 and
    .spec.template.spec.securityContext.runAsGroup == 101 and
    .spec.template.spec.securityContext.fsGroup == 101 and
    ([.spec.template.spec.containers[].name] == ["kea", "sync"]) and
    all(.spec.template.spec.containers[], .spec.template.spec.initContainers[];
      .securityContext.allowPrivilegeEscalation == false and
      .securityContext.readOnlyRootFilesystem == true and
      .securityContext.capabilities.drop == ["ALL"] and
      (.securityContext.capabilities.add // [] | length == 0)))
' "$work/render.json" > /dev/null
jq -e '
  . as $resources |
  .[] | select(.kind == "StatefulSet") |
  .spec.template.spec.containers[] | select(.name == "sync") |
  select((.args | index("-feed=$(FLEET_DHCP_FEED_URL)")) != null) |
  select((.args | index("-ca-file=/etc/fleet-dhcp-ca/ca.crt")) != null) |
  select((.args | index("-token-file=/etc/fleet-dhcp/token")) != null) |
  ([.env[] | select(.name == "FLEET_DHCP_FEED_URL") | .valueFrom.configMapKeyRef] | .[0]) as $ref |
  any($resources[]; .kind == "ConfigMap" and .metadata.name == $ref.name and .data[$ref.key] == "https://feed.example.invalid:8081")
' "$work/render.json" > /dev/null
jq -er '.[] | select(.kind == "ConfigMap") | .data["kea-dhcp4.conf"] // empty' "$work/render.json" > "$work/kea.json"
jq -e '
  .Dhcp4.authoritative == false and
  .Dhcp4["interfaces-config"]["dhcp-socket-type"] == "udp" and
  .Dhcp4["control-sockets"] == [{"socket-type":"unix","socket-name":"/run/kea/control/kea4-ctrl-socket"}] and
  (.Dhcp4.subnet4 | length == 1) and
  ([.. | objects | select(has("reservations") or has("pools"))] | length == 0)
' "$work/kea.json" > /dev/null
echo 'PASS isolated consumer render'
