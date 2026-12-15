#!/usr/bin/env bash
# Create target A's two lab NVMe disks in the site runtime: a sparse target
# the installer may write and a decoy carrying an ext4 filesystem it must
# never touch. Prints both digests; the acceptance compares them after the
# run. Refuses to replace a disk that already exists.
#   prepare-disks.sh STATE                create both disks
#   prepare-disks.sh STATE blank-target   empty the target again, only while
#                                         target A is shut off, so a negative
#                                         after an install starts from the
#                                         same blank disk as the positive and
#                                         firmware finds no installed OS to
#                                         fall back to
set -euo pipefail
# shellcheck source=hack/https-install-lab/common.sh
. "$(dirname "$0")/common.sh"
lab_state "${1:-}"
targets="$(dirname "$0")/../redfish-lab/targets.json"
read -r target decoy domain < <(python3 -c 'import json,sys; t=json.load(open(sys.argv[1]))[0]; print(t["uefiDisk"], t["decoyDisk"], t["domain"])' "$targets")
target_bytes=${FLEET_LAB_UEFI_DISK_BYTES:-$((10 << 30))}
decoy_bytes=${FLEET_LAB_DECOY_DISK_BYTES:-$((1 << 30))}
if [[ ${2:-} == blank-target ]]; then
  in_runtime sh -eu -c '
    state=$(virsh --connect "qemu:///system?socket=/run/fleet-libvirt/libvirt-sock" domstate "$3" 2>/dev/null || echo undefined)
    case "$state" in "shut off"|undefined) ;; *) echo "target A is $state; blank its disk only while it is off" >&2; exit 1 ;; esac
    [ -f "$1" ] || { echo "$1 does not exist" >&2; exit 1; }
    truncate -s 0 "$1"
    truncate -s "$2" "$1"
    sha256sum "$1"
  ' sh "$target" "$target_bytes" "$domain"
  exit 0
fi
in_runtime sh -eu -c '
  for d in "$1" "$3"; do [ ! -e "$d" ] || { echo "$d already exists" >&2; exit 1; }; done
  truncate -s "$2" "$1"
  truncate -s "$4" "$3"
  command -v mkfs.ext4 >/dev/null || { echo "the site runtime has no mkfs.ext4 for the decoy" >&2; exit 1; }
  mkfs.ext4 -q -F -L fleet-decoy "$3"
  sha256sum "$1" "$3"
' sh "$target" "$target_bytes" "$decoy" "$decoy_bytes"
