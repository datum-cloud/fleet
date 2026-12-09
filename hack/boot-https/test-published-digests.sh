#!/usr/bin/env bash
# Self-tests for published-digests and for the chain from it to the site
# binary. They reach no registry: a stand-in docker serves synthetic images.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
root=$(cd "$here/../.." && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }
sha() { shasum -a 256 "$1" | cut -d' ' -f1; }

# image NAME writes one platform's /boot tree.
image() {
  local boot="$work/images/$1/boot"
  mkdir -p "$boot/installer" "$boot/burnin"
  printf 'loader' > "$boot/ipxe.efi"
  (cd "$boot" && shasum -a 256 ipxe.efi > SHA256SUMS)
  printf 'kernel' > "$boot/installer/vmlinuz"; printf 'installer' > "$boot/installer/installer.cpio.gz"
  (cd "$boot/installer" && shasum -a 256 installer.cpio.gz vmlinuz > SHA256SUMS)
  printf 'kernel' > "$boot/burnin/vmlinuz"; printf 'burnin' > "$boot/burnin/burnin.cpio.gz"
  (cd "$boot/burnin" && shasum -a 256 burnin.cpio.gz vmlinuz > SHA256SUMS)
}
image amd64; image arm64
index="sha256:$(printf '%064d' 5)"

# The stand-in resolves one tag to $index, refuses a pull or create by tag,
# and copies the platform's tree out.
mkdir -p "$work/bin"
cat > "$work/bin/docker" <<STUB
#!/usr/bin/env bash
set -euo pipefail
case "\$1" in
  buildx) [ "\$4" = example.test/boot:v1 ] || { echo "unknown tag \$4" >&2; exit 1; }; echo "\${FAKE_INDEX-$index}" ;;
  pull) [ "\${*: -1}" = "example.test/boot@$index" ] || { echo "pulled by tag: \$*" >&2; exit 1; } ;;
  create) [ "\$4" = "example.test/boot@$index" ] || { echo "created by tag: \$*" >&2; exit 1; }; echo "\${3#linux/}" ;;
  cp) cp -R "$work/images/\${2%%:*}/boot" "\$3" ;;
  rm) ;;
  *) echo "unexpected docker \$*" >&2; exit 1 ;;
esac
STUB
chmod +x "$work/bin/docker"
run() { PATH="$work/bin:$PATH" "$here/published-digests" "$@"; }

want="image_tag=v1@$index
loader_digest=sha256:$(sha "$work/images/amd64/boot/ipxe.efi")
installer_digest=sha256:$(sha "$work/images/amd64/boot/installer/SHA256SUMS")
burnin_digest=sha256:$(sha "$work/images/amd64/boot/burnin/SHA256SUMS")"
got=$(run example.test/boot v1)
[ "$got" = "$want" ] || fail "published-digests printed: $got"

# No boot image published: four empty values, so the workflow's outputs exist.
got=$(run example.test/boot "" 2>/dev/null)
[ "$got" = "$(printf 'image_tag=\nloader_digest=\ninstaller_digest=\nburnin_digest=')" ] || fail "an unpublished image printed: $got"
got=$(BOOT_IMAGE_REQUIRED=false run example.test/boot "" 2>/dev/null)
[ "$got" = "$(printf 'image_tag=\nloader_digest=\ninstaller_digest=\nburnin_digest=')" ] || fail "an image that was not required printed: $got"

refuses() {
  local name=$1 says=$2
  shift 2
  if out=$("$@" 2>&1); then fail "$name: accepted: $out"; fi
  [[ $out == *"$says"* ]] || fail "$name: refused for another reason: $out"
}
# A run that had to publish a boot image and has none fails, and prints no
# outputs a later job could read as empty digests.
refuses "a required image with no tag" "had to publish a boot image" env BOOT_IMAGE_REQUIRED=true PATH="$work/bin:$PATH" "$here/published-digests" example.test/boot ""
if out=$(BOOT_IMAGE_REQUIRED=true run example.test/boot "" 2>/dev/null) || [ -n "$out" ]; then fail "a required image with no tag printed outputs: $out"; fi
got=$(BOOT_IMAGE_REQUIRED=true run example.test/boot v1)
[ "$got" = "$want" ] || fail "a required image printed: $got"
grep -q "BOOT_IMAGE_REQUIRED: \${{ github.event_name == 'push' && startsWith(github.ref, 'refs/heads/') && needs.boot-https-root.outputs.present == 'true' }}" "$root/.github/workflows/publish.yml" || fail "the publish workflow does not require a boot image on a branch push with the root committed"
grep -q "needs.boot-https-root.result == 'success'" "$root/.github/workflows/publish.yml" || fail "the digests job does not require the root check"
refuses "an unknown tag" "unknown tag" run example.test/boot v2
refuses "a tag that resolves to no digest" "did not resolve to a digest" env FAKE_INDEX=latest PATH="$work/bin:$PATH" "$here/published-digests" example.test/boot v1
printf 'other' > "$work/images/arm64/boot/burnin/burnin.cpio.gz"
refuses "a changed file" "does not match its SHA256SUMS" run example.test/boot v1
(cd "$work/images/arm64/boot/burnin" && shasum -a 256 burnin.cpio.gz vmlinuz > SHA256SUMS)
refuses "platforms that differ" "platforms carry different boot files" run example.test/boot v1
image arm64
printf 'other' > "$work/images/arm64/boot/ipxe.efi"
refuses "a changed loader" "loader" run example.test/boot v1
image arm64
(cd "$work/images/arm64/boot/installer" && printf 'x' > extra && shasum -a 256 installer.cpio.gz vmlinuz extra > SHA256SUMS)
refuses "an extra installer file" "must list exactly" run example.test/boot v1
image arm64
rm -r "$work/images/amd64/boot/burnin"
refuses "no burn-in image" "SHA256SUMS is missing" run example.test/boot v1
image amd64

# The names the workflow passes are the names the site image's Dockerfile
# takes, and its link flags set the variables the site reads.
dockerfile="$root/build/site-runtime.Dockerfile"
workflow="$root/.github/workflows/publish.yml"
for pair in HTTPS_BOOT_LOADER_DIGEST:loader_digest:loader HTTPS_BOOT_INSTALLER_DIGEST:installer_digest:installer HTTPS_BOOT_BURNIN_DIGEST:burnin_digest:burnin; do
  IFS=: read -r arg output label <<< "$pair"
  grep -q "^ARG $arg=\"\"\$" "$dockerfile" || fail "the site image takes no $arg"
  grep -q "net.datum.fleet.https-boot.$label-digest=\"\${$arg}\"" "$dockerfile" || fail "the site image does not label itself with $arg"
  grep -q "$arg=\${{ needs.boot-https-digests.outputs.$output }}" "$workflow" || fail "the publish workflow does not pass $output as $arg"
done
# The burn-in digest is a label only: a site takes it from each plan.
for pair in HTTPS_BOOT_LOADER_DIGEST:buildLoaderDigest HTTPS_BOOT_INSTALLER_DIGEST:buildInstallerDigest; do
  IFS=: read -r arg variable <<< "$pair"
  grep -q -- "-X go.datum.net/fleet/internal/httpsboot.$variable=\${$arg}" "$dockerfile" || fail "the site image does not link $arg into $variable"
  grep -q "^var .*\b$variable\b" "$root/internal/httpsboot/build.go" || fail "internal/httpsboot has no $variable"
done
flags=$(sed -n 's/.*-ldflags="\([^"]*\)".*/\1/p' "$dockerfile")
[ -n "$flags" ] || fail "the site image's link flags were not found"
HTTPS_BOOT_LOADER_DIGEST="sha256:$(printf '%064d' 1)"
HTTPS_BOOT_INSTALLER_DIGEST="sha256:$(printf '%064d' 2)"
export HTTPS_BOOT_LOADER_DIGEST HTTPS_BOOT_INSTALLER_DIGEST
flags=$(eval "printf '%s' \"$flags\"")
(cd "$root" && FLEET_TEST_LOADER_DIGEST=$HTTPS_BOOT_LOADER_DIGEST FLEET_TEST_INSTALLER_DIGEST=$HTTPS_BOOT_INSTALLER_DIGEST \
  go test -count=1 -run '^TestBuildCarriesTheLinkedDigests$' -ldflags="$flags" ./internal/httpsboot >/dev/null) || fail "the Dockerfile's link flags do not reach the site binary"
echo "PASS published-digests: digests read by image digest, checked against SHA256SUMS on every platform, and linked into the site binary"
