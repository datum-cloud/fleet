#!/usr/bin/env bash
# Self-tests for validate-workflows.sh: the repository's workflows pass, and
# each rule fails a workflow that breaks it.
set -euo pipefail
here=$(cd "$(dirname "$0")" && pwd)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
fail() { echo "FAIL: $*" >&2; exit 1; }
hash=$(printf '%040d' 1)

"$here/validate-workflows.sh" >/dev/null || fail "the repository's workflows do not pass"

# write DIR writes one publishing workflow and one that only tests.
write() {
  mkdir -p "$1"
  cat > "$1/publish.yml" <<WORKFLOW
on:
  push:
    branches: [main]
    tags: ['v*']
  workflow_dispatch:
jobs:
  release-ref:
    runs-on: ubuntu-latest
    steps:
      - run: "true"
  image:
    needs: release-ref
    permissions:
      packages: write
    uses: datum-cloud/actions/.github/workflows/publish-docker.yaml@v1.2.3
  bundle:
    permissions:
      packages: write
    uses: datum-cloud/actions/.github/workflows/publish-kustomize-bundle.yaml@v1.2.3
WORKFLOW
  cat > "$1/ci.yml" <<WORKFLOW
on:
  pull_request:
  push:
    branches: [main]
jobs:
  test:
    runs-on: ubuntu-latest
    steps:
      - uses: actions/checkout@$hash # v6
      - name: Local
        uses: ./.github/actions/local
  lint:
    runs-on: ubuntu-latest
    steps:
      - run: "true"
  required:
    name: ci / Build and test
    if: always()
    needs:
    - test
    - lint
    runs-on: ubuntu-latest
    steps:
      - run: "true"
WORKFLOW
}
write "$work/good"
"$here/validate-workflows.sh" "$work/good" >/dev/null || fail "two workflows that keep the rules do not pass"

case_n=0
# refuses NAME SAYS FILE SED_EXPRESSION
refuses() {
  local name=$1 says=$2 file=$3 edit=$4 dir="$work/case-$case_n"
  case_n=$((case_n + 1))
  write "$dir"
  sed -i.bak -E "$edit" "$dir/$file" && rm "$dir/$file.bak"
  if out=$("$here/validate-workflows.sh" "$dir" 2>&1); then fail "$name: accepted"; fi
  [[ $out == *"$says"* ]] || fail "$name: refused for another reason: $out"
}
refuses "a working branch beside main" "names only main" publish.yml 's/branches: \[main\]/branches: [main, feat\/work]/'
refuses "every branch" "names only main" publish.yml "s/branches: \[main\]/branches: ['**']/"
refuses "a block list of branches" "names only main" ci.yml 's/branches: \[main\]/branches:/'
refuses "every tag" "names only main" publish.yml "s/tags: \['v\*'\]/tags: ['*']/"
refuses "ignored branches" "names only main" ci.yml 's/branches: \[main\]/branches-ignore: [main]/'
refuses "a publish on every push" "runs on a push to main" publish.yml '/branches: \[main\]/d; /tags:/d'
refuses "a publish on a pull request" "only on a push or by hand" publish.yml 's/^  workflow_dispatch:/  pull_request:/'
refuses "a publish on a release event" "only on a push or by hand" publish.yml 's/^  workflow_dispatch:/  release:/'
refuses "a publish on a schedule" "only on a push or by hand" publish.yml 's/^  workflow_dispatch:/  schedule:/'
refuses "a pull request workflow with every permission" "runs on a push to main" ci.yml 's/^jobs:/permissions: write-all\njobs:/'
refuses "two versions of the shared workflows" "more than one version" publish.yml 's/publish-kustomize-bundle.yaml@v1.2.3/publish-kustomize-bundle.yaml@v1.2.4/'
refuses "an action pinned by tag" "full commit hash" ci.yml "s/checkout@$hash/checkout@v6/"
refuses "an action pinned by a short hash" "full commit hash" ci.yml "s/checkout@$hash/checkout@0000001/"
refuses "a shared workflow on a branch" "full commit hash" publish.yml 's/publish-docker.yaml@v1.2.3/publish-docker.yaml@main/'
refuses "a job the required check leaves out" "leaves out: lint" ci.yml '/^    - lint$/d'
refuses "no required check" "no such job" ci.yml '/name: ci \/ Build and test/d'
mkdir "$work/empty"
if "$here/validate-workflows.sh" "$work/empty" >/dev/null 2>&1; then fail "a directory with no workflow passed"; fi
echo "PASS validate-workflows: $case_n broken workflows refused"
