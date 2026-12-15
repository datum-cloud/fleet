#!/bin/sh
set -eu

rendered=$(mktemp)
trap 'rm -f "$rendered"' EXIT
kustomize build config/standalone >"$rendered"

require_count() {
  expected=$1
  pattern=$2
  actual=$(grep -c -- "$pattern" "$rendered" || true)
  if [ "$actual" -ne "$expected" ]; then
    echo "rendered manifest count for $pattern = $actual, want $expected" >&2
    exit 1
  fi
}

require_count 9 'runAsUser: 65532'
require_count 9 'runAsGroup: 65532'
require_count 9 'fsGroup: 65532'
require_count 24 'defaultMode: 288'
require_count 0 'fleet-plan-approver-token'
require_count 9 'imagePullPolicy: Never'
require_count 6 'suspend: true'
require_count 1 'name: fleet-smoke-reinstall'
require_count 1 '--phase=reinstall'
require_count 1 '--phase=commission'
require_count 1 '--phase=session'
require_count 1 '/fleet-bmc-relay'
require_count 1 '--bmc-session-relay-endpoint=https://fleet-bmc-session-relay.fleet-bmc-session-relay.svc:7443'
require_count 1 'fsGroupChangePolicy: OnRootMismatch'
require_count 0 'mountPath: /var/lib/fleet'
require_count 0 'volumeClaimTemplates:'
require_count 0 'state-dir'

if grep -Eq ':latest|admin-listen-address|standalone:latest' "$rendered"; then
  echo "rendered standalone workload contains a forbidden mutable/admin setting" >&2
  exit 1
fi
