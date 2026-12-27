#!/usr/bin/env bash
# Decides which ci.yml jobs a pull request can skip, and holds the required
# check to that decision.
#
#   ci-skip.sh jobs     reads changed paths, one a line, and prints the jobs
#                       to skip as a JSON array
#   ci-skip.sh unread   prints the tracked files whose change skips the Go
#                       jobs. The Go jobs delete them first, so a test that
#                       reads one fails until the file is listed as read.
#   ci-skip.sh verdict  reads the required job's needs as JSON and fails
#                       unless every job succeeded, or was skipped and is one
#                       the changes job chose to skip
set -euo pipefail

# kind PATH prints docs, portal or all. A path no rule names is all, so every
# job runs for it.
kind() {
  case $1 in
    # Go tests and the checks job read these.
    docs/development/hardware-catalog.md|\
    docs/operations/standalone-smoke.md|\
    docs/troubleshooting/bmc-faults.md|\
    docs/troubleshooting/bmc-faults.yaml|\
    ui/provider/src/lib/burnin-plan-vector.json|\
    ui/provider/src/lib/commissioning-vectors.json|\
    ui/provider/src/lib/server-status-fixtures/*|\
    ui/provider/src/lib/server-status.ts) echo all ;;
    docs/*|README.md|AGENTS.md) echo docs ;;
    ui/consumer/*|ui/provider/*) echo portal ;;
    *) echo all ;;
  esac
}

jobs() {
  local path docs=0 portal=0
  while IFS= read -r path; do
    case $(kind "$path") in
      docs) docs=1 ;;
      portal) portal=1 ;;
      *) echo '[]'; return ;;
    esac
  done
  # No path at all means the change could not be read.
  [ "$docs$portal" != 00 ] || { echo '[]'; return; }
  local skip=(go-test checks boot-https-root boot-https-build boot-https-image standalone-smoke activity-policies dhcp-isolated)
  [ "$portal" = 1 ] || skip+=(image-build notice pnpm-policy ui-plugins)
  printf '%s\n' "${skip[@]}" | jq -Rnc '[inputs]'
}

unread() {
  local path
  git ls-files -- docs ui README.md AGENTS.md | while IFS= read -r path; do
    [ "$(kind "$path")" = all ] || printf '%s\n' "$path"
  done
}

verdict() {
  jq -r '
    (.changes.outputs.skip // "[]" | fromjson) as $skip
    | to_entries[]
    | .key as $job
    | (.value.result == "success" or ($job != "changes" and .value.result == "skipped" and ($skip | index($job)) != null)) as $ok
    | "\(if $ok then "ok  " else "FAIL" end) \($job) \(.value.result)"' | {
    local line seen=0 changes=0 failed=0
    while IFS= read -r line; do
      echo "$line"
      seen=1
      case $line in
        FAIL*) failed=1 ;;
        "ok   changes success") changes=1 ;;
      esac
    done
    [ "$seen$changes$failed" = 110 ]
  }
}

case ${1-} in
  jobs|unread|verdict) "$1" ;;
  *) echo "usage: $0 jobs|unread|verdict" >&2; exit 2 ;;
esac
