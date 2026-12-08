#!/usr/bin/env bash
# SPDX-License-Identifier: AGPL-3.0-only
#
# Fails when the committed ActivityPolicies or their coverage tests differ from
# what hack/activity-policies writes. With ACTIVITYTOOL set to an activitytool
# binary, it also validates the policies and runs every test, requiring each
# policy and rule to be matched by one. CI runs activitytool from its pinned
# image instead (.github/workflows/activity-policies.yml).
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
cd "$root"

policies=config/milo/activity/policies
tests=test/activity-policies
scratch=$(mktemp -d)
trap 'rm -rf "$scratch"' EXIT

python3 hack/activity-policies/policies.py "$scratch/policies"
python3 hack/activity-policies/coverage_tests.py >"$scratch/coverage.test.yaml"

status=0
if ! diff -ru "$scratch/policies" "$policies"; then
  echo "error: $policies differs from hack/activity-policies/policies.py; run: hack/activity-policies/policies.py $policies" >&2
  status=1
fi
if ! diff -u "$scratch/coverage.test.yaml" "$tests/coverage.test.yaml"; then
  echo "error: $tests/coverage.test.yaml differs from hack/activity-policies/coverage_tests.py; run: hack/activity-policies/coverage_tests.py > $tests/coverage.test.yaml" >&2
  status=1
fi
[ "$status" -eq 0 ] || exit "$status"

kustomize build "$policies" >/dev/null

if [ -n "${ACTIVITYTOOL:-}" ]; then
  "$ACTIVITYTOOL" test --fail-on-untested --fail-on-untested-rules --policies "$policies" "$tests"
fi
