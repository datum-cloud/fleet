#!/usr/bin/env bash
# Serve the pinned OS image over HTTPS on the lab bridge, from the site
# runtime, so the installer downloads the same bytes from a local URL:
#   mirror.sh start STATE URL DIGEST  download URL into the runtime, fail
#                                     unless it has DIGEST (sha256:<hex>),
#                                     and serve it at
#                                     https://192.168.77.1:8445/<basename>
#   mirror.sh stop STATE
# The runtime downloads the image itself: 3 GiB through the cell API's exec
# stream is slow and bounded by its request timeout. The certificate is
# issued by the lab root (lab-pki.sh), which the installer is given as
# trustPEM. No boot option points at it; only config.json does.
set -euo pipefail
action=${1:?start or stop}
# shellcheck source=hack/https-install-lab/common.sh
. "$(dirname "$0")/common.sh"
lab_state "${2:-}"
port=8445
dir=/var/lib/fleet-lab/mirror
case $action in
 start)
  url=${3:?usage: mirror.sh start STATE URL DIGEST}
  digest=${4:?usage: mirror.sh start STATE URL DIGEST}
  [[ $digest =~ ^sha256:[0-9a-f]{64}$ ]] || { echo "DIGEST must be sha256:<hex>" >&2; exit 1; }
  [[ $url == https://* ]] || { echo "URL must be https" >&2; exit 1; }
  name=$(basename "$url")
  in_runtime sh -eu -c 'for t in openssl curl sha256sum; do command -v "$t" >/dev/null || { echo "the site runtime has no $t for the mirror" >&2; exit 1; }; done; mkdir -p "$1"' sh "$dir"
  if ! in_runtime test -f "$dir/$name"; then
    in_runtime sh -c 'cat > "$1/fetch.sh"' sh "$dir" <<'FETCH'
dest=$1 url=$2 hex=$3 dir=$4
rm -f "$dir/fetch.done" "$dir/fetch.failed"
if curl -fsSL --proto =https --retry 3 --max-time 3600 -o "$dest.part" "$url" && echo "$hex  $dest.part" | sha256sum -c - >/dev/null && mv "$dest.part" "$dest"; then
  touch "$dir/fetch.done"
else
  touch "$dir/fetch.failed"
fi
FETCH
    in_runtime sh -c 'nohup sh "$1/fetch.sh" "$1/$2" "$3" "$4" "$1" > "$1/fetch.log" 2>&1 &' sh "$dir" "$name" "$url" "${digest#sha256:}"
    for _ in $(seq 1 720); do
      in_runtime test -f "$dir/fetch.done" && break
      if in_runtime test -f "$dir/fetch.failed"; then echo "mirror: the runtime could not fetch $url with $digest" >&2; exit 1; fi
      sleep 5
    done
    in_runtime test -f "$dir/$name" || { echo "mirror: the image did not arrive within an hour" >&2; exit 1; }
  fi
  in_runtime sh -c 'echo "${3#sha256:}  $1/$2" | sha256sum -c - >/dev/null' sh "$dir" "$name" "$digest" || { echo "mirror: the image in the runtime is not $digest" >&2; exit 1; }
  in_runtime sh -c 'cat > "$1"' sh "$dir/mirror.crt" < "$lab/pki/mirror.crt"
  in_runtime sh -c 'umask 077; cat > "$1"' sh "$dir/mirror.key" < "$lab/pki/mirror.key"
  in_runtime sh -c 'cd "$1" || exit 1; nohup openssl s_server -quiet -WWW -accept "$2:$3" -cert mirror.crt -key mirror.key >/dev/null 2>&1 & echo $! > "$1/pid"' sh "$dir" "$bridge" "$port"
  printf 'https://%s:%s/%s\n' "$bridge" "$port" "$name" > "$lab/mirror-url"
  echo "mirror: serving $name, verified as $digest, at $(cat "$lab/mirror-url")"
  ;;
 stop)
  in_runtime sh -c '[ -f "$1/pid" ] && kill "$(cat "$1/pid")" 2>/dev/null; rm -f "$1/pid" "$1/mirror.key"' sh "$dir" || true
  echo "mirror: stopped"
  ;;
 *) echo "usage: mirror.sh start|stop STATE [URL DIGEST]" >&2; exit 1 ;;
esac
