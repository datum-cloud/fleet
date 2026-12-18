#!/usr/bin/env bash
# The https-install acceptance mode (run.sh --https-install): on the
# Redfish-mode topology with its cell site in hardware mode, a staff member
# creates one DeviceInstallation for lab target A and it must reach
# Succeeded only from the installed OS's first-boot report, starting from a
# powered-on server with no boot root enrolled, then the negatives. hack/multiplane/https-install-prepare.sh built this run's boot
# root, loader and installer and created the site's install settings before
# the site was published. The installer trusts only the system CA bundle
# for the image, as on a real server, so it downloads the pinned image from
# its public mirror through the lab bridge's NAT, resolving it with the
# bridge's DNS forwarder (FLEET_LAB_TARGET_DNS). docs/operations/https-install.md
# says what each phase proves and what has run.
#
#   acceptance-https-install.sh STATE
#
# Inputs (environment), defaulted from build/installer/debian-image.pin:
#   FLEET_HTTPS_INSTALL_IMAGE_URL      the pinned Debian generic raw image URL,
#                                      which the installer fetches itself
#   FLEET_HTTPS_INSTALL_IMAGE_DIGEST   its digest, sha256:<hex>
#   FLEET_HTTPS_INSTALL_BOOT_INTERFACE the Device interface the boot MAC names
#
# Exit 3 means a piece the run needs is missing, named on stderr; nothing in
# the lab was changed by the check that found it. Each other phase is bounded
# and recorded by harness.py; the first failure stops the run, after the
# lab's diagnostics are written to evidence/https-install.
set -euo pipefail
umask 077
state=${1:?private state directory}
export DOCKER_CONTEXT=${FLEET_MULTIPLANE_DOCKER_CONTEXT:-colima-fleet-acceptance-tcg}
lab="$state/https-install"
pin=build/installer/debian-image.pin
export FLEET_HTTPS_INSTALL_IMAGE_URL=${FLEET_HTTPS_INSTALL_IMAGE_URL:-$(sed -n 's/^url=//p' "$pin")}
export FLEET_HTTPS_INSTALL_IMAGE_DIGEST=${FLEET_HTTPS_INSTALL_IMAGE_DIGEST:-sha256:$(sed -n 's/^sha256=//p' "$pin")}
export FLEET_HTTPS_INSTALL_BOOT_INTERFACE=${FLEET_HTTPS_INSTALL_BOOT_INTERFACE:-primary}
ph() { python3 hack/multiplane/harness.py phase --state "$state" --name "$1" --timeout "$2" --echo -- "${@:3}"; }
hi() { ph "https-install-$1" "$2" python3 hack/multiplane/https_install_steps.py "$1" "$state"; }
diagnose() {
  local code=$?
  [[ $code == 0 ]] || bash hack/https-install-lab/diagnose.sh "$state" || true
  exit "$code"
}
trap diagnose EXIT

missing=()
for v in FLEET_HTTPS_INSTALL_IMAGE_URL FLEET_HTTPS_INSTALL_IMAGE_DIGEST FLEET_HTTPS_INSTALL_BOOT_INTERFACE; do
  [[ -n ${!v:-} ]] || missing+=("$v")
done
[[ -f $state/cell-admin.yaml ]] || missing+=("a running Redfish-mode multiplane topology in $state")
for f in endpoint/fleet-boot-https loader/ipxe.efi loader/loader-digest installer/installer-digest pki/root.pem evidence.token; do
  [[ -f $lab/$f ]] || missing+=("$lab/$f (hack/multiplane/https-install-prepare.sh)")
done
if ((${#missing[@]})); then
  printf 'https-install: not runnable; missing:\n' >&2
  printf '  - %s\n' "${missing[@]}" >&2
  exit 3
fi

ph https-install-dispatch 900 sh -c 'python3 hack/multiplane/flux.py publish "$1" --revision "$(python3 -c "import json,sys; print(max(r[\"revision\"] for r in json.load(open(sys.argv[1]))) + 1)" "$1/flux-revisions.json")" --site dispatch --purpose "enable dispatch for the https-install acceptance" --cluster cell --cluster hub --cluster platform --timeout 600 >/dev/null && echo "https-install-dispatch: cell Flux enabled dispatch"' sh "$state"
hi bridge 360
ph https-install-egress 300 sh -c 'bash hack/https-install-lab/egress.sh "$1" "$2" > "$1/evidence/https-install-egress.log" 2>&1; code=$?; cat "$1/evidence/https-install-egress.log"; exit "$code"' sh "$state" "$FLEET_HTTPS_INSTALL_IMAGE_URL"
ph https-install-disks 300 bash hack/https-install-lab/prepare-disks.sh "$state"
ph https-install-endpoint 600 bash hack/https-install-lab/endpoint.sh start "$state"
python3 - "$lab" "$FLEET_HTTPS_INSTALL_IMAGE_DIGEST" "$FLEET_HTTPS_INSTALL_BOOT_INTERFACE" "$FLEET_HTTPS_INSTALL_IMAGE_URL" <<'PY'
import json, pathlib, sys
lab, digest, interface = pathlib.Path(sys.argv[1]), sys.argv[2], sys.argv[3]
(lab / 'inputs.json').write_text(json.dumps({
    'imageURL': sys.argv[4], 'imageDigest': digest,
    'loaderDigest': (lab / 'loader' / 'loader-digest').read_text().strip(),
    'rootPEM': (lab / 'pki' / 'root.pem').read_text(), 'bootInterface': interface}, indent=2) + '\n')
PY

hi preflight 300
hi unprepared 600
hi install 4800
hi verify 1800
bash hack/https-install-lab/diagnose.sh "$state" https-install-positive >/dev/null
# endpoint-restart is a second positive install, run like a negative: from a
# server that is off and a blank target disk.
negatives=${FLEET_HTTPS_INSTALL_NEGATIVES:-neg-secure-boot neg-wrong-uuid neg-firmware-trust neg-site-restart}
for negative in endpoint-restart $negatives; do
  ph "https-install-baseline-$negative" 600 python3 hack/multiplane/https_install_steps.py baseline "$state"
  ph "https-install-blank-$negative" 300 bash hack/https-install-lab/prepare-disks.sh "$state" blank-target
  hi "$negative" 4800
done
bash hack/https-install-lab/endpoint.sh stop "$state"
hi evidence 300
echo "https-install: passed"
