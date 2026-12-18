#!/usr/bin/env bash
# Fail unless the workflows in WORKFLOWS_DIR keep the publishing rules:
#   - a push trigger names only main and v* tags, written as
#     `branches: [main]` and `tags: ['v*']`, so no working branch is named
#     and no other branch publishes;
#   - a workflow that can write packages, by `packages: write` or
#     `permissions: write-all`, runs only on a push to those, or by
#     hand, and never on a pull request or a release event;
#   - every use of the shared datum-cloud/actions workflows is at one
#     version;
#   - every other action is pinned by a full commit hash;
#   - ci.yml has the job named `ci / Build and test`, which a merge requires,
#     and that job needs every other job in the file.
set -euo pipefail
dir=${1:-$(cd "$(dirname "$0")/.." && pwd)/.github/workflows}
failed=0
bad() { echo "FAIL: $*" >&2; failed=1; }
found=0
for workflow in "$dir"/*.yml "$dir"/*.yaml; do
  [ -e "$workflow" ] || continue
  found=$((found + 1))
  name=$(basename "$workflow")
  while IFS= read -r line; do
    case $(printf '%s' "$line" | sed -E 's/^[0-9]+:[[:space:]]*//; s/[[:space:]]+#.*$//') in
      "branches: [main]"|"tags: ['v*']") ;;
      *) bad "$name:$line: a trigger names only main and v* tags, as \`branches: [main]\` and \`tags: ['v*']\`" ;;
    esac
  done < <(grep -nE '^[[:space:]]*(branches|branches-ignore|tags|tags-ignore):' "$workflow" || true)
  if grep -qE '^[[:space:]]*(packages:[[:space:]]*write|permissions:[[:space:]]*write-all)' "$workflow"; then
    grep -qE '^    branches: \[main\]$' "$workflow" && grep -qE "^    tags: \['v\*'\]$" "$workflow" || bad "$name: a workflow that publishes runs on a push to main and to v* tags"
    while IFS= read -r line; do
      bad "$name:$line: a workflow that publishes runs only on a push or by hand"
    done < <(awk '/^on:/ { on = 1; next } /^[^[:space:]#]/ { on = 0 } on && /^  [a-z_]+:/ && !/^  (push|workflow_dispatch):/ { print NR ":" $0 }' "$workflow")
  fi
  while IFS= read -r line; do
    uses=$(printf '%s' "$line" | sed -E 's/^[0-9]+:[[:space:]]*(-[[:space:]]+)?uses:[[:space:]]*//; s/[[:space:]]+#.*$//')
    case $uses in
      ./*) ;;
      datum-cloud/actions/*@v[0-9]*) printf '%s\n' "${uses##*@}" >> "${versions:=$(mktemp)}" ;;
      *) [[ $uses =~ @[0-9a-f]{40}$ ]] || bad "$name:$line: pin the action by its full commit hash" ;;
    esac
  done < <(grep -nE '^[[:space:]]*(-[[:space:]]+)?uses:' "$workflow" || true)
done
if [ -e "$dir/ci.yml" ]; then
  unneeded=$(awk '
    /^jobs:/ { jobs = 1; next }
    /^[^[:space:]#]/ { jobs = 0 }
    jobs && /^  [A-Za-z0-9_-]+:/ { job = $1; sub(/:.*/, "", job); seen[job] = 1; list = 0 }
    jobs && /^    name: ci \/ Build and test$/ { required = job }
    jobs && /^    [A-Za-z]/ { list = ($0 ~ /^    needs:$/) }
    jobs && list && /^    +- / { needs[job "/" $2] = 1 }
    END {
      if (required == "") { print "(no such job)"; exit }
      for (job in seen) if (job != required && !((required "/" job) in needs)) print job
    }' "$dir/ci.yml" | sort | tr '\n' ' ')
  [ -z "$unneeded" ] || bad "ci.yml: the job named \`ci / Build and test\` must need every other job, but leaves out: $unneeded"
fi
[ "$found" -gt 0 ] || bad "no workflow found in $dir"
if [ -n "${versions-}" ]; then
  distinct=$(sort -u "$versions" | tr '\n' ' ')
  rm -f "$versions"
  [ "$(printf '%s' "$distinct" | wc -w | tr -d ' ')" = 1 ] || bad "the shared datum-cloud/actions workflows are used at more than one version: $distinct"
fi
[ "$failed" = 0 ] || exit 1
echo "OK: $found workflow(s) keep the publishing rules"
