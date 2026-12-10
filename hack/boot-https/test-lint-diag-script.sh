#!/usr/bin/env bash
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
lint="$here/lint-diag-script"
address=203.0.113.10
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
sed "s/@BOOT_ADDRESS@/$address/g" "$here/../../build/boot-https/diag.ipxe.in" > "$work/good.ipxe"
"$lint" "$work/good.ipxe" "$address" >/dev/null || { echo "FAIL: the shipped script is refused" >&2; exit 1; }
lines() { printf '%s\n' "$1"; }
before() { awk -v at="$1" -v add="$2" '$0 == at { print add } { print }'; }
after() { awk -v at="$1" -v add="$2" '{ print } $0 == at { print add }'; }
refuse() {
  local name=$1 script=$2 addr=${3:-$address}
  if [ "$script" = "$good" ] && [ "$addr" = "$address" ]; then
    echo "FAIL: $name does not change the shipped script" >&2
    exit 1
  fi
  printf '%s\n' "$script" > "$work/$name.ipxe"
  if "$lint" "$work/$name.ipxe" "$addr" >/dev/null 2>&1; then
    echo "FAIL: $name was accepted" >&2
    exit 1
  fi
  cases=$((cases + 1))
}
good=$(cat "$work/good.ipxe")
next="chain --timeout 10000 https://$address/boot/v1/next/\${netX/mac:hexhyp} ||"
grep -qxF "$next" "$work/good.ipxe" || { echo "FAIL: the shipped script does not chain to the next route" >&2; exit 1; }
cases=0
refuse chain "${good/imgfree ||/chain https://$address/boot/v1/ipxe.efi}"
refuse kernel "${good/imgfree ||/kernel https://$address/vmlinuz}"
refuse sanboot "${good/imgfree ||/sanboot --no-describe --drive 0x80}"
refuse shell "${good/imgfree ||/shell}"
refuse set "${good/imgfree ||/set next-server 10.0.0.1}"
refuse other-host "${good//$address/203.0.113.11}"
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
# shellcheck disable=SC2016
refuse chain-loader "${good/boot\/v1\/next\/\$\{netX\/mac:hexhyp\}/boot/v1/ipxe.efi}"
refuse chain-other-host "${good/https:\/\/$address\/boot\/v1\/next/https://203.0.113.11/boot/v1/next}"
refuse chain-plain-http "${good/https:\/\/$address\/boot\/v1\/next/http://$address/boot/v1/next}"
refuse chain-no-timeout "${good/chain --timeout 10000 /chain }"
refuse chain-autofree "${good/chain --timeout 10000 /chain --autofree --timeout 10000 }"
refuse chain-replace "${good/chain --timeout 10000 /chain --replace --timeout 10000 }"
refuse no-chain "$(printf '%s\n' "$good" | grep -vxF "$next")"
refuse one-more-chain "$(lines "$good" | before ':out' "$next")"
refuse three-chains "$(lines "$good" | awk -v next_line="$next" '$0 == next_line && ++seen > 3 { next } { print }')"
refuse short-pauses "${good//sleep 5 ||/sleep 1 ||}"
refuse long-pauses "${good//sleep 5 ||/sleep 9 ||}"
refuse one-chain "$(lines "$good" | awk -v next_line="$next" '$0 == next_line && seen++ { next } { print }')"
refuse retry-without-imgfree "$(lines "$good" | awk '$0 == "imgfree ||" && !dropped++ { next } { print }')"
refuse retry-without-sleep "$(lines "$good" | grep -vx 'sleep 3 ||')"
refuse retry-loop "$(lines "$good" | sed 's/^sleep 5 ||$/goto out/')"
refuse chain-after-label "$(lines "$good" | grep -vxF "$next" | after 'imgfree ||' "$next")"
refuse chain-before-marker "$(lines "$good" | grep -vxF "$next" | after 'ifconf --configurator dhcp --timeout 20000 || goto out' "$next")"
refuse chain-then-goto "${good/$next/${next% ||} \&\& goto out ||}"
refuse chain-or-shell "${good/$next/$next shell}"
refuse kernel-embedded "${good/chain --timeout 10000/kernel --timeout 10000}"
refuse boot-embedded "${good/imgfree ran ||/boot ||}"
refuse imgfree-other "${good/imgfree ran ||/imgfree other ||}"
refuse imgfree-ran-twice "${good/imgfree ran ||/imgfree ran ||
imgfree ran ||}"
refuse imgfree-ran-after-chain "$(lines "$good" | grep -vxF 'imgfree ran ||' | before ':out' 'imgfree ran ||')"
refuse marker-not-gated "$(lines "$good" | sed 's/^\(imgfetch --name ran .*\) || goto out$/\1 ||/')"
echo "OK: lint-diag-script accepts the shipped script and refuses $cases unsafe variants"
