#!/usr/bin/env bash
# Self-tests for ci-skip.sh.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
root=$(dirname "$here")
fail() { echo "FAIL: $*" >&2; exit 1; }

go='"go-test","checks","boot-https-root","boot-https-build","boot-https-image","standalone-smoke","activity-policies","dhcp-isolated"'
portal="[$go]"
docs="[$go,\"image-build\",\"notice\",\"pnpm-policy\",\"ui-plugins\"]"

# skips WANT PATH... checks the jobs that a change to the paths skips.
skips() {
  local want=$1 got
  shift
  got=$(printf '%s\n' "$@" | "$here/ci-skip.sh" jobs)
  [ "$got" = "$want" ] || fail "a change to $* skips $got, want $want"
}
skips "$docs" docs/README.md
skips "$docs" docs/architecture/README.md README.md AGENTS.md
skips "$portal" ui/consumer/src/main.tsx
skips "$portal" ui/provider/package.json
skips "$portal" ui/provider/src/lib/reservation.ts docs/README.md
for path in internal/custody/custody.go cmd/fleet-manager/main.go go.mod go.sum \
  .github/workflows/ci.yml hack/ci-skip.sh config/README.md internal/httpsboot/README.md \
  build/manager.Dockerfile ui/shared/wording.ts ui/serve.ts NOTICE new-file \
  docs/troubleshooting/bmc-faults.yaml docs/operations/standalone-smoke.md \
  docs/examples/main.go ui/provider/tools/go.mod ui/consumer/tools/go.sum \
  ui/provider/src/lib/burnin-plan-vector.json ui/provider/src/lib/new-vectors.json \
  ui/provider/src/lib/server-status.ts ui/provider/src/lib/server-status-fixtures/a.json \
  '"docs/quoted\303\251.md"' ''; do
  skips '[]' "$path"
  skips '[]' docs/README.md "$path"
  skips '[]' "$path" ui/consumer/src/main.tsx
done
[ "$("$here/ci-skip.sh" jobs </dev/null)" = '[]' ] || fail 'no change at all skips a job'

# Every file or pattern named as read matches a tracked file, so a renamed
# one is noticed.
while IFS= read -r path; do
  [ -n "$(git -C "$root" ls-files -- "$path")" ] || fail "ci-skip.sh names $path, which does not exist"
done < <(sed -nE 's/^    ((docs|ui)\/.*)(\|\\|\) echo all ;;)$/\1/p' "$here/ci-skip.sh")

# Every job a change can skip is in ci.yml and asks before it runs.
for job in $(jq -r '.[]' <<<"$docs"); do
  awk -v job="  $job:" -v ask="'$job')" '
    /^  [a-z]/ { in_job = ($0 == job) }
    in_job && /^    if:/ && index($0, "!contains(fromJSON(needs.changes.outputs.skip), " ask) { found = 1 }
    END { exit !found }' "$root/.github/workflows/ci.yml" || fail "the $job job in ci.yml does not ask whether to skip"
done

unread=$(cd "$root" && "$here/ci-skip.sh" unread)
grep -qx docs/README.md <<<"$unread" || fail 'unread leaves out docs/README.md'
grep -qx ui/consumer/package.json <<<"$unread" || fail 'unread leaves out a portal file'
if grep -vE '^(docs|ui/consumer|ui/provider)/|^(README|AGENTS)\.md$' <<<"$unread"; then fail 'unread lists a file outside docs and the portals'; fi
if grep -x docs/troubleshooting/bmc-faults.yaml <<<"$unread"; then fail 'unread lists a file that a Go test reads'; fi

# A Go test keeps the lab boot hook's name out of every file, but a change to
# a portal skips that test, so look for the name in the portals here. The
# patterns do not spell the name, which that test would refuse.
hook=$(sed -nE 's/^const labWithholdEnv = "([A-Z_]+)"$/\1/p' "$root/cmd/fleet-multiplane/withhold.go")
[ -n "$hook" ] || fail 'cmd/fleet-multiplane/withhold.go no longer names the lab boot hook'
if git -C "$root" grep -nE "$hook|boot[-]withhold" -- ui; then fail 'a portal names the lab boot hook'; fi

# needs SKIP CHANGES GO_TEST HARNESS prints a needs object.
needs() {
  jq -n --arg skip "$1" --arg changes "$2" --arg go "$3" --arg harness "$4" \
    '{changes: {result: $changes, outputs: {skip: $skip}}, "go-test": {result: $go, outputs: {}}, harness: {result: $harness, outputs: {}}}'
}
passes() { needs "$@" | "$here/ci-skip.sh" verdict >/dev/null || fail "refused: $*"; }
refused() { if needs "$@" | "$here/ci-skip.sh" verdict >/dev/null 2>&1; then fail "passed: $*"; fi; }
passes '[]' success success success
passes '["go-test"]' success skipped success
passes '["go-test"]' success success success
refused '[]' success skipped success
refused '["go-test"]' success skipped skipped
refused '["go-test"]' success failure success
refused '["go-test"]' success cancelled success
refused '["go-test"]' failure skipped success
refused '["go-test"]' cancelled skipped success
refused '["go-test","changes"]' skipped skipped success
refused '' success success success
refused 'not json' success success success
if echo '{}' | "$here/ci-skip.sh" verdict >/dev/null; then fail 'no jobs at all passed'; fi
if echo '{"harness": {"result": "success"}}' | "$here/ci-skip.sh" verdict >/dev/null; then fail 'passed without the changes job'; fi
echo 'PASS ci-skip'
