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

passes 'netbox-000000000000000000007a96 netbox-provider netbox-0000'
passes '00:00:5e:00:53:01 00-00-5E-00-53-AB 02:00:00:00:00:01 52:54:00:77:01:0a aa:bb:cc:dd:ee:01 00:00:00:00:00:00'
passes 'fingerprint 04:11:22:33:44:55:66:77, ff:ff:ff:ff:ff:ff, 2001:db8:10:20:30:40:50:60'

refused 'name=srv9.rk77.abc3' 'a rack name'
refused 'cable cpu-z.rk770 to switch' 'a rack name'
refused 'NODE SRV9.RK77.ABC3' 'a rack name'
refused 'moved to srv9.rk77.' 'a rack name'
refused 'cell: xx-east-9-example' 'a cluster name'
refused '"xx-central-9-test-lab"' 'a cluster name'
refused 'https://api.example.env.datum.net' 'an environment domain'
refused 'device netbox-1234567890abcdef12345678' 'a generated record name'
refused 'device netbox-000000012345678901234567' 'a generated record name'
refused 'mac 04:11:22:33:44:55' 'a MAC address'
refused '"A8-11-22-33-44-55"' 'a MAC address'
refused '00:11:22:33:44:55' 'a MAC address'
refused '00:00:11:22:33:44' 'a MAC address'
refused 'see https://github.com/datum-cloud/infra/pull/1' 'a private repository'
refused 'related to datum-cloud/infra#1' 'a private repository'

git -C "$work/repo" rm -rqf --cached a.txt hack
if (cd "$work/repo" && ./hack/validate-deployment-names.sh) > "$work/out" 2>&1; then
  fail 'passed with no tracked files'
fi

echo 'validate-deployment-names: ok'
