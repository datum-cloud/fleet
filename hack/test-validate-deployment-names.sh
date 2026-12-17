#!/usr/bin/env bash
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

"$here/validate-deployment-names.sh" || fail 'the repository does not pass'

git init -q "$work/repo"
mkdir -p "$work/repo/hack"
cp "$here/validate-deployment-names.sh" "$work/repo/hack/"

check() {
  printf '%s\n' "$1" > "$work/repo/a.txt"
  git -C "$work/repo" add a.txt hack/validate-deployment-names.sh
  (cd "$work/repo" && ./hack/validate-deployment-names.sh) > "$work/out" 2>&1
}
passes() { check "$1" || fail "refused '$1': $(cat "$work/out")"; }
refused() {
  if check "$1"; then fail "admitted '$1'"; fi
  grep -q "looks like $2 of a real deployment" "$work/out" || fail "wrong failure for '$1': $(cat "$work/out")"
}

passes 'node7-rack9-ex1 cluster-a node7.rack9.ex1'
passes 'srv1.rk01.example, example-server-a.rk01.example'
passes 'location us-central-1, zone us-central-1a, region eu-west-1.'
passes 'https://github.com/datum-cloud/fleet/issues/1 and datum-cloud/infra-tools'

refused 'name=srv9.rk77.abc3' 'a rack name'
refused 'cable cpu-z.rk770 to switch' 'a rack name'
refused 'NODE SRV9.RK77.ABC3' 'a rack name'
refused 'moved to srv9.rk77.' 'a rack name'
refused 'cell: xx-east-9-example' 'a cluster name'
refused '"xx-central-9-test-lab"' 'a cluster name'
refused 'https://api.example.env.datum.net' 'an environment domain'
refused 'see https://github.com/datum-cloud/infra/pull/1' 'a private repository'
refused 'related to datum-cloud/infra#1' 'a private repository'

git -C "$work/repo" rm -rqf --cached a.txt hack
if (cd "$work/repo" && ./hack/validate-deployment-names.sh) > "$work/out" 2>&1; then
  fail 'passed with no tracked files'
fi

echo 'validate-deployment-names: ok'
