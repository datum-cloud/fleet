#!/usr/bin/env bash
# Self-tests for carry-generations and previous-image, and for how the image
# build and the publish workflow use them. They build nothing and reach no
# registry: the boot trees are synthetic and a stand-in docker answers.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
repo=$(cd "$here/../.." && pwd)
carry="$here/carry-generations"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }
sha() { shasum -a 256 "$1" | cut -d' ' -f1; }
case_n=0

# own DIR N [ROOT] writes a boot tree whose own generation is made of N.
own() {
  local boot=$1 n=$2 root=${3:-root}
  mkdir -p "$boot/installer" "$boot/burnin"
  printf 'loader %s' "$n" > "$boot/ipxe.efi"
  printf '%s' "$root" > "$boot/root.pem"
  printf 'kernel %s' "$n" > "$boot/installer/vmlinuz"; printf 'installer %s' "$n" > "$boot/installer/installer.cpio.gz"
  (cd "$boot/installer" && shasum -a 256 installer.cpio.gz vmlinuz > SHA256SUMS)
  printf 'kernel %s' "$n" > "$boot/burnin/vmlinuz"; printf 'burnin %s' "$n" > "$boot/burnin/burnin.cpio.gz"
  (cd "$boot/burnin" && shasum -a 256 burnin.cpio.gz vmlinuz > SHA256SUMS)
}
# line DIR prints the GENERATIONS line of the generation DIR holds as its own.
line() { echo "sha256:$(sha "$1/ipxe.efi") sha256:$(sha "$1/installer/SHA256SUMS") sha256:$(sha "$1/burnin/SHA256SUMS")"; }
# listed DIR prints the generations DIR lists, without the scope.
listed() { tail -n +2 "$1/GENERATIONS"; }
# snapshot DIR prints every file of the image's own generation with its hash.
snapshot() { (cd "$1" && find . -path ./previous -prune -o -type f ! -name GENERATIONS -print | sort | xargs shasum -a 256); }
# publish N PREVIOUS [LIMIT [ADDRESS [ROOT]]] builds image N on PREVIOUS.
publish() {
  own "$work/image-$1" "$1" "${5:-root}"
  "$carry" "$2" "$work/image-$1" "${4:-203.0.113.10}" "${3:-3}" >/dev/null 2>"$work/stderr"
}
refuses() {
  local name=$1 says=$2 out
  shift 2
  if out=$("$@" 2>&1); then fail "$name: accepted: $out"; fi
  [[ $out == *"$says"* ]] || fail "$name: refused for another reason: $out"
  case_n=$((case_n + 1))
}

# A first build has no previous image: it lists its own generation only.
publish 1 "$work/absent"
[ "$(listed "$work/image-1")" = "$(line "$work/image-1")" ] || fail "a first build lists: $(listed "$work/image-1")"
[ -d "$work/image-1/previous" ] && [ -z "$(ls "$work/image-1/previous")" ] || fail "a first build carried files"
grep -q 'carried nothing' "$work/stderr" || fail "a first build did not say it carried nothing"
[ "$(head -n 1 "$work/image-1/GENERATIONS")" = "scope $(sha "$work/image-1/root.pem") 203.0.113.10" ] || fail "the scope is not the root and the address"
case_n=$((case_n + 1))

# An image from before generations has its files and no GENERATIONS.
own "$work/old-layout" 0
publish 9 "$work/old-layout"
[ "$(listed "$work/image-9")" = "$(line "$work/image-9")" ] && [ -z "$(ls "$work/image-9/previous")" ] || fail "an image from before generations was carried"
case_n=$((case_n + 1))

# The second build carries the first, byte for byte, under its digests.
own "$work/plain-2" 2
before=$(snapshot "$work/plain-2")
publish 2 "$work/image-1"
[ "$(listed "$work/image-2")" = "$(line "$work/image-2")
$(line "$work/image-1")" ] || fail "the second build lists: $(listed "$work/image-2")"
read -r l i b <<< "$(line "$work/image-1" | sed 's/sha256://g')"
cmp -s "$work/image-2/previous/loader/$l/ipxe.efi" "$work/image-1/ipxe.efi" || fail "the carried loader differs"
for file in vmlinuz installer.cpio.gz SHA256SUMS; do cmp -s "$work/image-2/previous/installer/$i/$file" "$work/image-1/installer/$file" || fail "the carried installer $file differs"; done
for file in vmlinuz burnin.cpio.gz SHA256SUMS; do cmp -s "$work/image-2/previous/burnin/$b/$file" "$work/image-1/burnin/$file" || fail "the carried burn-in $file differs"; done
# What is carried does not change the image's own generation.
[ "$(snapshot "$work/image-2")" = "$before" ] || fail "carrying changed the image's own files"
case_n=$((case_n + 2))

# The third keeps three; the fourth drops the oldest and its files.
publish 3 "$work/image-2"
publish 4 "$work/image-3"
[ "$(listed "$work/image-4")" = "$(line "$work/image-4")
$(line "$work/image-3")
$(line "$work/image-2")" ] || fail "the fourth build lists: $(listed "$work/image-4")"
[ ! -e "$work/image-4/previous/loader/$l" ] && [ ! -e "$work/image-4/previous/installer/$i" ] && [ ! -e "$work/image-4/previous/burnin/$b" ] || fail "the generation past the limit was kept"
[ "$(ls "$work/image-4/previous/installer" | wc -l | tr -d ' ')" = 2 ] || fail "the fourth build holds $(ls "$work/image-4/previous/installer" | wc -l) earlier installers, want 2"
# The limit is a setting: 1 keeps the image's own generation only, 2 one more.
publish 5 "$work/image-4" 1
[ "$(listed "$work/image-5")" = "$(line "$work/image-5")" ] && [ -z "$(ls "$work/image-5/previous")" ] || fail "a limit of 1 carried a generation"
publish 5 "$work/image-4" 2
[ "$(listed "$work/image-5" | wc -l | tr -d ' ')" = 2 ] || fail "a limit of 2 kept $(listed "$work/image-5" | wc -l)"
case_n=$((case_n + 3))

# A publish that changes no boot file adds no generation and loses none.
cp -R "$work/image-4" "$work/published-4"
publish 4 "$work/published-4"
[ "$(listed "$work/image-4")" = "$(line "$work/image-4")
$(line "$work/image-3")
$(line "$work/image-2")" ] || fail "a rebuild of the same generation lists: $(listed "$work/image-4")"
[ "$(ls "$work/image-4/previous/installer" | wc -l | tr -d ' ')" = 2 ] || fail "a rebuild of the same generation lost an earlier installer"
# A file two generations share is stored once: only the installer changed.
own "$work/image-6" 4
printf 'installer 6' > "$work/image-6/installer/installer.cpio.gz"
(cd "$work/image-6/installer" && shasum -a 256 installer.cpio.gz vmlinuz > SHA256SUMS)
"$carry" "$work/image-4" "$work/image-6" 203.0.113.10 3 >/dev/null 2>&1
[ "$(listed "$work/image-6" | sed -n 2p)" = "$(line "$work/image-4")" ] || fail "the generation before an installer change is not listed"
[ ! -e "$work/image-6/previous/loader/$(sha "$work/image-4/ipxe.efi")" ] || fail "the loader both generations share was stored twice"
[ -d "$work/image-6/previous/installer/$(sha "$work/image-4/installer/SHA256SUMS")" ] || fail "the earlier installer was not carried"
case_n=$((case_n + 2))

# Another boot address or another root carries nothing: the earlier loaders
# call or trust another endpoint.
publish 7 "$work/image-4" 3 198.51.100.10
[ "$(listed "$work/image-7")" = "$(line "$work/image-7")" ] && grep -q 'another root or boot address' "$work/stderr" || fail "generations built for another address were carried"
publish 7 "$work/image-4" 3 203.0.113.10 other-root
[ "$(listed "$work/image-7")" = "$(line "$work/image-7")" ] && grep -q 'another root or boot address' "$work/stderr" || fail "generations built for another root were carried"
case_n=$((case_n + 2))

# A carried file that does not have the digest it is named by stops the
# build, whether or not its generation would be kept.
tampered() { rm -rf "$work/tampered" "$work/next"; cp -R "$work/image-4" "$work/tampered"; own "$work/next" 8; }
read -r l3 i3 b3 <<< "$(line "$work/image-3" | sed 's/sha256://g')"
read -r _ i2 b2 <<< "$(line "$work/image-2" | sed 's/sha256://g')"
tampered; printf x >> "$work/tampered/previous/loader/$l3/ipxe.efi"
refuses "a changed earlier loader" "has the digest" "$carry" "$work/tampered" "$work/next" 203.0.113.10 3
tampered; printf x >> "$work/tampered/previous/installer/$i3/vmlinuz"
refuses "a changed earlier kernel" "does not match its SHA256SUMS" "$carry" "$work/tampered" "$work/next" 203.0.113.10 3
tampered; printf x >> "$work/tampered/previous/burnin/$b3/burnin.cpio.gz"
refuses "a changed earlier burn-in initrd" "does not match its SHA256SUMS" "$carry" "$work/tampered" "$work/next" 203.0.113.10 3
tampered; (cd "$work/tampered/previous/installer/$i3" && printf 'other' > installer.cpio.gz && shasum -a 256 installer.cpio.gz vmlinuz > SHA256SUMS)
refuses "an earlier installer under another digest's name" "has the digest" "$carry" "$work/tampered" "$work/next" 203.0.113.10 3
tampered; printf x >> "$work/tampered/previous/installer/$i2/installer.cpio.gz"
refuses "a changed file of the generation the limit drops" "does not match its SHA256SUMS" "$carry" "$work/tampered" "$work/next" 203.0.113.10 2
tampered; (cd "$work/tampered/previous/installer/$i3" && printf 'other' > installer.cpio.gz && shasum -a 256 installer.cpio.gz vmlinuz > SHA256SUMS)
refuses "an installer of the generation the limit drops under another digest's name" "has the digest" "$carry" "$work/tampered" "$work/next" 203.0.113.10 2
tampered; rm -r "$work/tampered/previous/burnin/$b2"
refuses "a listed generation that is not held" "does not hold it" "$carry" "$work/tampered" "$work/next" 203.0.113.10 3
tampered; printf x >> "$work/tampered/installer/vmlinuz"
refuses "a changed file of the previous image's own generation" "does not match its SHA256SUMS" "$carry" "$work/tampered" "$work/next" 203.0.113.10 3
tampered; sed -i.bak '2d' "$work/tampered/GENERATIONS"
refuses "an index that does not list the previous image's own generation" "does not list the generation it serves" "$carry" "$work/tampered" "$work/next" 203.0.113.10 3
tampered; echo "sha256:short sha256:$i2 sha256:$b2" >> "$work/tampered/GENERATIONS"
refuses "a malformed index line" "is malformed" "$carry" "$work/tampered" "$work/next" 203.0.113.10 3
tampered; sed -i.bak '1s/.*/generations/' "$work/tampered/GENERATIONS"
refuses "an index without its scope" "does not start with its scope" "$carry" "$work/tampered" "$work/next" 203.0.113.10 3
tampered; sed -i.bak '2,$d' "$work/tampered/GENERATIONS"
refuses "an index that lists nothing" "lists no generation" "$carry" "$work/tampered" "$work/next" 203.0.113.10 3
# A refused build leaves the new image's own generation to check again.
tampered
refuses "a limit of zero" "LIMIT must be" "$carry" "$work/tampered" "$work/next" 203.0.113.10 0
refuses "a limit that is no number" "LIMIT must be" "$carry" "$work/tampered" "$work/next" 203.0.113.10 many
refuses "no address" "ADDRESS must be" "$carry" "$work/tampered" "$work/next" boot.example 3
printf x >> "$work/next/burnin/vmlinuz"
refuses "a new image whose own files do not match" "does not match its SHA256SUMS" "$carry" "$work/tampered" "$work/next" 203.0.113.10 3

# previous-image: which image a publish line carries from.
mkdir -p "$work/bin" "$work/git"
index="sha256:$(printf '%064d' 5)"
cat > "$work/bin/docker" <<STUB
#!/usr/bin/env bash
[ "\$1 \$2 \$3" = "buildx imagetools inspect" ] || { echo "unexpected docker \$*" >&2; exit 1; }
echo "\$4" >> "$work/asked"
case "\${FAKE_REGISTRY-ok}" in
  ok) echo "$index" ;;
  missing) echo "ERROR: \$4: not found" >&2; exit 1 ;;
  down) echo "ERROR: failed to do request: dial tcp: i/o timeout" >&2; exit 1 ;;
  odd) echo latest ;;
esac
STUB
chmod +x "$work/bin/docker"
git -C "$work/git" init -q
commit() { git -C "$work/git" -c user.name=t -c user.email=t@example.test -c commit.gpgsign=false commit -q --allow-empty -m "$1"; }
# v1.0.0 and v1.1.0 are from before boot images carried generations; v1.2.0
# and later carry them.
commit one; git -C "$work/git" tag v1.0.0
commit two; git -C "$work/git" tag v1.1.0
mkdir -p "$work/git/hack/boot-https"; : > "$work/git/hack/boot-https/carry-generations"; git -C "$work/git" add hack
commit three; git -C "$work/git" tag v1.2.0
commit four; git -C "$work/git" tag v1.3.0
previous() { (cd "$work/git" && PATH="$work/bin:$PATH" "$here/previous-image" example.test/boot "$@"); }
: > "$work/asked"
[ "$(previous refs/heads/main)" = "previous=example.test/boot@$index" ] || fail "main carries from: $(previous refs/heads/main)"
[ "$(tail -n 1 "$work/asked")" = example.test/boot:v0.0.0-main ] || fail "main asked for $(tail -n 1 "$work/asked")"
[ "$(previous refs/tags/v1.2.0)" = "previous=example.test/boot@$index" ] || fail "a release carries from: $(previous refs/tags/v1.2.0)"
[ "$(tail -n 1 "$work/asked")" = example.test/boot:v1.1.0 ] || fail "v1.2.0 asked for $(tail -n 1 "$work/asked"), want the release before it"
: > "$work/asked"
[ "$(previous refs/tags/v1.0.0 2>/dev/null)" = previous=scratch ] && [ ! -s "$work/asked" ] || fail "the first release did not start from nothing"
# A release after one from before generations starts from nothing, with or
# without an image of that release. So does the first publish from main.
[ "$(FAKE_REGISTRY=missing previous refs/tags/v1.2.0 2>/dev/null)" = previous=scratch ] || fail "the first release that carries generations did not start from nothing"
[ "$(FAKE_REGISTRY=missing previous refs/heads/main 2>/dev/null)" = previous=scratch ] || fail "the first publish from main did not start from nothing"
case_n=$((case_n + 5))
# A release whose earlier release carried generations and has no image is
# not a first build: it fails, and prints no output a build could use.
refuses "a release whose earlier release has no image" "Publish v1.2.0 first" env FAKE_REGISTRY=missing PATH="$work/bin:$PATH" bash -c "cd '$work/git' && '$here/previous-image' example.test/boot refs/tags/v1.3.0"
if out=$(FAKE_REGISTRY=missing previous refs/tags/v1.3.0 2>/dev/null) || [ -n "$out" ]; then fail "a release whose earlier release has no image printed outputs: $out"; fi
[ "$(previous refs/tags/v1.3.0)" = "previous=example.test/boot@$index" ] && [ "$(tail -n 1 "$work/asked")" = example.test/boot:v1.2.0 ] || fail "v1.3.0 does not carry from v1.2.0"
refuses "a registry that cannot be reached" "could not be resolved" env FAKE_REGISTRY=down PATH="$work/bin:$PATH" bash -c "cd '$work/git' && '$here/previous-image' example.test/boot refs/heads/main"
if out=$(FAKE_REGISTRY=down previous refs/heads/main 2>/dev/null) || [ -n "$out" ]; then fail "an unreachable registry printed outputs: $out"; fi
refuses "a tag that resolves to no digest" "did not resolve to a digest" env FAKE_REGISTRY=odd PATH="$work/bin:$PATH" bash -c "cd '$work/git' && '$here/previous-image' example.test/boot refs/heads/main"
refuses "a working branch" "publishes nothing" env PATH="$work/bin:$PATH" "$here/previous-image" example.test/boot refs/heads/feature

# The image build runs the carry over what the previous image holds, and
# only the publish workflow names a previous image.
dockerfile="$repo/build/boot-https.Dockerfile"
workflow="$repo/.github/workflows/publish.yml"
grep -q '^ARG PREVIOUS_IMAGE=scratch$' "$dockerfile" || fail "a build that names no previous image must carry nothing"
grep -q '^FROM --platform=linux/amd64 ${PREVIOUS_IMAGE} AS previous$' "$dockerfile" || fail "the previous image is not read for one platform, so platforms could carry different files"
grep -q '^ARG BOOT_GENERATIONS=3$' "$dockerfile" || fail "an image holds three generations unless a build says otherwise"
grep -q '^RUN --mount=type=bind,from=previous,source=/,target=/previous \\$' "$dockerfile" || fail "the carry does not read the previous image"
grep -q '^    carry-generations /previous/boot /boot "$BOOT_ADDRESS" "$BOOT_GENERATIONS" \\$' "$dockerfile" || fail "the image build does not run carry-generations"
grep -q '^COPY --from=generations /boot/ /boot/$' "$dockerfile" || fail "the image does not ship what carry-generations wrote"
if grep -nE '^COPY --from=(loader|installer|burnin)-build .* /boot' "$dockerfile" | grep -v -A0 -E ':(COPY --from=loader-build /out/ /boot/|COPY --from=installer-build /out/ /boot/installer/|COPY --from=burnin-build /out/ /boot/burnin/)$'; then fail "a stage copies boot files past the carry"; fi
for stage in loader-build installer-go installer-root installer-build burnin-go burnin-root burnin-build; do
  body=$(awk -v stage="$stage" '/^FROM /{ on = ($NF == stage) } on' "$dockerfile")
  [ -n "$body" ] || fail "the $stage stage was not found"
  if grep -qE 'previous|PREVIOUS_IMAGE|BOOT_GENERATIONS' <<< "$body"; then fail "the $stage stage reads what is carried, so this build's own digests could depend on it"; fi
done
grep -q '!hack/boot-https/carry-generations' "$repo/build/boot-https.Dockerfile.dockerignore" || fail "the build context leaves carry-generations out"
grep -q './hack/boot-https/previous-image ghcr.io/datum-cloud/fleet-boot-https "\$GITHUB_REF" >> "\$GITHUB_OUTPUT"$' "$workflow" || fail "the publish workflow does not take the previous image from previous-image"
grep -q '^        PREVIOUS_IMAGE=\${{ needs.boot-https-root.outputs.previous }}$' "$workflow" || fail "the boot image is not built on the previous image"
[ "$(grep -c 'PREVIOUS_IMAGE=' "$workflow")" = 1 ] || fail "the publish workflow names a previous image of its own"
# Two publish runs of one line never overlap: the second must read what the
# first published, or it would carry the generations of an older image. The
# group is the line, not the ref: every release tag is a ref of its own.
grep -A3 '^concurrency:$' "$workflow" | grep -qF "  group: publish-\${{ startsWith(github.ref, 'refs/tags/') && 'releases' || 'main' }}" || fail "publish runs of one line are not serialized: the group must be one for main and one for every release"
if grep -A3 '^concurrency:$' "$workflow" | grep -q 'group:.*github\.ref }}'; then fail "the publish group is keyed on the ref, so two releases could publish at once"; fi
grep -A3 '^concurrency:$' "$workflow" | grep -q '^  cancel-in-progress: false$' || fail "a publish run in progress could be cancelled"
for other in "$repo/.github/workflows/ci.yml" "$repo/.github/workflows/image-build.yml" "$here/check-image-build" "$here/build-loader"; do
  if grep -q 'PREVIOUS_IMAGE' "$other"; then fail "$other names a previous image: only a publish carries generations forward"; fi
done
echo "PASS carry-generations: $case_n cases; the image build carries earlier generations checked against their digests, and only a publish names a previous image"
