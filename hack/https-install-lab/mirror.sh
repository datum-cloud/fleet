#!/usr/bin/env bash
# Serve the pinned OS image over HTTPS on the lab bridge, from the site
# runtime, so the installer downloads the same bytes from a local URL:
#   mirror.sh start STATE IMAGE   copy IMAGE in and serve it at
#                                 https://192.168.77.1:8445/<basename>
#   mirror.sh stop STATE
# The certificate is issued by the lab root (lab-pki.sh), which the installer
# is given as trustPEM. No boot option points at it; only config.json does.
set -euo pipefail
action=${1:?start or stop}
# shellcheck source=hack/https-install-lab/common.sh
. "$(dirname "$0")/common.sh"
lab_state "${2:-}"
port=8445
dir=/var/lib/fleet-lab/mirror
case $action in
 start)
  image=${3:?usage: mirror.sh start STATE IMAGE}
  in_runtime sh -eu -c 'command -v openssl >/dev/null || { echo "the site runtime has no openssl for the mirror" >&2; exit 1; }; mkdir -p "$1"' sh "$dir"
  name=$(basename "$image")
  if ! in_runtime test -f "$dir/$name"; then
    in_runtime sh -c 'cat > "$1.part" && mv "$1.part" "$1"' sh "$dir/$name" < "$image"
  fi
  in_runtime sh -c 'cat > "$1"' sh "$dir/mirror.crt" < "$lab/pki/mirror.crt"
  in_runtime sh -c 'umask 077; cat > "$1"' sh "$dir/mirror.key" < "$lab/pki/mirror.key"
  in_runtime sh -c 'cd "$1" && nohup openssl s_server -quiet -WWW -accept "$2:$3" -cert mirror.crt -key mirror.key >/dev/null 2>&1 & echo $! > "$1/pid"' sh "$dir" "$bridge" "$port"
  printf 'https://%s:%s/%s\n' "$bridge" "$port" "$name" > "$lab/mirror-url"
  echo "mirror: serving $name at $(cat "$lab/mirror-url")"
  ;;
 stop)
  in_runtime sh -c '[ -f "$1/pid" ] && kill "$(cat "$1/pid")" 2>/dev/null; rm -f "$1/pid" "$1/mirror.key"' sh "$dir" || true
  echo "mirror: stopped"
  ;;
 *) echo "usage: mirror.sh start|stop STATE [IMAGE]" >&2; exit 1 ;;
esac
