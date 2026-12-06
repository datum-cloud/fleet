#!/usr/bin/env bash
# After a failed https-install phase: copy what the lab saw into
# evidence/https-install, where the harness's secret scan reads it before
# anything is uploaded, and print a short tail of each with every long
# token-like string masked, since window capabilities travel in URLs.
#   diagnose.sh STATE
set -uo pipefail
# shellcheck source=hack/https-install-lab/common.sh
. "$(dirname "$0")/common.sh"
lab_state "${1:-}"
out="$state/evidence/https-install"
mkdir -p "$out"
mask() { sed -E 's/[A-Za-z0-9_=+/-]{32,}/<masked>/g'; }
grab() {
  local name=$1
  shift
  "$@" > "$out/$name.log" 2>&1 || true
  printf '\n----- %s (last 40 lines) -----\n' "$name"
  tail -n 40 "$out/$name.log" | mask
}
grab endpoint in_runtime tail -n 400 /var/lib/fleet-lab/boot-https/endpoint.log
grab console-target-a in_runtime sh -c 'tail -c 65536 /var/lib/fleet-lab-console/target-a.log | tr -d "\033"'
grab qemu-target-a in_runtime tail -n 100 /var/log/libvirt/qemu/fleet-lab-target-a.log
grab lab-network in_runtime sh -c 'virsh --connect "qemu:///system?socket=/run/fleet-libvirt/libvirt-sock" net-dumpxml fleet-lab-pxe; cat "$(find /var/lib/libvirt /run -name fleet-lab-pxe.conf -path "*dnsmasq*" 2>/dev/null | head -n 1)"; iptables -t nat -S'
grab site k -n fleet-site logs deploy/fleet-site -c site --tail=300
grab bmc k -n fleet-site logs deploy/fleet-site -c bmc --tail=200
grab bmc-audit k -n fleet-site exec deploy/fleet-site -c bmc -- tail -n 60 /var/lib/fleet-bmc/audit.log
grab site-pod k -n fleet-site describe pod -l app.kubernetes.io/name=fleet-site
grab site-store k -n fleet-site exec deploy/fleet-site -c site -- fleet-multiplane store --device fleet-provider/synthetic-device-central-01
grab coordinator tail -n 200 "$state/coordinator.log"
grab installations kubectl --kubeconfig "$state/provider/bootstrap-project.json" --request-timeout=30s -n fleet-provider get deviceinstallations -o yaml
grab custody kubectl --kubeconfig "$state/provider/bootstrap-project.json" --request-timeout=30s -n fleet-provider get devicecustodies -o yaml
grab handoffs k -n fleet-coordination get machineallocationhandoffs -o yaml
exit 0
