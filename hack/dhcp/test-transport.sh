#!/usr/bin/env bash
set -euo pipefail
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)
overlay="$root/config/site/dhcp/isolated-example"
work=$(mktemp -d)
container="fleet-dhcp-transport-$(openssl rand -hex 6)"
cleanup() {
  docker rm -f "$container" "$container-files" >/dev/null 2>&1 || true
  docker volume rm "$container" >/dev/null 2>&1 || true
  rm -rf "$work"
}
trap cleanup EXIT
bash "$root/hack/dhcp/validate-isolated.sh"
image=$(yq -r 'select(.kind == "StatefulSet") | .spec.template.spec.containers[] | select(.name == "kea") | .image' "$root/config/site/dhcp/isolated/dhcp.yaml")
GOOS=linux GOARCH=amd64 CGO_ENABLED=0 go build -o "$work/control" "$root/hack/dhcp/control.go"
cp "$overlay/kea-dhcp4.conf" "$work/kea-dhcp4.conf"
chmod 0755 "$work/control"
chmod 0644 "$work/kea-dhcp4.conf"
docker volume create "$container" >/dev/null
docker create --name "$container-files" --platform linux/amd64 -v "$container:/proof" --entrypoint /bin/true "$image" >/dev/null
docker cp "$work/." "$container-files:/proof" >/dev/null
docker rm "$container-files" >/dev/null
docker create --name "$container" --platform linux/amd64 --user 100:101 \
  --cap-drop ALL --security-opt no-new-privileges --read-only \
  --sysctl net.ipv4.ip_unprivileged_port_start=67 \
  --tmpfs /run/kea:uid=0,gid=101,mode=2770 \
  --tmpfs /var/lib/kea:uid=100,gid=101,mode=0750 \
  -v "$container:/proof:ro" \
  -e KEA_CONTROL_SOCKET_DIR=/run/kea/control --entrypoint /bin/sh "$image" \
  -ec 'mkdir -p /run/kea/control && chmod 0750 /run/kea/control && exec /lib/ld-musl-x86_64.so.1 /usr/sbin/kea-dhcp4 -c /proof/kea-dhcp4.conf' >/dev/null
docker start "$container" >/dev/null
ready=0
for _attempt in $(seq 1 30); do
  if printf '%s\n' '{"command":"status-get"}' | docker exec -i "$container" /proof/control > "$work/status.json" 2>/dev/null; then
    ready=1
    break
  fi
  sleep 1
done
if [[ "$ready" != 1 ]]; then
  docker logs "$container" >&2
  echo 'Kea UNIX control socket did not become ready' >&2
  exit 1
fi
jq -e '.arguments.pid > 0' "$work/status.json" >/dev/null
jq -n --slurpfile base "$work/kea-dhcp4.conf" '{command:"config-set",arguments:$base[0]}' \
  | docker exec -i "$container" /proof/control > "$work/applied.json"
printf '%s\n' '{"command":"config-get"}' | docker exec -i "$container" /proof/control > "$work/config.json"
jq -e '.arguments.Dhcp4.subnet4 | length == 1' "$work/config.json" >/dev/null
echo 'PASS pinned Kea UNIX status-get, config-set, config-get as UID 100:GID 101, read-only root and zero capabilities'
echo 'NOT TESTED: Fleet operation, IPAM allocation, authenticated feed, DHCP lease, withdrawal, or any real cluster or site'
