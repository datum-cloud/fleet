#!/usr/bin/env bash
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
collect="$here/collect-licenses"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }
commit=0123456789abcdef0123456789abcdef01234567

fixture() {
  local in=$1
  mkdir -p "$in/ipxe/build" "$in/debian/doc/busybox-static" "$in/debian/doc/libc6" "$in/debian/doc/gdisk" "$in/debian/common-licenses" "$work/tree/ipxe-$commit/src"
  echo "$commit" > "$in/ipxe/COMMIT"
  printf 'GPL2_OR_LATER\nGPL2_OR_LATER_OR_UBDL\n' > "$in/ipxe/LICENCES"
  for file in COPYING COPYING.GPLv2 COPYING.UBDL; do echo "$file text" > "$in/ipxe/$file"; done
  echo all: > "$work/tree/ipxe-$commit/src/Makefile"
  tar -C "$work/tree" -czf "$in/ipxe/ipxe-$commit.tar.gz" "ipxe-$commit"
  for file in general.h crypto.h diag.ipxe root.pem TOOLCHAIN boot-https.Dockerfile; do echo "$file" > "$in/ipxe/build/$file"; done
  echo 20251117T000000Z > "$in/debian/SNAPSHOT"
  printf 'busybox-static\t1:1.35.0-4+b5\tbusybox\t1:1.35.0-4\tglibc (= 2.36-9+deb12u13)\nlibc6\t2.36-9+deb12u13\tglibc\t2.36-9+deb12u13\t\ngdisk\t1.0.9-2.1\tgdisk\t1.0.9-2.1\t\n' > "$in/debian/PACKAGES"
  printf 'busybox-static=1:1.35.0-4+b5\nlibc6=2.36-9+deb12u13\ngdisk=1.0.9-2.1\n' > "$in/debian/installer-packages"
  printf 'busybox-static=1:1.35.0-4+b5\nlibc6=2.36-9+deb12u13\n' > "$in/debian/burnin-packages"
  printf 'BusyBox is licensed under the GPL.\nSee /usr/share/common-licenses/GPL-2.\n' > "$in/debian/doc/busybox-static/copyright"
  printf 'Format: https://www.debian.org/doc/packaging-manuals/copyright-format/1.0/\n\nFiles: *\nLicense: LGPL-2.1+\n\nLicense: LGPL-2.1+\n See /usr/share/common-licenses/LGPL-2.1\n' > "$in/debian/doc/libc6/copyright"
  printf 'Format: https://www.debian.org/doc/packaging-manuals/copyright-format/1.0/\n\nFiles: *\nLicense: GPL-2+\n See /usr/share/common-licenses/GPL-2 and the manual under\n /usr/share/common-licenses/GFDL-3.\n' > "$in/debian/doc/gdisk/copyright"
  echo GPL-2 > "$in/debian/common-licenses/GPL-2"
  echo LGPL-2.1 > "$in/debian/common-licenses/LGPL-2.1"
  printf 'gdisk\tGFDL-3\n' > "$in/reference-exceptions"
  echo notice > "$in/NOTICE"
}

case_n=0
expect() {
  local want=$1 name=$2 mutate=$3 msg=${4-}
  local in="$work/$name/in" out="$work/$name/out" log="$work/$name/log"
  mkdir -p "$work/$name"
  rm -rf "$work/tree"
  fixture "$in"
  (cd "$in" && eval "$mutate")
  if "$collect" "$in" "$out" > "$log" 2>&1; then got=pass; else got=fail; fi
  [ "$got" = "$want" ] || { cat "$log" >&2; fail "$name: want $want, got $got"; }
  [ -z "$msg" ] || grep -qF "$msg" "$log" || { cat "$log" >&2; fail "$name: failed for another reason"; }
  case_n=$((case_n + 1))
}

expect pass complete ':'
out="$work/complete/out"
grep -qxF "$(printf 'ipxe\t%s\tipxe\t%s\t/boot/ipxe.efi\tGPL2_OR_LATER, GPL2_OR_LATER_OR_UBDL\tipxe/COPYING' "$commit" "$commit")" "$out/COMPONENTS.tsv" || fail "COMPONENTS.tsv does not list iPXE"
grep -qxF "$(printf 'busybox-static\t1:1.35.0-4+b5\tbusybox\t1:1.35.0-4\t/boot/installer, /boot/burnin\tGPL-2\tdebian/copyright/busybox-static')" "$out/COMPONENTS.tsv" || fail "COMPONENTS.tsv does not list busybox-static in both images"
grep -qxF "$(printf 'gdisk\t1.0.9-2.1\tgdisk\t1.0.9-2.1\t/boot/installer\tGPL-2+\tdebian/copyright/gdisk')" "$out/COMPONENTS.tsv" || fail "COMPONENTS.tsv does not list gdisk in the installer only"
grep -qxF "$(printf 'glibc\t2.36-9+deb12u13\thttps://snapshot.debian.org/package/glibc/2.36-9+deb12u13/')" "$out/debian/SOURCES.tsv" || fail "SOURCES.tsv does not list glibc once"
[ "$(grep -c '^glibc' "$out/debian/SOURCES.tsv")" = 1 ] || fail "SOURCES.tsv lists glibc more than once"
grep -qxF "$(printf 'busybox\t1:1.35.0-4\thttps://snapshot.debian.org/package/busybox/1:1.35.0-4/')" "$out/debian/SOURCES.tsv" || fail "SOURCES.tsv does not list busybox"
[ -s "$out/ipxe/ipxe-$commit.tar.gz" ] && [ -s "$out/ipxe/COPYING.UBDL" ] && [ -s "$out/ipxe/build/diag.ipxe" ] || fail "the iPXE source and notices were not collected"
[ -s "$out/debian/copyright/libc6" ] && [ -s "$out/debian/common-licenses/LGPL-2.1" ] && [ -s "$out/NOTICE" ] || fail "the Debian and Go notices were not collected"
grep -qF "snapshot.debian.org/archive/debian/20251117T000000Z/" "$out/SOURCE-OFFER" || fail "the source offer does not name the snapshot"
grep -qF "ipxe-$commit.tar.gz" "$out/SOURCE-OFFER" || fail "the source offer does not name the iPXE source"

expect fail copyright-missing 'rm debian/doc/libc6/copyright' "libc6 2.36-9+deb12u13 ships without its copyright file"
expect fail copyright-empty ': > debian/doc/gdisk/copyright' "gdisk 1.0.9-2.1 ships without its copyright file"
expect fail common-license-missing 'rm debian/common-licenses/LGPL-2.1' "names /usr/share/common-licenses/LGPL-2.1"
expect fail exception-unused 'printf "libc6\tGPL-9\n" >> reference-exceptions' "lists libc6 GPL-9"
expect fail exception-missing ': > reference-exceptions' "names /usr/share/common-licenses/GFDL-3"
expect fail exceptions-file-missing 'rm reference-exceptions' "no reference exceptions file"
expect fail ipxe-ubdl-missing 'rm ipxe/COPYING.UBDL' "ships without its COPYING.UBDL"
expect fail ipxe-gpl-missing 'rm ipxe/COPYING.GPLv2' "ships without its COPYING.GPLv2"
expect fail ipxe-source-missing "rm ipxe/ipxe-$commit.tar.gz" "corresponding source of iPXE"
expect fail ipxe-source-other-commit "rm -rf '$work/tree'; mkdir -p '$work/tree/ipxe-other/src'; echo all: > '$work/tree/ipxe-other/src/Makefile'; tar -C '$work/tree' -czf ipxe/ipxe-$commit.tar.gz ipxe-other" "does not hold exactly the tree"
expect fail ipxe-commit-malformed 'echo main > ipxe/COMMIT' "iPXE commit is missing or malformed"
expect fail ipxe-licences-empty ': > ipxe/LICENCES' "declares no iPXE file licences"
expect fail ipxe-build-input-missing 'rm ipxe/build/diag.ipxe' "build input diag.ipxe"
expect fail snapshot-missing 'rm debian/SNAPSHOT' "Debian snapshot is missing"
expect fail table-empty ': > debian/PACKAGES' "no Debian package table"
expect fail table-row-short 'printf "kmod\t30\n" >> debian/PACKAGES' "malformed package row 4"
expect fail table-stale 'printf "kmod=30+20221128-1\n" >> debian/installer-packages' "differs from the installer's package list"
expect fail burnin-extra 'printf "kmod=30+20221128-1\n" >> debian/burnin-packages' "burn-in image ships packages the installer does not: kmod"
expect fail burnin-empty ': > debian/burnin-packages' "burn-in image lists no Debian packages"
expect fail notice-missing 'rm NOTICE' "Go module NOTICE is missing"
echo "OK: collect-licenses passes $case_n cases"
