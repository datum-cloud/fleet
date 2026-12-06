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
