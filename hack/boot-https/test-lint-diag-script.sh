#!/usr/bin/env bash
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
lint="$here/lint-diag-script"
address=35.236.220.152
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
sed "s/@BOOT_ADDRESS@/$address/g" "$here/../../build/boot-https/diag.ipxe.in" > "$work/good.ipxe"
"$lint" "$work/good.ipxe" "$address" >/dev/null || { echo "FAIL: the shipped script is refused" >&2; exit 1; }
refuse() {
  local name=$1 script=$2 addr=${3:-$address}
  printf '%s\n' "$script" > "$work/$name.ipxe"
  if "$lint" "$work/$name.ipxe" "$addr" >/dev/null 2>&1; then
    echo "FAIL: $name was accepted" >&2
    exit 1
  fi
}
good=$(cat "$work/good.ipxe")
refuse chain "${good/imgfree ||/chain https://$address/boot/v1/ipxe.efi}"
refuse kernel "${good/imgfree ||/kernel https://$address/vmlinuz}"
refuse sanboot "${good/imgfree ||/sanboot --no-describe --drive 0x80}"
refuse shell "${good/imgfree ||/shell}"
refuse set "${good/imgfree ||/set next-server 10.0.0.1}"
refuse other-host "${good//$address/35.236.220.153}"
refuse relative "${good/imgfree ||/imgfetch ran}"
refuse third-fetch "${good/imgfree ||/imgfetch https://$address/boot/v1/ran/x}"
refuse no-plain-probe "$(printf '%s\n' "$good" | grep -v plain-http)"
refuse no-exit "$(printf '%s\n' "$good" | grep -v '^exit 1$')"
refuse no-shebang "$(printf '%s\n' "$good" | tail -n +2)"
refuse empty '#!ipxe'
refuse not-ipv4 "$good" example.com
echo "OK: lint-diag-script accepts the shipped script and refuses 13 unsafe variants"
