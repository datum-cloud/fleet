#!/usr/bin/env bash
# Run this run's boot endpoint (cmd/fleet-boot-https) in the site runtime,
# bound to the lab bridge, so firmware, installer, installed OS and the site
# worker all reach it at 192.168.77.1 without NAT:
#   endpoint.sh start STATE     copy in the binary, loader, installer files,
#                               lab certificates and token, then start it
#   endpoint.sh stop STATE
#   endpoint.sh restart STATE   stop and start: a new instance, every window
#                               it held is gone
# Inputs, from acceptance-https-install.sh: $lab/endpoint/fleet-boot-https
# (built for the runtime's architecture), $lab/loader/ipxe.efi and
# loader-digest (hack/boot-https/build-loader with the lab root and the
# bridge address), $lab/installer/{vmlinuz,installer.cpio.gz,SHA256SUMS} and
# installer-digest (slice C), $lab/pki (lab-pki.sh) and $lab/evidence.token.
# The installer flags are the ones the contract names for slice B. The
# endpoint is told no source address: it serves the loader to any source and
# pins each install window to the source that fetches the window's loader
# URL, which carries the boot secret the site armed the BMC with.
set -euo pipefail
action=${1:?start, stop or restart}
# shellcheck source=hack/https-install-lab/common.sh
. "$(dirname "$0")/common.sh"
lab_state "${2:-}"
dir=/var/lib/fleet-lab/boot-https
start() {
  for f in endpoint/fleet-boot-https loader/ipxe.efi loader/loader-digest installer/vmlinuz installer/installer.cpio.gz installer/SHA256SUMS installer/installer-digest pki/root.pem pki/endpoint.crt pki/endpoint.key evidence.token; do
    [[ -f $lab/$f ]] || { echo "endpoint: missing $lab/$f" >&2; exit 1; }
  done
  in_runtime sh -c 'mkdir -p "$1/installer" "$1/health" && chmod 0700 "$1"' sh "$dir"
  for f in endpoint/fleet-boot-https loader/ipxe.efi installer/vmlinuz installer/installer.cpio.gz installer/SHA256SUMS pki/root.pem pki/endpoint.crt pki/endpoint.key evidence.token; do
    dest="$dir/$(basename "$f")"
    [[ $f == installer/* ]] && dest="$dir/installer/$(basename "$f")"
    in_runtime_copy "$dest" < "$lab/$f"
  done
  in_runtime chmod 0755 "$dir/fleet-boot-https"
  in_runtime sh -c 'cd "$1" || exit 1; nohup ./fleet-boot-https -loader ipxe.efi -loader-digest "$2" -root root.pem -boot-address "$3" \
    -tls-cert endpoint.crt -tls-key endpoint.key -listen "$3:443" -evidence-listen "$3:9443" -evidence-token-file evidence.token \
    -health-file health/state -installer-dir installer -installer-digest "$4" -max-windows 4 >> endpoint.log 2>&1 & echo $! > pid' \
    sh "$dir" "$(cat "$lab/loader/loader-digest")" "$bridge" "$(cat "$lab/installer/installer-digest")"
  for _ in $(seq 1 30); do
    if in_runtime sh -c 'kill -0 "$(cat "$1/pid")" 2>/dev/null && [ -s "$1/health/state" ]' sh "$dir"; then
      echo "endpoint: serving https://$bridge/boot/v1/ipxe.efi, evidence on $bridge:9443"
      # The served chain, as staging serves it: the leaf alone, never the root.
      # The file the listener serves is counted, so the check opens no
      # connection and leaves no record in the endpoint's log.
      served=$(grep -c 'BEGIN CERTIFICATE' "$lab/pki/endpoint.crt")
      echo "endpoint: -tls-cert holds $served certificate(s): the boot listener serves the leaf, without the root"
      [[ $served == 1 ]] || { echo "endpoint: the lab must serve the leaf alone, as staging does" >&2; exit 1; }
      return 0
    fi
    sleep 1
  done
  in_runtime tail -n 20 "$dir/endpoint.log" >&2 || true
  echo "endpoint: did not become healthy" >&2
  exit 1
}
stop() {
  in_runtime sh -c '[ -f "$1/pid" ] && kill "$(cat "$1/pid")" 2>/dev/null; rm -f "$1/pid"' sh "$dir" || true
  echo "endpoint: stopped"
}
case $action in
 start) start ;;
 stop) stop ;;
 restart) stop; sleep 2; start ;;
 *) echo "usage: endpoint.sh start|stop|restart STATE" >&2; exit 1 ;;
esac
