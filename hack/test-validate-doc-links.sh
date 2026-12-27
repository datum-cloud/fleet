#!/usr/bin/env bash
# Self-tests for validate-doc-links.sh: the repository passes, and each rule
# holds in a scratch tree.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }

"$here/validate-doc-links.sh" || fail 'the repository does not pass'

mkdir -p "$work/tree/hack"
cp "$here/validate-doc-links.sh" "$work/tree/hack/"
touch "$work/tree/there.md"

# check TEXT runs the checker on a tree whose one page with text holds TEXT.
check() {
  printf '%b\n' "$1" > "$work/tree/page.md"
  "$work/tree/hack/validate-doc-links.sh" > "$work/out" 2>&1
}
passes() {
  check "$1" || fail "refused '$1': $(cat "$work/out")"
  grep -q "checked $2 local links" "$work/out" || fail "wrong count for '$1': $(cat "$work/out")"
}
refused() {
  if check "$1"; then fail "admitted '$1'"; fi
  grep -q "page.md: broken local link: $2\$" "$work/out" || fail "wrong failure for '$1': $(cat "$work/out")"
}

passes 'See [a page](there.md#part).' 1
passes 'See [a\npage](there.md) and [a\n  page](there.md).' 2
passes 'See [a page](\nthere.md).' 1
passes 'See [a\nsite](https://example.com/gone.md) and [a page](there.md).' 1
passes '```md\n[a page](gone.md)\n[a\npage](gone.md)\n```\n\n[a page](there.md)' 1
passes '1. Run:\n\n   ```\n   [a page](gone.md)\n   ```\n\n   [a page](there.md)' 1

refused 'See [a page](gone.md).' gone.md
refused 'See [a\npage](gone.md#part).' gone.md
refused 'See [a page](\ngone.md).' gone.md
refused 'See [a\npage](there.md) and [a\npage](gone.md).' gone.md
# A link between two code blocks is outside both.
refused '```\none\n```\n\n[a\npage](gone.md)\n\n```\ntwo\n```' gone.md

rm "$work/tree/page.md" "$work/tree/there.md"
if "$work/tree/hack/validate-doc-links.sh" > "$work/out" 2>&1; then fail 'admitted an empty tree'; fi
grep -q 'found no Markdown links' "$work/out" || fail "wrong failure for an empty tree: $(cat "$work/out")"

if PATH=$work/none "$BASH" "$here/validate-doc-links.sh" > "$work/out" 2>&1; then fail 'passed without ripgrep'; fi
grep -q 'ripgrep) is required' "$work/out" || fail "wrong failure without ripgrep: $(cat "$work/out")"

echo 'validate-doc-links: ok'
