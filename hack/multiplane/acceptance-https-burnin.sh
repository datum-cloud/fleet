#!/usr/bin/env bash
# The https-burnin acceptance mode (run.sh --https-burnin): on the
# https-install lab, with its cell site in hardware mode, a plan author
# writes one HTTPSBootBurnIn plan and an operator creates one staff
# DeviceCommissioning for lab target A. It must end Passed from the burn-in
# image's own verdict, starting from a powered-on server with no boot root
# enrolled, leave the server off with its disks unchanged and make the
# Device's MachineCapacity Prepared. Then the negatives.
# hack/multiplane/https-install-prepare.sh built this run's boot root,
# loader, installer and burn-in image and created the site's HTTPS boot
# settings before the site was published; the burn-in takes no setting of
# its own. docs/operations/https-burnin.md says what each phase proves and
# what has run.
#
#   acceptance-https-burnin.sh STATE
#
# Exit 3 means a piece the run needs is missing, named on stderr; nothing in
# the lab was changed by the check that found it. Each other phase is bounded
# and recorded by harness.py; the first failure stops the run, after the
# lab's diagnostics are written to evidence/https-burnin.
set -euo pipefail
umask 077
state=${1:?private state directory}
export DOCKER_CONTEXT=${FLEET_MULTIPLANE_DOCKER_CONTEXT:-colima-fleet-acceptance-tcg}
lab="$state/https-install"
ph() { python3 hack/multiplane/harness.py phase --state "$state" --name "$1" --timeout "$2" --echo -- "${@:3}"; }
bi() { ph "https-burnin-$1" "$2" python3 hack/multiplane/https_burnin_steps.py "$1" "$state"; }
diagnose() {
  local code=$?
  if [[ $code != 0 ]]; then
    bash hack/https-install-lab/diagnose.sh "$state" https-burnin || true
    kubectl --kubeconfig "$state/provider/bootstrap-project.json" --request-timeout=30s -n fleet-provider get devicecommissionings,devicecommissioningplans,machinecapacities -o yaml \
      > "$state/evidence/https-burnin/commissionings.log" 2>&1 || true
  fi
  exit "$code"
}
trap diagnose EXIT

missing=()
[[ -f $state/cell-admin.yaml ]] || missing+=("a running Redfish-mode multiplane topology in $state")
for f in endpoint/fleet-boot-https loader/ipxe.efi loader/loader-digest installer/installer-digest burnin/burnin-digest burnin/burnin.cpio.gz \
  burnin-other/burnin-digest commissioning-request pki/root.pem evidence.token; do
  [[ -f $lab/$f ]] || missing+=("$lab/$f (hack/multiplane/https-install-prepare.sh with FLEET_LAB_HTTPS_BURNIN=1)")
done
if ((${#missing[@]})); then
  printf 'https-burnin: not runnable; missing:\n' >&2
  printf '  - %s\n' "${missing[@]}" >&2
  exit 3
fi

ph https-burnin-dispatch 900 sh -c 'python3 hack/multiplane/flux.py publish "$1" --revision "$(python3 -c "import json,sys; print(max(r[\"revision\"] for r in json.load(open(sys.argv[1]))) + 1)" "$1/flux-revisions.json")" --site dispatch --purpose "enable dispatch for the https-burnin acceptance" --cluster cell --cluster hub --cluster platform --timeout 600 >/dev/null && echo "https-burnin-dispatch: cell Flux enabled dispatch"' sh "$state"
bi bridge 360
ph https-burnin-disks 300 bash hack/https-install-lab/prepare-disks.sh "$state"
ph https-burnin-endpoint 600 bash hack/https-install-lab/endpoint.sh start "$state"
python3 - "$lab" <<'PY'
import json, pathlib, sys
lab = pathlib.Path(sys.argv[1])
(lab / 'inputs.json').write_text(json.dumps({
    'burnInDigest': (lab / 'burnin' / 'burnin-digest').read_text().strip(),
    'otherBurnInDigest': (lab / 'burnin-other' / 'burnin-digest').read_text().strip(),
    'installerDigest': (lab / 'installer' / 'installer-digest').read_text().strip(),
    'loaderDigest': (lab / 'loader' / 'loader-digest').read_text().strip(),
    'rootPEM': (lab / 'pki' / 'root.pem').read_text()}, indent=2) + '\n')
PY

bi preflight 300
bi plan 300
bi unprepared 600
bi burnin 4200
bi verify 900
bash hack/https-install-lab/diagnose.sh "$state" https-burnin-positive >/dev/null
negatives=${FLEET_HTTPS_BURNIN_NEGATIVES:-neg-secure-boot neg-wrong-uuid neg-other-image neg-endpoint-restart neg-site-restart neg-suspended neg-forged-report}
for negative in $negatives; do
  ph "https-burnin-baseline-$negative" 600 python3 hack/multiplane/https_burnin_steps.py baseline "$state"
  bi "$negative" 4200
done
bash hack/https-install-lab/endpoint.sh stop "$state"
bi evidence 300
echo "https-burnin: passed"
