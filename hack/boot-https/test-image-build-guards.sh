#!/usr/bin/env bash
# Self-tests for the HTTPS boot image build guards. They build nothing: the
# Dockerfile checks read it, and compare-image-builds runs on synthetic trees.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
dockerfile="$here/../../build/boot-https.Dockerfile"
compare="$here/compare-image-builds"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

stage=$(grep -E '^FROM .* AS loader-build$' "$dockerfile")
[[ $stage == 'FROM --platform=linux/amd64 docker.io/library/debian:'*'@sha256:'*' AS loader-build' ]] || fail "the loader stage is not pinned to linux/amd64 by digest: $stage"
if grep -nE 'CROSS=|x86-64-linux-gnu|x86_64-linux-gnu-' "$dockerfile"; then fail "the loader build names a cross toolchain"; fi
grep -q '^ && test "$(dpkg --print-architecture)" = amd64 \\$' "$dockerfile" || fail "the loader stage does not check its own architecture"
grep -q 'TRUST=/work/root.pem CERT=/work/root.pem' "$dockerfile" || fail "the loader must embed the root it trusts, or a server sending only its leaf cannot be verified"

pe() {
  local file=$1 machine=$2
  { printf 'MZ'; head -c 58 /dev/zero; printf '\100\000\000\000'; printf 'PE\000\000'; printf '%b' "$machine"; head -c 64 /dev/zero; } > "$file"
}
elf() {
  local file=$1 machine=$2
  { printf '\177ELF'; head -c 14 /dev/zero; printf '%b' "$machine"; head -c 64 /dev/zero; } > "$file"
}
tree() {
  local out=$1
  for n in 1 2; do
    echo "sha256:$(printf '%064d' 7)" > "$out/image-$n.digest"
    for platform in linux_amd64 linux_arm64; do
      dir="$out/fs-$n/$platform"
      mkdir -p "$dir/boot" "$dir/usr/local/bin"
      pe "$dir/boot/ipxe.efi" '\144\206'
      printf 'x86_64-linux-gnu\ngcc=4:12.2.0-3\n' > "$dir/boot/TOOLCHAIN"
      (cd "$dir/boot" && shasum -a 256 ipxe.efi TOOLCHAIN > SHA256SUMS)
      case $platform in
        linux_amd64) elf "$dir/usr/local/bin/fleet-boot-https" '\076\000' ;;
        linux_arm64) elf "$dir/usr/local/bin/fleet-boot-https" '\267\000' ;;
      esac
    done
    printf '%s  ./linux_amd64/boot/initrd\n' "$(printf '%064d' 5)" > "$out/fs-$n.files"
  done
}
case_n=0
expect() {
  local want=$1 name=$2 mutate=$3
  local out="$work/$name"
  mkdir -p "$out"
  tree "$out"
  (cd "$out" && eval "$mutate")
  if "$compare" "$out" >/dev/null 2>&1; then got=pass; else got=fail; fi
  [ "$got" = "$want" ] || fail "$name: want $want, got $got"
  case_n=$((case_n + 1))
}
resum() { echo "(cd fs-$1/$2/boot && shasum -a 256 ipxe.efi TOOLCHAIN > SHA256SUMS)"; }
expect pass identical ':'
expect fail image-digest-differs "echo sha256:$(printf '%064d' 8) > image-2.digest"
expect fail image-digest-missing 'rm image-1.digest'
expect fail image-digest-empty ': > image-2.digest'
expect fail no-platform-trees 'rm -rf fs-1 fs-2'
expect fail boot-file-differs "printf '%s  ./linux_amd64/boot/initrd\\n' $(printf '%064d' 6) > fs-2.files"
expect fail boot-file-extra "echo '$(printf '%064d' 6)  ./linux_arm64/boot/extra' >> fs-1.files"
expect fail file-digests-missing 'rm fs-2.files'
expect fail file-digests-empty ': > fs-1.files'
expect fail arm64-tree-missing 'rm -rf fs-2/linux_arm64'
expect fail loader-differs-across-platforms "printf x >> fs-1/linux_arm64/boot/ipxe.efi; $(resum 1 linux_arm64)"
expect fail loader-differs-across-builds "printf x >> fs-2/linux_amd64/boot/ipxe.efi; printf x >> fs-2/linux_arm64/boot/ipxe.efi; $(resum 2 linux_amd64); $(resum 2 linux_arm64)"
expect fail loader-not-in-sums 'printf x >> fs-1/linux_amd64/boot/ipxe.efi'
expect fail arm64-loader "for d in fs-*/*/boot; do printf 'MZ' > \$d/ipxe.efi; head -c 58 /dev/zero >> \$d/ipxe.efi; printf '\100\000\000\000PE\000\000\144\252' >> \$d/ipxe.efi; (cd \$d && shasum -a 256 ipxe.efi TOOLCHAIN > SHA256SUMS); done"
expect fail cross-toolchain "for d in fs-*/*/boot; do printf 'aarch64-linux-gnu\n' > \$d/TOOLCHAIN; (cd \$d && shasum -a 256 ipxe.efi TOOLCHAIN > SHA256SUMS); done"
expect fail server-wrong-arch "cp fs-1/linux_amd64/usr/local/bin/fleet-boot-https fs-1/linux_arm64/usr/local/bin/fleet-boot-https"
expect fail server-missing 'rm fs-2/linux_amd64/usr/local/bin/fleet-boot-https'

out="$work/expect"
mkdir -p "$out"
tree "$out"
loader=$(shasum -a 256 "$out/fs-1/linux_amd64/boot/ipxe.efi" | cut -d' ' -f1)
EXPECT_LOADER="sha256:$loader" "$compare" "$out" >/dev/null || fail "expected loader refused"
if EXPECT_LOADER="sha256:$(printf '%064d' 9)" "$compare" "$out" >/dev/null 2>&1; then fail "a different expected loader was accepted"; fi
case_n=$((case_n + 2))

for bad in 0 3 "1 2 3" x; do
  if msg=$("$here/check-image-build" "$work/none.pem" 203.0.113.10 "$work/build-guard" "$bad" 2>&1); then fail "BUILD $bad was accepted"; fi
  grep -q "BUILD is 1 or 2" <<<"$msg" || fail "BUILD $bad was refused for another reason: $msg"
  case_n=$((case_n + 1))
done

"$here/fixture-root" "$work/fixture.pem" >/dev/null
[ "$("$here/root-present" "$work/fixture.pem")" = present=true ] || fail "the fixture root is not a public root"
openssl x509 -in "$work/fixture.pem" -noout -subject | grep -q 'not a boot root' || fail "the fixture root does not name itself a fixture"
if grep -rl 'PRIVATE KEY' "$work"; then fail "a key was left behind"; fi
case_n=$((case_n + 1))
echo "OK: the loader stage is pinned to native linux/amd64 and compare-image-builds passes $case_n cases"
