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
  printf 'scope %064d 203.0.113.10\nsha256:%s sha256:%s sha256:%s\n' 0 "$(sha "$boot/ipxe.efi")" "$(sha "$boot/installer/SHA256SUMS")" "$(sha "$boot/burnin/SHA256SUMS")" > "$boot/GENERATIONS"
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
image_digest=$index
loader_digest=sha256:$(sha "$work/images/amd64/boot/ipxe.efi")
installer_digest=sha256:$(sha "$work/images/amd64/boot/installer/SHA256SUMS")
burnin_digest=sha256:$(sha "$work/images/amd64/boot/burnin/SHA256SUMS")"
got=$(run example.test/boot v1)
[ "$got" = "$want" ] || fail "published-digests printed: $got"

refuses() {
  local name=$1 says=$2
  shift 2
  if out=$("$@" 2>&1); then fail "$name: accepted: $out"; fi
  [[ $out == *"$says"* ]] || fail "$name: refused for another reason: $out"
}
# A run with no boot image tag fails, and prints no outputs a later job
# could read as empty digests.
refuses "no tag" "has no boot image tag" run example.test/boot ""
if out=$(run example.test/boot "" 2>/dev/null) || [ -n "$out" ]; then fail "no tag printed outputs: $out"; fi
refuses "an unknown tag" "unknown tag" run example.test/boot v2
refuses "a tag that resolves to no digest" "did not resolve to a digest" env FAKE_INDEX=latest PATH="$work/bin:$PATH" "$here/published-digests" example.test/boot v1
printf 'other' > "$work/images/arm64/boot/burnin/burnin.cpio.gz"
refuses "a changed file" "does not match its SHA256SUMS" run example.test/boot v1
(cd "$work/images/arm64/boot/burnin" && shasum -a 256 burnin.cpio.gz vmlinuz > SHA256SUMS)
printf 'scope %064d 203.0.113.10\nsha256:%s sha256:%s sha256:%s\n' 0 "$(sha "$work/images/arm64/boot/ipxe.efi")" "$(sha "$work/images/arm64/boot/installer/SHA256SUMS")" "$(sha "$work/images/arm64/boot/burnin/SHA256SUMS")" > "$work/images/arm64/boot/GENERATIONS"
refuses "platforms that differ" "platforms carry different boot files" run example.test/boot v1
image arm64
sed -i.bak '2s/sha256:./sha256:0/' "$work/images/arm64/boot/GENERATIONS"
refuses "an index that names other files" "does not list the boot files it serves" run example.test/boot v1
image arm64
rm "$work/images/arm64/boot/GENERATIONS"
refuses "an image without its index" "does not list the boot files it serves" run example.test/boot v1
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

mkdir -p "$work/build-bin"
cat > "$work/build-bin/docker" <<STUB
#!/usr/bin/env bash
set -euo pipefail
[ "\$1 \$2" = "buildx build" ] || { echo "unexpected docker \$*" >&2; exit 1; }
target="" dest="" platform="" root="" address=""
while [ "\$#" -gt 0 ]; do
  case "\$1" in
    --target) target=\$2; shift ;;
    --platform) platform=\$2; shift ;;
    --output) dest=\${2#type=local,dest=}; shift ;;
    --build-arg) case "\$2" in BOOT_ROOT=*) root=\${2#*=} ;; BOOT_ADDRESS=*) address=\${2#*=} ;; esac; shift ;;
  esac
  shift
done
[ "\$platform" = linux/amd64 ] || { echo "built for \$platform" >&2; exit 1; }
[ "\$root" = main ] && [ "\$address" = 203.0.113.10 ] || { echo "built with root '\$root' and address '\$address'" >&2; exit 1; }
[ "\$target" != "\${FAKE_BUILD_FAIL-}" ] || { echo "stage \$target failed" >&2; exit 1; }
mkdir -p "\$dest"
case "\$target" in
  loader) cp "$work/images/amd64/boot/ipxe.efi" "$work/images/amd64/boot/SHA256SUMS" "\$dest/" ;;
  installer|burnin) cp -R "$work/images/amd64/boot/\$target/." "\$dest/" ;;
  *) echo "unknown target \$target" >&2; exit 1 ;;
esac
STUB
chmod +x "$work/build-bin/docker"
built() { PATH="$work/build-bin:$PATH" "$here/built-digests" "$@"; }
gate() { "$here/expect-digests" "$@"; }

expected=$(sed -n '/^loader_digest=/,$p' <<< "$want")
got=$(built main 203.0.113.10 "$work/built")
[ "$got" = "$expected" ] || fail "built-digests printed: $got, not what published-digests derives from the same files: $expected"
refuses "a boot stage that does not build" "boot stages installer did not build" env FAKE_BUILD_FAIL=installer PATH="$work/build-bin:$PATH" "$here/built-digests" main 203.0.113.10 "$work/built"
if out=$(FAKE_BUILD_FAIL=burnin built main 203.0.113.10 "$work/built" 2>/dev/null) || [ -n "$out" ]; then fail "a failed build printed digests: $out"; fi
refuses "a build with the other line's address" "built with root" built main 198.51.100.10 "$work/built"

read -r loader installer burnin <<< "$(sed 's/^[a-z_]*=//' <<< "$expected" | tr '\n' ' ')"
got=$(run example.test/boot v1 | gate "$loader" "$installer" "$burnin")
[ "$got" = "$want" ] || fail "the gate passed on other outputs: $got"
other="sha256:$(printf '%064d' 9)"
refuses "a published loader the site does not expect" "serves loader_digest" env PATH="$work/bin:$PATH" bash -c "'$here/published-digests' example.test/boot v1 | '$here/expect-digests' '$other' '$installer' '$burnin'"
refuses "a published installer the site does not expect" "serves installer_digest" env PATH="$work/bin:$PATH" bash -c "'$here/published-digests' example.test/boot v1 | '$here/expect-digests' '$loader' '$other' '$burnin'"
refuses "a published burn-in image the site does not expect" "serves burnin_digest" env PATH="$work/bin:$PATH" bash -c "'$here/published-digests' example.test/boot v1 | '$here/expect-digests' '$loader' '$installer' '$other'"
if out=$(run example.test/boot v1 | gate "$loader" "$other" "$burnin" 2>/dev/null) || [ -n "$out" ]; then fail "a mismatch printed outputs a bundle could read: $out"; fi
refuses "no published digests" "gave 0 values for loader_digest" gate "$loader" "$installer" "$burnin" < /dev/null
refuses "a site image built without digests" "no valid installer_digest" gate "$loader" "" "$burnin" <<< "$want"
refuses "a repeated digest" "gave 2 values for burnin_digest" gate "$loader" "$installer" "$burnin" <<< "$want"$'\n'"burnin_digest=$burnin"
refuses "too few digests to expect" "usage" gate "$loader" "$installer" <<< "$want"

# The names the workflow passes are the names the site image's Dockerfile
# takes, and its link flags set the variables the site reads.
dockerfile="$root/build/site-runtime.Dockerfile"
workflow="$root/.github/workflows/publish.yml"
for pair in HTTPS_BOOT_LOADER_DIGEST:loader_digest:loader HTTPS_BOOT_INSTALLER_DIGEST:installer_digest:installer HTTPS_BOOT_BURNIN_DIGEST:burnin_digest:burnin; do
  IFS=: read -r arg output label <<< "$pair"
  grep -q "^ARG $arg=\"\"\$" "$dockerfile" || fail "the site image takes no $arg"
  grep -q "net.datum.fleet.https-boot.$label-digest=\"\${$arg}\"" "$dockerfile" || fail "the site image does not label itself with $arg"
  grep -q "$arg=\${{ needs.boot-https-files.outputs.$output }}" "$workflow" || fail "the publish workflow does not pass $output as $arg"
done
# The burn-in digest is a label only: a site takes it from each plan.
for pair in HTTPS_BOOT_LOADER_DIGEST:buildLoaderDigest HTTPS_BOOT_INSTALLER_DIGEST:buildInstallerDigest; do
  IFS=: read -r arg variable <<< "$pair"
  grep -q -- "-X go.datum.net/fleet/internal/httpsboot.$variable=\${$arg}" "$dockerfile" || fail "the site image does not link $arg into $variable"
  grep -q "^var .*\b$variable\b" "$root/internal/httpsboot/build.go" || fail "internal/httpsboot has no $variable"
done
job() { awk -v job="$1:" '/^  [a-z-]+:$/{ on = ($1 == job) } on' "$workflow"; }
grep -q '^    needs: boot-https-files$' <<< "$(job publish-site-runtime-image)" || fail "the site image does not start from the boot stages built alone"
grep -q '^    needs: \[boot-https-files, publish-boot-https-image\]$' <<< "$(job boot-https-digests)" || fail "the published boot image is not checked against the boot stages the site image started from"
grep -qF './hack/boot-https/published-digests ghcr.io/datum-cloud/fleet-boot-https "$BOOT_IMAGE_TAG" | ./hack/boot-https/expect-digests "$LOADER_DIGEST" "$INSTALLER_DIGEST" "$BURNIN_DIGEST" >> "$GITHUB_OUTPUT"' <<< "$(job boot-https-digests)" || fail "the published boot image's digests reach the bundle without the gate"
grep -q '^        shell: bash$' <<< "$(job boot-https-digests)" || fail "the gate runs without pipefail"
for pair in LOADER_DIGEST:loader_digest INSTALLER_DIGEST:installer_digest BURNIN_DIGEST:burnin_digest; do
  IFS=: read -r variable output <<< "$pair"
  grep -qF "$variable: \${{ needs.boot-https-files.outputs.$output }}" <<< "$(job boot-https-digests)" || fail "the gate does not expect the site image's $output"
done
for needed in boot-https-digests publish-site-runtime-image; do
  grep -q "^        $needed,$" <<< "$(job publish-kustomize-bundle)" || fail "the bundle could be published without $needed"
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
