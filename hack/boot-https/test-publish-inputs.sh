#!/usr/bin/env bash
# Self-tests for publish-inputs and for how the publish workflow uses it.
# The roots are throwaway certificates and the addresses are documentation
# addresses.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
repo=$(cd "$here/../.." && pwd)
workflow="$repo/.github/workflows/publish.yml"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

roots="$work/roots"
mkdir -p "$roots"
"$here/fixture-root" "$roots/main.pem" >/dev/null
"$here/fixture-root" "$roots/release.pem" >/dev/null
# run MAIN_ADDRESS RELEASE_ADDRESS REF [ROOTS_DIR]
run() {
  local main=$1 release=$2
  shift 2
  BOOT_HTTPS_ADDRESS=$main BOOT_HTTPS_RELEASE_ADDRESS=$release "$here/publish-inputs" "$@"
}
refuses() {
  local name=$1 says=$2
  shift 2
  if out=$(run "$@" 2>&1); then fail "$name: accepted: $out"; fi
  [[ $out == *"$says"* ]] || fail "$name: refused for another reason: $out"
  if out=$(run "$@" 2>/dev/null) || [ -n "$out" ]; then fail "$name: printed outputs: $out"; fi
}

got=$(run 203.0.113.10 198.51.100.10 refs/heads/main "$roots")
[ "$got" = "$(printf 'root=main\naddress=203.0.113.10')" ] || fail "main printed: $got"
got=$(run 203.0.113.10 198.51.100.10 refs/tags/v1.2.3 "$roots")
[ "$got" = "$(printf 'root=release\naddress=198.51.100.10')" ] || fail "a release tag printed: $got"
# Main publishes before the release line has an address or a root.
got=$(run 203.0.113.10 "" refs/heads/main "$roots")
[ "$got" = "$(printf 'root=main\naddress=203.0.113.10')" ] || fail "main without a release address printed: $got"
mkdir "$work/main-only" && cp "$roots/main.pem" "$work/main-only/"
got=$(run 203.0.113.10 "" refs/heads/main "$work/main-only")
[ "$got" = "$(printf 'root=main\naddress=203.0.113.10')" ] || fail "main without a release root printed: $got"

refuses "a working branch" "publishes nothing" 203.0.113.10 198.51.100.10 refs/heads/feature "$roots"
refuses "a branch named like main" "publishes nothing" 203.0.113.10 198.51.100.10 refs/heads/main-2 "$roots"
refuses "a tag that is no release" "publishes nothing" 203.0.113.10 198.51.100.10 refs/tags/test "$roots"
refuses "a pull request" "publishes nothing" 203.0.113.10 198.51.100.10 refs/pull/1/merge "$roots"
refuses "a release with no root" "roots/release.pem" 203.0.113.10 198.51.100.10 refs/tags/v1.2.3 "$work/main-only"
refuses "a release with no address" "BOOT_HTTPS_RELEASE_ADDRESS" 203.0.113.10 "" refs/tags/v1.2.3 "$roots"
refuses "main with no address" "variable BOOT_HTTPS_ADDRESS " "" 198.51.100.10 refs/heads/main "$roots"
for bad in boot.example 203.0.113 203.0.113.256 203.0.113.10.1 2001:db8::1 "203.0.113.10 " '203.0.113.10
root=main'; do
  refuses "the address $bad" "BOOT_HTTPS_RELEASE_ADDRESS" 203.0.113.10 "$bad" refs/tags/v1.2.3 "$roots"
done
refuses "a release at main's address" "same address" 203.0.113.10 203.0.113.10 refs/tags/v1.2.3 "$roots"
refuses "main at the release's address" "same address" 203.0.113.10 203.0.113.10 refs/heads/main "$roots"

mkdir "$work/same" && cp "$roots/main.pem" "$work/same/main.pem" && cp "$roots/main.pem" "$work/same/release.pem"
refuses "a release with main's root" "same certificate" 203.0.113.10 198.51.100.10 refs/tags/v1.2.3 "$work/same"
refuses "main with the release's root" "same certificate" 203.0.113.10 198.51.100.10 refs/heads/main "$work/same"
mkdir "$work/key" && cp "$roots/main.pem" "$work/key/main.pem"
openssl req -x509 -newkey ec -pkeyopt ec_paramgen_curve:prime256v1 -nodes -subj /CN=key -keyout "$work/key/release.pem" -out "$work/key/release.crt" 2>/dev/null
cat "$work/key/release.crt" >> "$work/key/release.pem" && rm "$work/key/release.crt"
refuses "a release root holding a key" "private key" 203.0.113.10 198.51.100.10 refs/tags/v1.2.3 "$work/key"

# The committed roots are named for a line, and the workflow builds the boot
# image with what publish-inputs printed and with nothing of its own.
for root in "$repo"/build/boot-https/roots/*.pem; do
  case $(basename "$root") in
    main.pem|release.pem) ;;
    *) fail "$root is named for no publish line: a root is main.pem or release.pem" ;;
  esac
done
[ -e "$repo/build/boot-https/roots/main.pem" ] || fail "main has no committed boot root"
grep -q '^        run: ./hack/boot-https/publish-inputs "\$GITHUB_REF" >> "\$GITHUB_OUTPUT"$' "$workflow" || fail "the publish workflow does not take the boot inputs from publish-inputs"
grep -q '^        BOOT_ROOT=\${{ needs.boot-https-root.outputs.root }}$' "$workflow" || fail "the boot image is not built with the line's root"
grep -q '^        BOOT_ADDRESS=\${{ needs.boot-https-root.outputs.address }}$' "$workflow" || fail "the boot image is not built with the line's address"
files=$(awk '/^  [a-z-]+:$/{ on = ($1 == "boot-https-files:") } on' "$workflow")
grep -q '^          ROOT: \${{ needs.boot-https-root.outputs.root }}$' <<< "$files" || fail "the boot stages the site image starts from are not built with the line's root"
grep -q '^          ADDRESS: \${{ needs.boot-https-root.outputs.address }}$' <<< "$files" || fail "the boot stages the site image starts from are not built with the line's address"
grep -q '^        run: ./hack/boot-https/built-digests "\$ROOT" "\$ADDRESS" ' <<< "$files" || fail "the boot stages the site image starts from are not built by built-digests"
[ "$(grep -c 'BOOT_ROOT=' "$workflow")" = 1 ] || fail "the publish workflow names a boot root of its own"
[ "$(grep -c 'BOOT_ADDRESS=' "$workflow")" = 1 ] || fail "the publish workflow names a boot address of its own"
# No job has a condition, so a job runs only when every job it needs
# succeeded: a run publishes every image and the bundle, or stops.
if grep -nE '^\s+if:|continue-on-error' "$workflow"; then fail "a publish job has a condition, so a run could publish a bundle without one of its images"; fi
echo "PASS publish-inputs: each publish line builds the boot image with its own root and address, and a line without them publishes no bundle"
