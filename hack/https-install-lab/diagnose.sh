#!/usr/bin/env bash
# After a failed https-install phase: copy what the lab saw into
# evidence/https-install, where the harness's secret scan reads it before
# anything is uploaded, and print a short tail of each with every long
# token-like string masked. A window's boot secret and capability travel in
# URLs, which firmware and iPXE print on the console, and the secret scan
# does not know them: redact strips both from every copy before it is
# written, so neither reaches the evidence directory.
#   diagnose.sh STATE [NAME]   NAME defaults to https-install
set -uo pipefail
# shellcheck source=hack/https-install-lab/common.sh
. "$(dirname "$0")/common.sh"
lab_state "${1:-}"
name=${2:-https-install}
out="$state/evidence/$name"
mkdir -p "$out"
mask() { sed -E 's/[A-Za-z0-9_=+/-]{32,}/<masked>/g'; }
redact() { sed -E 's#(/boot/v1/[bw]/)[0-9A-Fa-f]{16,}#\1<masked>#g; s#(/b/)[a-z2-7]{26}(\.efi)#\1<masked>\2#g'; }
grab() {
  local name=$1
  shift
  "$@" 2>&1 | redact > "$out/$name.log" || true
  printf '\n----- %s (last 40 lines) -----\n' "$name"
  tail -n 40 "$out/$name.log" | mask
}
grab endpoint in_runtime tail -n 2000 /var/lib/fleet-lab/boot-https/endpoint.log
grab console-target-a in_runtime sh -c 'tail -c 65536 /var/lib/fleet-lab-console/target-a.log | tr -d "\033"'
grab qemu-target-a in_runtime tail -n 100 /var/log/libvirt/qemu/fleet-lab-target-a.log
grab lab-network in_runtime sh -c 'virsh --connect "qemu:///system?socket=/run/fleet-libvirt/libvirt-sock" net-dumpxml fleet-lab-pxe; cat "$(find /var/lib/libvirt /run -name fleet-lab-pxe.conf -path "*dnsmasq*" 2>/dev/null | head -n 1)"; iptables -t nat -S'
grab site k -n fleet-site logs deploy/fleet-site -c site --tail=2000
grab bmc k -n fleet-site logs deploy/fleet-site -c bmc --tail=200
grab bmc-audit k -n fleet-site exec deploy/fleet-site -c bmc -- sh -c 'grep -v kube-probe /var/lib/fleet-bmc/audit.log | tail -n 200'
grab site-pod k -n fleet-site describe pod -l app.kubernetes.io/name=fleet-site
grab site-store k -n fleet-site exec deploy/fleet-site -c site -- fleet-multiplane store --device fleet-provider/synthetic-device-central-01
grab coordinator tail -n 200 "$state/coordinator.log"
grab installations kubectl --kubeconfig "$state/provider/bootstrap-project.json" --request-timeout=30s -n fleet-provider get deviceinstallations -o yaml
grab custody kubectl --kubeconfig "$state/provider/bootstrap-project.json" --request-timeout=30s -n fleet-provider get devicecustodies -o yaml
grab handoffs k -n fleet-coordination get machineallocationhandoffs -o yaml
exit 0
