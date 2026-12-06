#!/usr/bin/env bash
# Check that a target on the lab bridge can reach the OS image's public
# mirror the way the installer will: from a bridge address, with the DNS
# server the lab DHCP hands out, through the bridge's NAT. A throwaway
# network namespace stands in for the target; nothing else changes.
#   egress.sh STATE URL
set -euo pipefail
# shellcheck source=hack/https-install-lab/common.sh
. "$(dirname "$0")/common.sh"
lab_state "${1:-}"
url=${2:?usage: egress.sh STATE URL}
in_runtime sh -u -c '
  url=$1
  conf=$(find /var/lib/libvirt /run /etc/libvirt -name fleet-lab-pxe.conf -path "*dnsmasq*" 2>/dev/null | head -n 1)
  [ -n "$conf" ] || { echo "egress: libvirt wrote no dnsmasq config for the lab network" >&2; exit 1; }
  dns=$(sed -n "s/^dhcp-option=option:dns-server,//p" "$conf" | tail -n 1)
  echo "egress: the lab DHCP hands out DNS server ${dns:-none}"
  grep "^dhcp-option\|^port" "$conf" | sed "s/^/egress: dnsmasq /"
  echo "egress: ip_forward $(cat /proc/sys/net/ipv4/ip_forward)"
  [ -n "$dns" ] || exit 1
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
  echo "nameserver $dns" > "/etc/netns/$ns/resolv.conf"
  if ip netns exec "$ns" curl -sS -o /dev/null -L --proto =https --max-time 60 -r 0-0 -w "egress: %{http_code} from %{url_effective}\n" "$url"; then
    exit 0
  fi
  echo "egress: a bridge address cannot fetch the image" >&2
  iptables -t nat -S 2>&1 | grep -i "192.168.77\|LIBVIRT" >&2
  exit 1
' sh "$url"
