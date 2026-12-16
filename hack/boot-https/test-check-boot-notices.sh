#!/usr/bin/env bash
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
check="$here/check-boot-notices"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }
sha() { shasum -a 256 "$1" | cut -d' ' -f1; }

image() {
  local boot=$1 n=$2 doc=$1.doc
  mkdir -p "$boot/installer" "$boot/burnin" "$doc/ipxe" "$doc/debian/copyright"
  printf 'loader %s' "$n" > "$boot/ipxe.efi"
  printf 'root' > "$boot/root.pem"
  (cd "$boot" && shasum -a 256 ipxe.efi root.pem > SHA256SUMS)
  printf 'kernel %s' "$n" > "$boot/installer/vmlinuz"; printf 'installer %s' "$n" > "$boot/installer/installer.cpio.gz"
  (cd "$boot/installer" && shasum -a 256 installer.cpio.gz vmlinuz > SHA256SUMS)
  printf 'kernel %s' "$n" > "$boot/burnin/vmlinuz"; printf 'burnin %s' "$n" > "$boot/burnin/burnin.cpio.gz"
  (cd "$boot/burnin" && shasum -a 256 burnin.cpio.gz vmlinuz > SHA256SUMS)
  printf 'component\tversion\tsource\tsource_version\tships_in\tlicenses\tnotice\n' > "$doc/COMPONENTS.tsv"
  printf 'ipxe\tv%s\tipxe\tv%s\t/boot/ipxe.efi\tGPL2_OR_LATER\tipxe/COPYING\n' "$n" "$n" >> "$doc/COMPONENTS.tsv"
  printf 'busybox\t%s\tbusybox\t%s\t/boot/installer, /boot/burnin\tGPL-2\tdebian/copyright/busybox\n' "$n" "$n" >> "$doc/COMPONENTS.tsv"
  printf 'ipxe licence %s' "$n" > "$doc/ipxe/COPYING"
  printf 'ipxe source %s' "$n" > "$doc/ipxe/ipxe-v$n.tar.gz"
  printf 'busybox copyright %s' "$n" > "$doc/debian/copyright/busybox"
  printf 'source\tversion\tsnapshot_url\nbusybox\t%s\thttps://snapshot.debian.org/package/busybox/%s/\n' "$n" "$n" > "$doc/debian/SOURCES.tsv"
  printf 'offer %s' "$n" > "$doc/SOURCE-OFFER"
  printf 'notice %s' "$n" > "$doc/NOTICE"
}
image "$work/first" 1
"$here/carry-generations" "$work/absent" "$work/first" 203.0.113.10 3 "$work/absent.doc" "$work/first.doc" >/dev/null 2>&1
image "$work/second" 2
"$here/carry-generations" "$work/first" "$work/second" 203.0.113.10 3 "$work/first.doc" "$work/second.doc" >/dev/null 2>&1
read -r l1 i1 b1 <<< "$(sed -n 3p "$work/second/GENERATIONS" | sed 's/sha256://g')"
carried="previous/$l1/$i1/$b1"

case_n=0
expect() {
  local want=$1 name=$2 mutate=$3 msg=${4-} got
  rm -rf "$work/case" "$work/case.doc"
  cp -R "$work/second" "$work/case"
  cp -R "$work/second.doc" "$work/case.doc"
  (cd "$work" && eval "$mutate")
  if "$check" "$work/case" "$work/case.doc" > "$work/log" 2>&1; then got=pass; else got=fail; fi
  [ "$got" = "$want" ] || { cat "$work/log" >&2; fail "$name: want $want, got $got"; }
  [ -z "$msg" ] || grep -qF "$msg" "$work/log" || { cat "$work/log" >&2; fail "$name: failed for another reason"; }
  case_n=$((case_n + 1))
}

expect pass complete ':'
grep -qF "every one of 16 served boot files" "$work/log" || fail "complete: checked $(cat "$work/log")"
expect pass first-build "rm -rf case case.doc; cp -R first case; cp -R first.doc case.doc"
expect fail carried-notice-removed "rm case.doc/$carried/debian/copyright/busybox" "lists debian/copyright/busybox, which it does not hold"
expect fail own-notice-removed "rm case.doc/ipxe/COPYING" "the license folder . lists ipxe/COPYING"
expect fail carried-folder-removed "rm -r case.doc/$carried" "has no COMPONENTS.tsv"
expect fail carried-offer-removed "rm case.doc/$carried/SOURCE-OFFER" "has no SOURCE-OFFER"
expect fail own-notice-file-removed "rm case.doc/NOTICE" "the license folder . has no NOTICE"
expect fail carried-ipxe-source-removed "rm case.doc/$carried/ipxe/ipxe-v1.tar.gz" "has no source of iPXE v1"
expect fail carried-debian-sources-removed "rm case.doc/$carried/debian/SOURCES.tsv" "lists no Debian source"
expect fail carried-file-unlisted "grep -v '^/boot/previous/installer/$i1/vmlinuz' case.doc/BOOT-FILES.tsv > x && mv x case.doc/BOOT-FILES.tsv" "/boot/previous/installer/$i1/vmlinuz is served without an entry"
expect fail new-served-file "printf extra > case/previous/installer/$i1/extra" "/boot/previous/installer/$i1/extra is served without an entry"
expect fail listed-not-served "rm case/previous/burnin/$b1/vmlinuz" "/boot/previous/burnin/$b1/vmlinuz, which is not served"
expect fail changed-file "printf x >> case/previous/loader/$l1/ipxe.efi" "does not have the sha256"
expect fail duplicate-row "sed -n 2p case.doc/BOOT-FILES.tsv >> case.doc/BOOT-FILES.tsv" "more than once"
expect fail folder-without-component "awk -F'\t' '\$1 != \"busybox\"' case.doc/$carried/COMPONENTS.tsv > x && mv x case.doc/$carried/COMPONENTS.tsv" "lists no component of /boot/installer"
expect fail folder-escapes "sed 's#\tprevious/$l1/$i1/$b1\$#\t../x#' case.doc/BOOT-FILES.tsv > x && mv x case.doc/BOOT-FILES.tsv" "malformed BOOT-FILES.tsv row"
expect fail index-header-only "head -n 1 case.doc/BOOT-FILES.tsv > x && mv x case.doc/BOOT-FILES.tsv" "lists no boot file"
expect fail index-missing "rm case.doc/BOOT-FILES.tsv" "has no BOOT-FILES.tsv"
expect fail components-empty "head -n 1 case.doc/$carried/COMPONENTS.tsv > x && mv x case.doc/$carried/COMPONENTS.tsv" "lists no component"
[ "$(sha "$work/second/ipxe.efi")" != "$l1" ] || fail "the fixture's generations share a loader"
echo "OK: check-boot-notices passes $case_n cases"
