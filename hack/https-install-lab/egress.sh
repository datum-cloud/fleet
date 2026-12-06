#!/usr/bin/env bash
# Check that a target on the lab bridge can reach the OS image's public
# mirror the way the installer will: from a bridge address, resolving with
# the bridge's DNS forwarder that the lab DHCP hands out, through the
# bridge's NAT. The NAT is also checked alone, with the runtime's answer.
# A throwaway network namespace stands in for the target; nothing else
# changes.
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
  failed=0
  curl -sS -o /dev/null --max-time 30 -r 0-0 --interface 192.168.77.1 --resolve "$host:443:$ip" -w "egress: from the bridge address, masqueraded but not forwarded: %{http_code}\n" "https://$host/" || failed=1
  fetch "through the NAT, resolved by the runtime" --resolve "$host:443:$ip" "https://$host/" || failed=1
  fetch "resolved by the bridge DNS, redirects followed" -L "$url" || failed=1
  [ "$failed" = 0 ] && exit 0
  echo "egress: a bridge address cannot fetch the image" >&2
  for f in /proc/sys/net/ipv4/ip_forward /proc/sys/net/ipv4/conf/*/forwarding /proc/sys/net/ipv4/conf/*/rp_filter /proc/sys/net/bridge/bridge-nf-call-iptables; do
    [ -r "$f" ] && echo "egress: $f $(cat "$f")"
  done
  iptables -S FORWARD | sed "s/^/egress: filter /"
  iptables -L -v -n -x | grep -v "^$" | sed "s/^/egress: counters /"
  iptables -t nat -L LIBVIRT_PRT -v -n -x | sed "s/^/egress: nat /"
  iptables -t mangle -S | sed "s/^/egress: mangle /"
  iptables -I FORWARD 1 -i fleetpxe0 -s 192.168.77.0/24 -j ACCEPT
  iptables -I FORWARD 1 -o fleetpxe0 -d 192.168.77.0/24 -m conntrack --ctstate RELATED,ESTABLISHED -j ACCEPT
  fetch "with explicit FORWARD accepts, an experiment" --resolve "$host:443:$ip" "https://$host/" || true
  iptables -t nat -L LIBVIRT_PRT -v -n -x | sed "s/^/egress: nat after /"
  exit 1
' sh "$url"
