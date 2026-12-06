# shellcheck shell=bash disable=SC2034
# Shared by the https-install lab scripts: the cell's site Pod and the lab
# bridge address the endpoint and mirror bind, as the targets reach them.
lab_state() {
  state=${1:?private run state directory required}
  lab="$state/https-install"
  mkdir -p "$lab" && chmod 0700 "$lab"
  cell="$state/cell-admin.yaml"
  bridge=192.168.77.1
}
k() { kubectl --kubeconfig "$cell" --request-timeout=30s "$@"; }
in_runtime() { k -n fleet-site exec -i deploy/fleet-site -c libvirt -- "$@"; }
# A copy of a large file into the runtime: unbounded, so a slow exec stream
# is not cut at the request timeout.
in_runtime_copy() { kubectl --kubeconfig "$cell" --request-timeout=0 -n fleet-site exec -i deploy/fleet-site -c libvirt -- sh -c 'umask 077; cat > "$1"' sh "$1"; }
