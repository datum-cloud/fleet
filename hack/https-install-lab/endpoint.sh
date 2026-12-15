#!/usr/bin/env bash
# Run this run's boot endpoint (cmd/fleet-boot-https) in the site runtime,
# bound to the lab bridge, so firmware, installer, installed OS and the site
# worker all reach it at 192.168.77.1 without NAT:
#   endpoint.sh start STATE     copy in the binary, loader, installer files,
#                               lab certificates and token, then start it
#   endpoint.sh stop STATE
#   endpoint.sh restart STATE   stop and start: a new process, which loads
#                               the windows the last one held from the
#                               cell's API
# The endpoint keeps its windows in the cell cluster, in the namespace and
# under the identity config/components/boot-windows packages. start applies
# that component's objects, mints a token for the endpoint's ServiceAccount
# and gives the endpoint a kubeconfig that holds it. The runtime's own
# ServiceAccount is not used: the window writer policy admits one username.
# When $lab/burnin holds a built burn-in image (the https-burnin mode), the
# endpoint also serves burn-in windows, started with -burnin-dir. The
# endpoint is told no digest, as the published Deployment tells it none: it
# derives them from the files, and start fails unless its serving event
# names the digests the lab computed for the same files. FLEET_LAB_BURNIN names the image directory under $lab to
# serve, burnin by default; burnin-other is the same image under another
# digest.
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
# windows gives the endpoint its window store: the packaged kind, namespace,
# identity, access and writer policy in the cell cluster, and a kubeconfig in
# the runtime that reaches the cell's API as that identity.
windows() {
  local component token server authority
  component="$(cd "$(dirname "$0")/../.." && pwd)/config/components/boot-windows"
  k create namespace fleet-boot-https --dry-run=client -o yaml | k apply -f - >/dev/null
  for f in namespace crd rbac policy; do
    k apply -f "$component/$f.yaml" >/dev/null
  done
  k wait --for=condition=Established --timeout=60s crd/bootwindows.boot.fleet.datumapis.com >/dev/null
  token=$(k -n fleet-boot-https create token fleet-boot-https --duration=24h)
  authority=$(k config view --raw --minify -o 'jsonpath={.clusters[0].cluster.certificate-authority-data}')
  # The API as a Pod of the cell reaches it.
  server=$(in_runtime sh -c 'printf "https://%s:%s" "$KUBERNETES_SERVICE_HOST" "$KUBERNETES_SERVICE_PORT"')
  [[ -n $token && -n $authority && $server == https://*:* ]] || { echo "endpoint: no access to the cell's API for the window store" >&2; exit 1; }
  in_runtime_copy "$dir/kubeconfig" <<EOF
apiVersion: v1
kind: Config
clusters:
- name: cell
  cluster:
    server: $server
    certificate-authority-data: $authority
users:
- name: fleet-boot-https
  user:
    token: $token
contexts:
- name: cell
  context:
    cluster: cell
    user: fleet-boot-https
current-context: cell
EOF
}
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
  windows
  burnin=${FLEET_LAB_BURNIN:-burnin} burnin_digest=''
  if [[ -f $lab/$burnin/burnin-digest ]]; then
    burnin_digest=$(cat "$lab/$burnin/burnin-digest")
    in_runtime sh -c 'mkdir -p "$1"' sh "$dir/$burnin"
    for f in vmlinuz burnin.cpio.gz SHA256SUMS; do
      # A restart serves the copy already there.
      in_runtime test -s "$dir/$burnin/$f" || in_runtime_copy "$dir/$burnin/$f" < "$lab/$burnin/$f"
    done
  fi
  logged=$(in_runtime sh -c 'if [ -f "$1/endpoint.log" ]; then wc -l < "$1/endpoint.log"; else echo 0; fi' sh "$dir" | tr -d '[:space:]')
  in_runtime sh -c 'cd "$1" || exit 1; KUBECONFIG="$1/kubeconfig" nohup ./fleet-boot-https -loader ipxe.efi -root root.pem -boot-address "$2" \
    -tls-cert endpoint.crt -tls-key endpoint.key -listen "$2:443" -evidence-listen "$2:9443" -evidence-token-file evidence.token \
    -health-file health/state -installer-dir "$1/installer" ${4:+-burnin-dir "$1/$3"} -max-windows 4 >> endpoint.log 2>&1 & echo $! > pid' \
    sh "$dir" "$bridge" "$burnin" "$burnin_digest"
  for _ in $(seq 1 30); do
    serving=$(in_runtime sh -c 'tail -n +"$2" "$1/endpoint.log" 2>/dev/null | grep "\"event\":\"serving\"" | tail -n 1' sh "$dir" "$((logged + 1))" || true)
    # Ready as the Deployment's probe reads it: the certificate verifies and
    # the windows are loaded from the cell's API.
    if [[ -n $serving ]] && in_runtime sh -c 'kill -0 "$(cat "$1/pid")" 2>/dev/null && cd "$1" && ./fleet-boot-https probe -health-file health/state' sh "$dir" 2>/dev/null; then
      for want in "\"loaderSHA256\":\"$(cat "$lab/loader/loader-digest")\"" "\"installerSHA256SUMS\":\"$(cat "$lab/installer/installer-digest")\"" ${burnin_digest:+"\"burnInSHA256SUMS\":\"$burnin_digest\""}; do
        [[ $serving == *"$want"* ]] || { echo "endpoint: derived another digest than the lab computed; want $want in $serving" >&2; exit 1; }
      done
      echo "endpoint: derived the lab's digests from the files it serves, with no digest flag"
      echo "endpoint: serving https://$bridge/boot/v1/ipxe.efi, evidence on $bridge:9443, windows loaded from the cell's API"
      [[ -z $burnin_digest ]] || echo "endpoint: serving burn-in image $burnin_digest from $burnin"
      # The served chain, as a deployment serves it: the leaf alone, never the root.
      # The file the listener serves is counted, so the check opens no
      # connection and leaves no record in the endpoint's log.
      served=$(grep -c 'BEGIN CERTIFICATE' "$lab/pki/endpoint.crt")
      echo "endpoint: -tls-cert holds $served certificate(s): the boot listener serves the leaf, without the root"
      [[ $served == 1 ]] || { echo "endpoint: the lab must serve the leaf alone, as a deployment does" >&2; exit 1; }
      return 0
    fi
    sleep 1
  done
  in_runtime tail -n 20 "$dir/endpoint.log" >&2 || true
  echo "endpoint: did not become healthy" >&2
  exit 1
}
stop() {
  # A stopping endpoint keeps its listeners for its shutdown delay and then
  # finishes the requests in flight, so the next one starts once it is gone.
  in_runtime sh -c '[ -f "$1/pid" ] || exit 0; pid=$(cat "$1/pid"); kill "$pid" 2>/dev/null
    n=0; while kill -0 "$pid" 2>/dev/null && [ "$n" -lt 60 ]; do sleep 1; n=$((n + 1)); done
    kill -9 "$pid" 2>/dev/null; rm -f "$1/pid"' sh "$dir" || true
  echo "endpoint: stopped"
}
case $action in
 start) start ;;
 stop) stop ;;
 restart) stop; sleep 2; start ;;
 *) echo "usage: endpoint.sh start|stop|restart STATE" >&2; exit 1 ;;
esac
