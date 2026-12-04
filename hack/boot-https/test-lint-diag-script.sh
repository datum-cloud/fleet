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
refuse or-reboot "${good/--timeout 20000 || goto out/--timeout 20000 || reboot}"
refuse or-poweroff "${good/--timeout 20000 || goto out/--timeout 20000 || poweroff}"
refuse or-imgload "${good/imgfree ||/imgfree || imgload ran}"
refuse or-ntp "${good/imgfree ||/imgfree || ntp pool.ntp.org}"
refuse or-imgverify "${good/imgfree ||/imgfree || imgverify ran sig}"
refuse sleep-or-reboot "${good/sleep 10 ||/sleep 10 || reboot}"
refuse and-shell "$(printf '%s\n' "$good" | sed 's/^imgfree ||$/imgfree \&\& shell/')"
refuse goto-elsewhere "${good/|| goto out/|| goto elsewhere}"
refuse continuation "${good/imgfree ||/imgfree || \\
shell}"
# shellcheck disable=SC2016
refuse echo-substitution "$(printf '%s\n' "$good" | sed 's/^echo ====/echo ${net0\/mac} ====/')"
refuse single-pipe "${good/imgfree ||/imgfree | shell}"
refuse goto-loop "${good/imgfree ||/imgfree || goto out}"
refuse goto-loop-alone "$(printf '%s\n' "$good" | sed 's/^sleep 10 ||$/goto out/')"
refuse goto-after-label-and "$(printf '%s\n' "$good" | sed 's/^imgfree ||$/imgfree \&\& goto out/')"
refuse second-label "$(printf '%s\n' "$good" | sed 's/^imgfree ||$/:out/')"
refuse label-on-command-line "$(printf '%s\n' "$good" | sed 's/^:out$/:out || imgfree/')"
refuse no-label "$(printf '%s\n' "$good" | grep -vx ':out')"
refuse leading-space-label "$(printf '%s\n' "$good" | sed 's/^:out$/ :out/')"
refuse trailing-space "$(printf '%s\n' "$good" | sed 's/^imgfree ||$/imgfree || /')"
refuse second-ifconf "${good/imgfree ||/ifconf --configurator dhcp --timeout 20000 ||}"
refuse ifconf-long "${good/--timeout 20000/--timeout 600000}"
refuse ifconf-over-bound "${good/--timeout 20000/--timeout 60001}"
refuse sleep-long "${good/sleep 10 ||/sleep 999 ||}"
refuse sleep-over-bound "${good/sleep 10 ||/sleep 31 ||}"
refuse sleep-zero-padded "${good/sleep 10 ||/sleep 010 ||}"
refuse second-sleep "${good/imgfree ||/sleep 5 ||}"
refuse second-imgfree "${good/sleep 10 ||/imgfree ||}"
refuse early-exit "${good/|| goto out/|| exit 1}"
echo "OK: lint-diag-script accepts the shipped script and refuses 42 unsafe variants"
