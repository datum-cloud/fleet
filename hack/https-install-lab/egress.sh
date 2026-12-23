#!/usr/bin/env bash
# Check that a target on the lab bridge reaches the OS image's public
# mirror the way the installer will, and nothing else: from a bridge
# address, resolving with the bridge's DNS forwarder, over TCP 443 through
# the bridge's NAT. Plain HTTP to the mirror, HTTPS to private addresses
# and, when the mirror is pinned, HTTPS to any other public address must
# all be dropped. DNS is not filtered: the bridge forwarder answers every
# name cluster DNS answers, Service names included, but a target cannot
# connect to the addresses they resolve to. A throwaway network namespace
# stands in for the target; nothing else changes. The output, with the
# admitted addresses, goes to the run's evidence.
#
# Lab only. Every command runs in the libvirt container of the lab cell's
# site Pod, reached with kubectl exec through STATE's cell kubeconfig, so the
# namespace, its firewall rules and the /etc/netns cleanup never touch the
# machine running this script. It exits before changing anything when that
# container holds no dnsmasq config for the lab network. The probes that must
# be refused skip certificate checks (-k) so that any TLS answer counts as a
# reach, not a refusal. No other lab script skips certificate checks.
#   egress.sh STATE URL
set -euo pipefail
# shellcheck source=hack/https-install-lab/common.sh
. "$(dirname "$0")/common.sh"
lab_state "${1:-}"
url=${2:?usage: egress.sh STATE URL}
in_runtime sh -u -c '
  url=$1
  host=$(echo "$url" | sed -E "s|^https://([^/:]+).*|\1|")
  conf=$(find /var/lib/libvirt /run /etc/libvirt -name fleet-lab-pxe.conf -path "*dnsmasq*" 2>/dev/null | head -n 1)
  [ -n "$conf" ] || { echo "egress: libvirt wrote no dnsmasq config for the lab network" >&2; exit 1; }
  grep "^port\|^server\|^no-resolv\|^dhcp-option" "$conf" | sed "s/^/egress: dnsmasq /"
  ! grep -q "^port=0" "$conf" || { echo "egress: the lab bridge serves no DNS (FLEET_LAB_TARGET_DNS unset)" >&2; exit 1; }
  ip=$(getent ahostsv4 "$host" | awk "NR==1{print \$1}")
  [ -n "$ip" ] || { echo "egress: the runtime itself cannot resolve $host" >&2; exit 1; }
  ns=fleet-egress-check
  cleanup() { ip netns del "$ns" 2>/dev/null; ip link del fleet-egr0 2>/dev/null; rm -rf "/etc/netns/$ns"; }
  cleanup
  trap cleanup EXIT
  ip netns add "$ns"
  ip link add fleet-egr0 type veth peer name fleet-egr1
  ip link set fleet-egr1 netns "$ns"
  ip link set fleet-egr0 master fleetpxe0 up
  ip -n "$ns" addr add 192.168.77.250/24 dev fleet-egr1
  ip -n "$ns" link set fleet-egr1 up
  ip -n "$ns" link set lo up
  ip -n "$ns" route add default via 192.168.77.1
  mkdir -p "/etc/netns/$ns"
  echo "nameserver 192.168.77.1" > "/etc/netns/$ns/resolv.conf"
  fetch() { label=$1; shift; ip netns exec "$ns" curl -sS -o /dev/null --proto =https --max-time 60 -r 0-0 -w "egress: $label: %{http_code} from %{remote_ip}\n" "$@"; }
  echo "egress: the runtime admits, from the bridge:"
  cat /var/lib/fleet-lab/image-egress 2>/dev/null | sed "s/^/egress:   /"
  iptables -t mangle -S FLEET-PXE | sed "s/^/egress: rule /"
  failed=0
  fetch "the mirror, resolved by the bridge DNS, redirects followed" -L "$url" || failed=1
  refused() {
    label=$1; shift
    if ip netns exec "$ns" curl -sS -o /dev/null --max-time 10 "$@" 2>/dev/null; then
      echo "egress: NOT refused: $label" >&2; failed=1
    else
      echo "egress: refused, as it must be: $label"
    fi
  }
  refused "plain HTTP to the mirror (TCP 80)" "http://$ip/"
  refused "HTTPS to a private address: the cluster API Service" -k https://10.96.0.1/
  refused "HTTPS to a private address: the cluster DNS Service" -k https://10.96.0.10/
  echo "egress: not filtered: DNS through the bridge forwarder, which resolves cluster Service names too"
  grep -q "public443" /var/lib/fleet-lab/image-egress 2>/dev/null || refused "HTTPS to a public address that is not the mirror" -k https://1.1.1.1/
  [ "$failed" = 0 ] && exit 0
  echo "egress: the bridge does not hold the image-only egress it should" >&2
  exit 1
' sh "$url"
