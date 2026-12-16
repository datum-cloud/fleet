#!/usr/bin/env bash
set -euo pipefail
cd "$(git rev-parse --show-toplevel)"

readonly skip=(':!hack/validate-deployment-names.sh' ':!hack/test-validate-deployment-names.sh')
readonly rules=(
  'a rack name|[a-z0-9-]+\.rk[0-9]+(\.[a-z]+[0-9]+|\.?([^.a-z0-9]|$))'
  'a cluster name|(^|[^a-z0-9-])[a-z]{2}-(north|south|east|west|central|northeast|northwest|southeast|southwest)-[0-9]+-[a-z][a-z0-9-]*'
  'an environment domain|[a-z0-9-]+\.env\.datum\.net'
  'a private repository|datum-cloud/infra([^a-z0-9-]|$)'
)

[[ -n "$(git ls-files | head -1)" ]] || { echo 'no tracked files to check' >&2; exit 1; }

failed=0
for rule in "${rules[@]}"; do
  code=0
  found="$(git grep -nIiE -e "${rule#*|}" -- . "${skip[@]}")" || code=$?
  ((code <= 1)) || { echo "git grep failed on the rule for ${rule%%|*}" >&2; exit 1; }
  [[ -n "${found}" ]] || continue
  failed=1
  while IFS= read -r line; do
    echo "${line:0:200}: looks like ${rule%%|*} of a real deployment" >&2
  done <<<"${found}"
done
if ((failed)); then
  echo 'This repository is public. Use an invented name such as node7-rack9-ex1 or cluster-a.' >&2
  exit 1
fi
