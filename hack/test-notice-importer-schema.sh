#!/usr/bin/env bash
# Self-tests for notice-importer-schema.sh: each pinned kind's schema change is
# announced without failing, and no other change is.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
crds=config/components/inventory/crds/fleet.datumapis.com.yaml
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
fail() { echo "FAIL: $*" >&2; cat "$work/output" >&2; exit 1; }

git init -q "$work/repo"
cd "$work/repo"
mkdir -p "$(dirname "$crds")"
cp "$here/../$crds" "$crds"
git add .
git -c user.name=test -c user.email=test@example.com -c commit.gpgsign=false commit -q -m base

# notice runs the script on the working tree and puts the file back.
notice() {
  GITHUB_STEP_SUMMARY='' "$here/notice-importer-schema.sh" HEAD > "$work/output" 2>&1 || fail "$1: the notice failed"
  git checkout -q -- "$crds"
}
announces() { notice "$1"; grep -q "^::warning .*moves the $2 schema" "$work/output" || fail "$1: not announced"; }
silent() { notice "$1"; ! grep -q '^::warning' "$work/output" || fail "$1: announced"; }
edit() { KIND=$1 yq -i "(select(.spec.names.kind == strenv(KIND)) | $2) = $3" "$crds"; }
status='.spec.versions[0].schema.openAPIV3Schema.properties.status.properties.added'
description='.spec.versions[0].schema.openAPIV3Schema.description'

silent 'no change'
for kind in Device Cable PowerFeed; do
  edit "$kind" "$description" '"Changed."'
  announces "a $kind description" "$kind"
done
edit Device "$status" '{"type": "string"}'
edit Cable "$description" '"Changed."'
announces 'two kinds' 'Device, Cable'
edit DeviceClaim "$description" '"Changed."'
silent 'a kind the importer does not pin'
edit Device '.spec.versions[0].additionalPrinterColumns' '[]'
silent 'a printer column'
printf '# A comment.\n' >> "$crds"
silent 'a comment'

printf '' > "$crds"
git -c user.name=test -c user.email=test@example.com -c commit.gpgsign=false commit -q -am empty
if "$here/notice-importer-schema.sh" HEAD > "$work/output" 2>&1; then fail 'an empty base compared'; fi
echo 'OK: a moved Device, Cable or PowerFeed schema is announced and blocks nothing'
