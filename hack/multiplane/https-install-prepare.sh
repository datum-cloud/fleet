#!/usr/bin/env bash
# Prepare the https-install acceptance mode (run.sh --https-install) before
# the site is published: this run's lab boot root and serving certificates,
# the boot endpoint binary, a loader and an installer built to trust that
# root, the endpoint's evidence token, and the cell objects the hardware-mode
# site mounts (config/site/redfish/https-install). Fixture discovery is also
# told the serial number of target A's emulated target disk, so admission
# checks the disk the installer will find, and target A's Redfish System ID,
# so the admitted snapshot names the System the lab BMC serves. The
# https-burnin mode (FLEET_LAB_HTTPS_BURNIN=1) also builds the burn-in image
# for the same root, a second copy of it under another digest for the
# negative that needs an endpoint serving another image, and the
# commissioning-request tool that prints the plan and the request.
#
#   https-install-prepare.sh STATE
#
# Nothing here enters a source revision. Every secret stays in the private
# state directory and the cell.
set -euo pipefail
umask 077
state=${1:?private state directory}
# shellcheck source=hack/https-install-lab/common.sh disable=SC2154
. hack/https-install-lab/common.sh
lab_state "$state"
lab=$state/https-install bridge=192.168.77.1
export DOCKER_CONTEXT=${FLEET_MULTIPLANE_DOCKER_CONTEXT:-colima-fleet-acceptance-tcg}
device=fleet-provider/synthetic-device-central-01
targets=hack/redfish-lab/targets.json
read -r system serial _ < <(python3 -c 'import json,sys; t=json.load(open(sys.argv[1]))[0]; print(t["system"], t["diskSerial"], t["ip"])' "$targets")
mkdir -p "$lab/endpoint" "$lab/loader" "$lab/installer" "$lab/bootroot"

bash hack/https-install-lab/lab-pki.sh "$state"

CGO_ENABLED=0 GOOS=linux GOARCH="${FLEET_MULTIPLANE_ARCH:-arm64}" go build -trimpath -o "$lab/endpoint/fleet-boot-https" ./cmd/fleet-boot-https
echo "prepare: boot endpoint built for linux/${FLEET_MULTIPLANE_ARCH:-arm64}"

if [[ ! -f $lab/loader/loader-digest ]]; then
  bash hack/boot-https/build-loader "$lab/pki/root.pem" "$bridge" "$lab/loader" >/dev/null
  cp "$lab/loader/build-1/ipxe.efi" "$lab/loader/ipxe.efi"
  sed -n 's/^loader_sha256=//p' "$lab/loader/PROVENANCE" > "$lab/loader/loader-digest"
fi
echo "prepare: loader $(cat "$lab/loader/loader-digest") trusts the lab root and boots from $bridge"

if [[ ! -f $lab/installer/installer-digest ]]; then
  cp "$lab/pki/root.pem" "$lab/bootroot/root.pem"
  docker buildx build --quiet --platform linux/amd64 --target installer --build-context bootroot="$lab/bootroot" \
    --output type=local,dest="$lab/installer" -f build/boot-https.Dockerfile . >/dev/null
  for f in vmlinuz installer.cpio.gz SHA256SUMS; do [[ -s $lab/installer/$f ]] || { echo "prepare: the installer build wrote no $f" >&2; exit 1; }; done
  (cd "$lab/installer" && shasum -a 256 -c SHA256SUMS >/dev/null)
  printf 'sha256:%s\n' "$(shasum -a 256 "$lab/installer/SHA256SUMS" | cut -d' ' -f1)" > "$lab/installer/installer-digest"
fi
echo "prepare: installer $(cat "$lab/installer/installer-digest") trusts the lab root"

if [[ ${FLEET_LAB_HTTPS_BURNIN:-0} == 1 ]]; then
  if [[ ! -f $lab/burnin/burnin-digest ]]; then
    cp "$lab/pki/root.pem" "$lab/bootroot/root.pem"
    docker buildx build --quiet --platform linux/amd64 --target burnin --build-context bootroot="$lab/bootroot" \
      --output type=local,dest="$lab/burnin" -f build/boot-https.Dockerfile . >/dev/null
    for f in vmlinuz burnin.cpio.gz SHA256SUMS; do [[ -s $lab/burnin/$f ]] || { echo "prepare: the burn-in build wrote no $f" >&2; exit 1; }; done
    (cd "$lab/burnin" && shasum -a 256 -c SHA256SUMS >/dev/null)
    printf 'sha256:%s\n' "$(shasum -a 256 "$lab/burnin/SHA256SUMS" | cut -d' ' -f1)" > "$lab/burnin/burnin-digest"
  fi
  # The same two files listed in the other order: an image the endpoint
  # verifies and serves under a digest no plan in this run pins.
  mkdir -p "$lab/burnin-other"
  cp "$lab/burnin/vmlinuz" "$lab/burnin/burnin.cpio.gz" "$lab/burnin-other/"
  sort -k2 -r "$lab/burnin/SHA256SUMS" > "$lab/burnin-other/SHA256SUMS"
  (cd "$lab/burnin-other" && shasum -a 256 -c SHA256SUMS >/dev/null)
  printf 'sha256:%s\n' "$(shasum -a 256 "$lab/burnin-other/SHA256SUMS" | cut -d' ' -f1)" > "$lab/burnin-other/burnin-digest"
  [[ $(cat "$lab/burnin/burnin-digest") != "$(cat "$lab/burnin-other/burnin-digest")" ]] || { echo 'prepare: the second burn-in digest equals the first' >&2; exit 1; }
  go build -trimpath -o "$lab/commissioning-request" ./hack/commissioning-request
  echo "prepare: burn-in image $(cat "$lab/burnin/burnin-digest") trusts the lab root and holds no storage driver"
fi

[[ -f $lab/evidence.token ]] || openssl rand -hex 32 > "$lab/evidence.token"

python3 - "$state/redfish/fixture-enrollment.json" "$device" "$serial" "$system" <<'PY'
import hashlib, json, pathlib, sys
path, device, serial, system = pathlib.Path(sys.argv[1]), sys.argv[2], sys.argv[3], sys.argv[4]
enrollment = json.loads(path.read_text())
target = enrollment[device]
target['systemID'] = system
# Every other disk keeps the serial fixture discovery derives for it
# (internal/site/fixture.Drives), so no two disks share a serial.
target['diskSerials'] = [serial] + ['SIM-%02d-%s' % (i, hashlib.sha256((device + '/' + d).encode()).hexdigest()[:12].upper())
                                    for i, d in enumerate(target['disks']) if i]
path.write_text(json.dumps(enrollment, indent=2, sort_keys=True) + '\n')
PY
echo "prepare: fixture discovery reports $device's target disk as $serial and its Redfish System as $system"

cell_name="$(cat "$state/prefix")-cell"
# The site reads the credential only as <namespace>_<name>.<key>.
name=${device/\//_}
apply() { k -n fleet-site create "$@" --dry-run=client -o yaml | k apply -f - >/dev/null; }
apply secret generic fleet-site-hardware-bmc \
  --from-file="$name.username=$state/redfish/bmc-username" \
  --from-file="$name.password=$state/redfish/bmc-password.token" \
  --from-file="$name.tlsPublicKeySHA256=$state/redfish/bmc-pin"
apply secret generic fleet-site-https-boot-token --from-file=token="$lab/evidence.token"
apply configmap fleet-site-https-boot \
  --from-literal=FLEET_HTTPS_BOOT_URL="https://$bridge/boot/v1/ipxe.efi" \
  --from-literal=FLEET_HTTPS_BOOT_LOADER_DIGEST="$(cat "$lab/loader/loader-digest")" \
  --from-literal=FLEET_HTTPS_BOOT_ROOT_FILE=/etc/fleet-https-boot/root.pem \
  --from-literal=FLEET_HTTPS_BOOT_EVIDENCE_ORIGIN="https://$bridge:9443" \
  --from-literal=FLEET_HTTPS_BOOT_EVIDENCE_TOKEN_FILE=/var/run/fleet/https-boot/token \
  --from-literal=FLEET_HTTPS_INSTALL_INSTALLER_DIGEST="$(cat "$lab/installer/installer-digest")"
apply configmap fleet-site-https-boot-root --from-file=root.pem="$lab/pki/root.pem"
image_url=${FLEET_HTTPS_INSTALL_IMAGE_URL:-$(sed -n 's/^url=//p' build/installer/debian-image.pin)}
apply configmap fleet-lab-image-egress \
  --from-literal=FLEET_LAB_IMAGE_EGRESS_URL="$image_url" \
  --from-literal=FLEET_LAB_IMAGE_EGRESS="${FLEET_LAB_IMAGE_EGRESS:-public443}"
echo "prepare: lab targets may reach the image mirror for $image_url over TCP 443 (${FLEET_LAB_IMAGE_EGRESS:-public443})"
echo "prepare: target A's BMC credential, the install settings and the evidence token created in the cell for $cell_name"
