#!/usr/bin/env bash
# Self-test for check-no-storage on synthetic initrds. It builds no image.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
check="$here/check-no-storage"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }
export MIN_MODULES=20
modules=usr/lib/modules/6.1.0-0-amd64

# tree NAME writes a root that passes; pack NAME archives it.
tree() {
  local root=$work/$1
  mkdir -p "$root/$modules/kernel/drivers/net" "$root/usr/local/sbin" "$root/etc/fleet-burnin" "$root/usr/bin"
  for n in $(seq 1 25); do : > "$root/$modules/kernel/drivers/net/nic$n.ko"; done
  echo 'kernel/drivers/net/nic1.ko: kernel/drivers/net/nic2.ko' > "$root/$modules/modules.dep"
  echo 'kernel/fs/binfmt_elf.ko' > "$root/$modules/modules.builtin"
  : > "$root/init"
  : > "$root/usr/local/sbin/fleet-burnin"
  : > "$root/etc/fleet-burnin/boot-root.pem"
  mkdir -p "$root/usr/share/bash-completion/completions" && : > "$root/usr/share/bash-completion/completions/wipefs"
  : > "$root/usr/bin/dd"
}
pack() { (cd "$work/$1" && find . -mindepth 1 | sed 's|^\./||' | sort | cpio --quiet -o -H newc | gzip -n > "$work/$1.cpio.gz"); }
refused() {
  local name=$1 want=$2 out
  pack "$name"
  if out=$("$check" "$work/$name.cpio.gz" 2>&1); then fail "$name passed"; fi
  grep -q "$want" <<<"$out" || fail "$name was refused for another reason: $out"
}

tree clean
pack clean
"$check" "$work/clean.cpio.gz" >/dev/null || fail "a clean image was refused"

tree nvme
mkdir -p "$work/nvme/$modules/kernel/drivers/nvme/host" && : > "$work/nvme/$modules/kernel/drivers/nvme/host/nvme.ko"
refused nvme 'holds storage modules'
tree stray
: > "$work/stray/$modules/kernel/drivers/net/virtio_blk.ko"
refused stray 'holds storage modules'
tree filesystem
mkdir -p "$work/filesystem/$modules/kernel/fs/ext4" && : > "$work/filesystem/$modules/kernel/fs/ext4/ext4.ko"
refused filesystem 'holds storage modules'
tree dep
echo 'kernel/drivers/scsi/sd_mod.ko:' >> "$work/dep/$modules/modules.dep"
refused dep 'modules.dep names storage modules'
tree builtin
echo 'kernel/drivers/ata/libata.ko' >> "$work/builtin/$modules/modules.builtin"
refused builtin 'modules.builtin names storage modules'
tree gdisk
mkdir -p "$work/gdisk/usr/sbin" && : > "$work/gdisk/usr/sbin/gdisk"
refused gdisk 'holds disk tools'
for tool in wipefs blkdiscard mkswap swapon losetup fstrim fdisk sfdisk mkfs.ext4 mke2fs e2fsck fsck blockdev; do
  tree "tool-$tool"
  mkdir -p "$work/tool-$tool/usr/sbin" && : > "$work/tool-$tool/usr/sbin/$tool"
  refused "tool-$tool" 'holds disk tools'
done
tree bin
mkdir -p "$work/bin/bin" && : > "$work/bin/bin/wipefs"
refused bin 'holds disk tools'
tree installer
: > "$work/installer/usr/local/sbin/fleet-install"
refused installer 'holds disk tools'
tree workload
rm "$work/workload/usr/local/sbin/fleet-burnin"
refused workload 'has no usr/local/sbin/fleet-burnin'
tree thin
rm "$work/thin/$modules/kernel/drivers/net"/nic1?.ko
refused thin 'not the burn-in image'
: > "$work/empty.cpio.gz"
if "$check" "$work/empty.cpio.gz" >/dev/null 2>&1; then fail "an empty file passed"; fi
echo "OK: check-no-storage refuses every storage module, disk tool and unreadable image it was given"
