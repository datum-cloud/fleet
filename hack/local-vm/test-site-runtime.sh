#!/usr/bin/env bash
# Offline tests for the site runtime's lab image egress: which addresses
# count as public, and which FLEET-PXE rules each mode appends. Fake
# iptables, curl and getent record or answer; nothing touches a network.
set -euo pipefail
root=$(CDPATH='' cd -- "$(dirname "$0")/../.." && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
mkdir -p "$work/bin"
cat > "$work/bin/iptables" <<'EOF'
#!/bin/sh
echo "$*" >> "$FAKE_TRACE"
EOF
cat > "$work/bin/getent" <<'EOF'
#!/bin/sh
for ip in $FAKE_ADDRS; do echo "$ip STREAM $2"; done
EOF
cat > "$work/bin/curl" <<'EOF'
#!/bin/sh
for a in "$@"; do last=$a; done
case "$last" in
 https://redirect.example/*) printf 'https://mirror.example/image' ;;
esac
EOF
chmod 755 "$work/bin/"*
failures=0
fail() { echo "FAIL: $*" >&2; failures=$((failures + 1)); }

run() {
  : > "$work/trace"
  PATH="$work/bin:$PATH" FAKE_TRACE="$work/trace" FLEET_SITE_RUNTIME_FUNCTIONS_ONLY=1 \
    FLEET_LAB_IMAGE_EGRESS_LOG="$work/egress.log" sh -c '. "$1"; shift; "$@"' sh "$root/hack/local-vm/site-runtime" "$@" \
    > "$work/out" 2>&1
}

for ip in 8.8.8.8 198.51.100.137 100.63.255.255 100.128.0.1 172.15.255.255 172.32.0.1 192.0.1.1 192.169.0.1 198.17.0.1 198.20.0.1 223.255.255.255; do
  run public_ipv4 "$ip" || fail "public_ipv4 refused public $ip"
done
for ip in 0.1.2.3 10.0.0.1 100.64.0.1 100.127.255.255 127.0.0.1 169.254.169.254 172.16.0.1 172.31.255.255 192.0.0.8 192.168.77.1 \
  198.18.0.1 198.19.255.255 224.0.0.1 239.255.255.250 240.0.0.1 255.255.255.255 256.1.1.1 1.2.3 1.2.3.4.5 a.b.c.d '' 10.96.0.10; do
  if run public_ipv4 "$ip"; then fail "public_ipv4 admitted $ip"; fi
done

if ! run lab_image_egress || [ -s "$work/trace" ]; then fail 'no URL must add no rule'; fi

if FLEET_LAB_IMAGE_EGRESS_URL=http://mirror.example/image run lab_image_egress; then fail 'a plain-http URL was admitted'; fi
[ ! -s "$work/trace" ] || fail 'a plain-http URL added rules'

if FLEET_LAB_IMAGE_EGRESS_URL=https://mirror.example/image FLEET_LAB_IMAGE_EGRESS=open run lab_image_egress; then fail 'an unknown mode was accepted'; fi
[ ! -s "$work/trace" ] || fail 'an unknown mode added rules'

FLEET_LAB_IMAGE_EGRESS_URL=https://mirror.example/image run lab_image_egress || fail 'public443 (the default) failed'
want='-t mangle -A FLEET-PXE -p tcp --dport 443 -j RETURN'
[ "$(tail -n 1 "$work/trace")" = "$want" ] || fail "public443 must end with the TCP 443 rule, got: $(tail -n 1 "$work/trace")"
for r in 0.0.0.0/8 10.0.0.0/8 100.64.0.0/10 127.0.0.0/8 169.254.0.0/16 172.16.0.0/12 192.0.0.0/24 192.168.0.0/16 198.18.0.0/15 224.0.0.0/3; do
  line=$(grep -n -- "-d $r -j DROP" "$work/trace" | cut -d: -f1) || true
  [ -n "$line" ] || { fail "public443 does not drop $r"; continue; }
  [ "$line" -lt "$(wc -l < "$work/trace")" ] || fail "public443 drops $r after admitting TCP 443"
done
[ "$(grep -c -- '--dport 443' "$work/trace")" = 1 ] || fail 'public443 must admit TCP 443 in one rule'
grep -q public443 "$work/egress.log" || fail 'public443 is not logged'

FLEET_LAB_IMAGE_EGRESS_URL=https://redirect.example/image FLEET_LAB_IMAGE_EGRESS=pinned FAKE_ADDRS='198.51.100.163 198.51.100.137' run lab_image_egress \
  || fail "pinned with public addresses failed: $(cat "$work/out")"
[ "$(sort -u "$work/trace")" = "$(printf '%s\n' '-t mangle -A FLEET-PXE -d 198.51.100.137/32 -p tcp --dport 443 -j RETURN' '-t mangle -A FLEET-PXE -d 198.51.100.163/32 -p tcp --dport 443 -j RETURN')" ] \
  || fail "pinned added: $(cat "$work/trace")"
grep -q 'pinned mirror.example 198.51.100.137' "$work/egress.log" || fail 'pinned does not log the redirect target'

for addrs in 10.0.0.5 '198.51.100.163 100.64.1.1' 224.0.0.251 127.0.0.1; do
  if FLEET_LAB_IMAGE_EGRESS_URL=https://mirror.example/image FLEET_LAB_IMAGE_EGRESS=pinned FAKE_ADDRS=$addrs run lab_image_egress; then
    fail "pinned admitted a mirror resolving to $addrs"
  fi
  if grep -Eq -- "-d (10|100\.64|224|127)\." "$work/trace"; then fail "pinned added a rule for $addrs"; fi
done

if FLEET_LAB_IMAGE_EGRESS_URL=https://mirror.example/image FLEET_LAB_IMAGE_EGRESS=pinned FAKE_ADDRS='' run lab_image_egress; then
  fail 'pinned admitted a mirror that does not resolve'
fi

[ "$failures" = 0 ] || exit 1
echo 'site-runtime egress: ok'
