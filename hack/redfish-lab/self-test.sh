#!/usr/bin/env bash
# Runs the lab adapter's self-tests, BIOS and UEFI mode, without building the
# lab BMC image: the verified upstream emulator and the hash-pinned Python
# dependencies go into a scratch directory, and the tests drive the fake
# virsh and virt-fw-vars as they do in the image.
#
#   hack/redfish-lab/self-test.sh [python3]
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
python=${1:-python3}
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
bash "$here/upstream.sh" "$work/upstream" >/dev/null
"$python" -m venv "$work/venv"
"$work/venv/bin/pip" install -q --no-cache-dir --no-deps --require-hashes -r "$here/requirements.lock"
mkdir "$work/config"
cp "$here"/{populate-config.json,targets.json,firmware.json} "$work/config/"
sed "s#/etc/fleet-bmc/#$work/config/#" "$here/emulator-config.json" > "$work/config/emulator-config.json"
export FLEET_BMC_UPSTREAM=$work/upstream/src/Redfish-Interface-Emulator-1.2.2 FLEET_BMC_CONFIG=$work/config PYTHONDONTWRITEBYTECODE=1
"$work/venv/bin/python" "$here/test_adapter.py"
"$work/venv/bin/python" "$here/test_adapter_uefi.py"
