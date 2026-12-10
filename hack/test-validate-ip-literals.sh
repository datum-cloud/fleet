#!/usr/bin/env bash
# Self-tests for validate-ip-literals.sh: the repository passes, and each rule
# holds in a scratch repository. Addresses the checker refuses are assembled
# here so that this file stays clean.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

"$here/validate-ip-literals.sh" || fail 'the repository does not pass'

dot() { printf '%s.%s.%s.%s' "$@"; }
public=$(dot 9 9 9 9)
private=$(dot 10 1 2 3)
padded=$(dot 035 1 2 3)
public6=$(printf '%s:%s::%s' 2606 4700 1111)
local6=$(printf '%s:%s::%s' fd12 3456 1)

git init -q "$work/repo"
mkdir -p "$work/repo/hack" "$work/repo/lab"
cp "$here/validate-ip-literals.sh" "$work/repo/hack/"
# The checker's own copy names the IPv6 ranges it looks in.
grep -E ' hack/validate-ip-literals\.sh$' "$here/ip-literals.allow" > "$work/self.allow"

# check FILE LINE [RULE] runs the checker on a repository holding one file.
check() {
  rm -rf "$work/repo/lab" "$work/repo/other" "$work/repo/.git/index"
  mkdir -p "$work/repo/$(dirname "$1")"
  printf '%s\n' "$2" > "$work/repo/$1"
  { cat "$work/self.allow"; printf '%s\n' "${3:-}"; } > "$work/repo/hack/ip-literals.allow"
  git -C "$work/repo" add -A
  (cd "$work/repo" && ./hack/validate-ip-literals.sh) > "$work/out" 2>&1
}
passes() { check "$@" || fail "refused '$2' in $1: $(cat "$work/out")"; }
refused() {
  if check "$@"; then fail "admitted '$2' in $1"; fi
  grep -q 'is not a documentation address' "$work/out" || fail "wrong failure for '$2': $(cat "$work/out")"
}

passes lab/a.txt 'https://192.0.2.10:443 198.51.100.7 203.0.113.9 127.0.0.1 0.0.0.0'
passes lab/a.txt 'https://[2001:db8::1]:443 ::1 :: fe80::1 ff02::1'
passes lab/a.txt 'at 12:34:56, mac 00:00:5e:00:53:01, sha256:abc123, std::move'
# A leading zero is normalised and an octet over 255 is no address.
passes lab/a.txt 'https://192.0.2.01:443 192.0.2.256'

refused lab/a.txt "server $public"
grep -q 'hack/ip-literals.allow' "$work/out" || fail 'the failure does not name the allowlist'
grep -q '192.0.2.0/24' "$work/out" || fail 'the failure does not name a documentation range'
refused lab/a.txt "server $private"
refused lab/a_test.go "\"https://$private:443\""
refused lab/a.txt "server $padded"
refused lab/a.txt "https://[$public6]:443"
refused lab/a.txt "dial $public6: refused"
refused lab/a.txt "resolver $local6."

passes lab/a.txt "server $private" "$private/32 lab/"
refused other/a.txt "server $private" "$private/32 lab/"
passes lab/a.txt "resolver $local6" "$local6/128 lab/"
refused lab/a.txt "server $public" "$private/32 lab/"

echo 'validate-ip-literals: ok'
