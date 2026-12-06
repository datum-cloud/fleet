#!/usr/bin/env bash
# The https-install acceptance mode: on a running Redfish-mode multiplane
# topology, a staff member creates one DeviceInstallation for lab target A
# and it must reach Succeeded only from the installed OS's first-boot
# report, then the negatives. docs/operations/https-install.md says how to
# bring the topology up, what each phase proves and what has run.
#
#   acceptance-https-install.sh STATE
#
# Inputs (environment):
#   FLEET_HTTPS_INSTALL_IMAGE_URL      the pinned Debian generic raw image URL
#   FLEET_HTTPS_INSTALL_IMAGE_DIGEST   its digest, sha256:<hex>
#   FLEET_HTTPS_INSTALL_INSTALLER_DIR  vmlinuz, installer.cpio.gz, SHA256SUMS
#   FLEET_HTTPS_INSTALL_BOOT_INTERFACE the Device interface the boot MAC names
#
# Exit 3 means a piece the run needs is missing, named on stderr; nothing in
# the lab was changed by the check that found it. The endpoint's window
# client and the installer are not all it waits for: the hardware-mode cell
# site, the UEFI lab BMC in run.sh, the site runtime's firmware and tools,
# and a provider identity are missing too. Each other phase is bounded and
# recorded by harness.py; the first failure stops the run.
set -euo pipefail
umask 077
state=${1:?private state directory}
export DOCKER_CONTEXT=${FLEET_MULTIPLANE_DOCKER_CONTEXT:-colima-fleet-acceptance-tcg}
lab="$state/https-install"
ph() { python3 hack/multiplane/harness.py phase --state "$state" --name "$1" --timeout "$2" --echo -- "${@:3}"; }
hi() { ph "https-install-$1" "$2" python3 hack/multiplane/https_install_steps.py "$1" "$state"; }

missing=()
grep -qs 'func (c \*EvidenceClient) OpenWindow(' internal/httpsboot/*.go || missing+=("slice B: EvidenceClient window methods")
grep -qs 'installer-dir' cmd/fleet-boot-https/*.go || missing+=("slice B: fleet-boot-https -installer-dir")
[[ -d cmd/fleet-install && -d build/installer ]] || missing+=("slice C: cmd/fleet-install and build/installer")
grep -rqs 'fleet-site-https-boot' config/multiplane || missing+=("a config/multiplane overlay running the cell site in hardware mode with the fleet-site-https-boot, fleet-site-https-boot-root and fleet-site-https-boot-token objects")
grep -qs 'FLEET_LAB_FIRMWARE=uefi' hack/multiplane/run.sh || missing+=("run.sh building and running the lab BMC with FLEET_LAB_FIRMWARE=uefi")
grep -qs 'ovmf' hack/local-vm/Containerfile || missing+=("OVMF_CODE_4M.fd in the site runtime image (hack/local-vm/Containerfile)")
grep -qs 'openssl' hack/local-vm/Containerfile || missing+=("openssl in the site runtime image (hack/local-vm/Containerfile)")
for v in FLEET_HTTPS_INSTALL_IMAGE_URL FLEET_HTTPS_INSTALL_IMAGE_DIGEST FLEET_HTTPS_INSTALL_INSTALLER_DIR FLEET_HTTPS_INSTALL_BOOT_INTERFACE; do
  [[ -n ${!v:-} ]] || missing+=("$v")
done
[[ -f $state/cell-admin.yaml ]] || missing+=("a running Redfish-mode multiplane topology in $state")
if ((${#missing[@]})); then
  printf 'https-install: not runnable; missing:\n' >&2
  printf '  - %s\n' "${missing[@]}" >&2
  exit 3
fi

mkdir -p "$lab/endpoint" "$lab/loader" "$lab/installer"
arch=$(kubectl --kubeconfig "$state/cell-admin.yaml" -n fleet-site exec deploy/fleet-site -c libvirt -- uname -m)
case $arch in x86_64) goarch=amd64 ;; aarch64) goarch=arm64 ;; *) echo "unsupported runtime architecture $arch" >&2; exit 1 ;; esac

ph https-install-pki 120 bash hack/https-install-lab/lab-pki.sh "$state"
ph https-install-endpoint-build 600 env CGO_ENABLED=0 GOOS=linux GOARCH=$goarch go build -trimpath -o "$lab/endpoint/fleet-boot-https" ./cmd/fleet-boot-https
ph https-install-loader 3600 bash hack/boot-https/build-loader "$lab/pki/root.pem" 192.168.77.1 "$lab/loader"
cp "$lab/loader/build-1/ipxe.efi" "$lab/loader/ipxe.efi"
sed -n 's/^loader_sha256=//p' "$lab/loader/PROVENANCE" > "$lab/loader/loader-digest"
ph https-install-installer 120 sh -c 'cp "$1"/vmlinuz "$1"/installer.cpio.gz "$1"/SHA256SUMS "$2/" && printf "sha256:%s\n" "$(shasum -a 256 "$2/SHA256SUMS" | cut -d" " -f1)" > "$2/installer-digest"' sh "$FLEET_HTTPS_INSTALL_INSTALLER_DIR" "$lab/installer"
[[ -f $lab/evidence-token ]] || openssl rand -hex 32 > "$lab/evidence-token"
ph https-install-image 3900 bash hack/https-install-lab/fetch-image.sh "$lab/os.raw" "$FLEET_HTTPS_INSTALL_IMAGE_URL" "$FLEET_HTTPS_INSTALL_IMAGE_DIGEST"
ph https-install-disks 300 bash hack/https-install-lab/prepare-disks.sh "$state"
ph https-install-endpoint 300 bash hack/https-install-lab/endpoint.sh start "$state"
ph https-install-mirror 1800 bash hack/https-install-lab/mirror.sh start "$state" "$lab/os.raw"
python3 - "$lab" "$FLEET_HTTPS_INSTALL_IMAGE_DIGEST" "$FLEET_HTTPS_INSTALL_BOOT_INTERFACE" <<'PY'
import json, pathlib, sys
lab, digest, interface = pathlib.Path(sys.argv[1]), sys.argv[2], sys.argv[3]
(lab / 'inputs.json').write_text(json.dumps({
    'imageURL': (lab / 'mirror-url').read_text().strip(), 'imageDigest': digest,
    'installerDigest': (lab / 'installer' / 'installer-digest').read_text().strip(),
    'loaderDigest': (lab / 'loader' / 'loader-digest').read_text().strip(),
    'rootPEM': (lab / 'pki' / 'root.pem').read_text(), 'bootInterface': interface}, indent=2) + '\n')
PY

hi preflight 300
hi enroll-root 120
hi baseline 600
hi install 4800
hi verify 600
for negative in neg-already-on neg-not-enrolled neg-firmware-trust neg-wrong-uuid neg-site-restart neg-endpoint-restart; do
  ph "https-install-baseline-$negative" 600 python3 hack/multiplane/https_install_steps.py baseline "$state"
  hi "$negative" 4800
done
bash hack/https-install-lab/mirror.sh stop "$state"
bash hack/https-install-lab/endpoint.sh stop "$state"
echo "https-install: passed"
