#!/bin/sh
# Proves hack/validate-unverified-handoff.sh passes the real config tree and
# fails when any root but a listed lab root turns on the manager's
# --physical-unverified-handoff setting.
set -eu

repo_root=$(CDPATH= cd -- "$(dirname "$0")/.." && pwd -P)
work_root=$(mktemp -d)
fixture_root="$work_root/path with spaces"
trap 'rm -rf "$work_root"' EXIT

validate() {
  "$repo_root/hack/validate-unverified-handoff.sh" "$1" >"$work_root/output" 2>&1
}

expect_pass() {
  if ! validate "$fixture_root/config"; then
    echo "$1 was rejected:" >&2
    cat "$work_root/output" >&2
    exit 1
  fi
}

expect_failure() {
  description=$1
  expected=$2
  if validate "$fixture_root/config"; then
    echo "$description was not rejected" >&2
    exit 1
  fi
  if ! grep -F "$expected" "$work_root/output" >/dev/null; then
    echo "$description failed for the wrong reason:" >&2
    cat "$work_root/output" >&2
    exit 1
  fi
}

# manager NAME ARGS writes a root whose manager Deployment has the given
# argument list, as YAML flow items.
manager() {
  mkdir -p "$fixture_root/config/$1"
  cat >"$fixture_root/config/$1/kustomization.yaml" <<'KUSTOMIZATION'
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources: [deployment.yaml]
KUSTOMIZATION
  cat >"$fixture_root/config/$1/deployment.yaml" <<DEPLOYMENT
apiVersion: apps/v1
kind: Deployment
metadata: {name: fleet-manager, namespace: fleet-system}
spec:
  selector: {matchLabels: {app: fleet-manager}}
  template:
    metadata: {labels: {app: fleet-manager}}
    spec:
      containers:
        - name: manager
          image: registry.example/fleet:synthetic
          args: [$2]
DEPLOYMENT
}

# overlay NAME BASE ARG writes a root that adds one manager argument to
# another root.
overlay() {
  mkdir -p "$fixture_root/config/$1"
  cat >"$fixture_root/config/$1/kustomization.yaml" <<KUSTOMIZATION
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources: [$2]
patches:
  - target: {kind: Deployment, name: fleet-manager}
    patch: |-
      - {op: add, path: /spec/template/spec/containers/0/args/-, value: "$3"}
KUSTOMIZATION
}

reset() {
  rm -rf "$fixture_root"
  manager base/manager '--config=/etc/fleet/manager/config.yaml'
  overlay overlays/management-plane ../../base/manager --leader-election-namespace=fleet-system
  overlay overlays/synthetic-staging ../management-plane --physical-customer-lifecycle
  overlay overlays/physical-catalog-staging ../synthetic-staging --physical-unverified-handoff
  mkdir -p "$fixture_root/config/milo"
  cat >"$fixture_root/config/milo/kustomization.yaml" <<'KUSTOMIZATION'
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources: [namespace.yaml]
KUSTOMIZATION
  cat >"$fixture_root/config/milo/namespace.yaml" <<'NAMESPACE'
apiVersion: v1
kind: Namespace
metadata: {name: milo-system}
NAMESPACE
}

"$repo_root/hack/validate-unverified-handoff.sh" "$repo_root/config"

reset
expect_pass "a tree where only the lab root turns the setting on"

# A production root that turns the setting on is the failure this check
# exists for.
overlay overlays/management-plane ../../base/manager --physical-unverified-handoff
expect_failure "the production management-plane root with the setting" "overlays/management-plane turns on --physical-unverified-handoff in Deployment/fleet-manager"

reset
manager base/manager '--config=/etc/fleet/manager/config.yaml, --physical-unverified-handoff'
expect_failure "the manager base with the setting" "base/manager turns on --physical-unverified-handoff"
expect_failure "a production root that inherits the setting" "overlays/management-plane turns on --physical-unverified-handoff"

# Every root is refused unless it is listed: a new root, a root that builds
# on the lab root, and a root nobody thought to name.
reset
overlay overlays/new-site ../management-plane --physical-unverified-handoff
expect_failure "an unlisted root with the setting" "overlays/new-site turns on --physical-unverified-handoff"

reset
overlay overlays/production ../physical-catalog-staging --leader-elect
expect_failure "a root built on the lab root" "overlays/production turns on --physical-unverified-handoff"

# The setting is found however it is written.
reset
overlay overlays/synthetic-staging ../management-plane --physical-unverified-handoff=true
expect_failure "the setting with an explicit value" "overlays/synthetic-staging turns on --physical-unverified-handoff"

reset
overlay overlays/synthetic-staging ../management-plane '\x2d\x2dphysical-unverified\x2dhandoff'
expect_failure "the setting behind YAML escapes" "overlays/synthetic-staging turns on --physical-unverified-handoff"

reset
mkdir -p "$fixture_root/config/overlays/wrapped"
cat >"$fixture_root/config/overlays/wrapped/kustomization.yaml" <<'KUSTOMIZATION'
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources: [../management-plane]
configMapGenerator:
  - name: fleet-manager-arguments
    literals: ["EXTRA_ARGS=--leader-elect --physical-unverified-handoff"]
KUSTOMIZATION
expect_failure "the setting in a generated ConfigMap" "overlays/wrapped turns on --physical-unverified-handoff in ConfigMap/fleet-manager-arguments"

# A component renders nothing alone, so its source is checked: a deploying
# repository could add it to a production root.
reset
mkdir -p "$fixture_root/config/components/handoff"
cat >"$fixture_root/config/components/handoff/kustomization.yaml" <<'KUSTOMIZATION'
apiVersion: kustomize.config.k8s.io/v1alpha1
kind: Component
patches:
  - target: {kind: Deployment, name: fleet-manager}
    patch: |-
      - {op: add, path: /spec/template/spec/containers/0/args/-, value: --physical-unverified-handoff}
KUSTOMIZATION
expect_failure "a component that carries the setting" "components/handoff/kustomization.yaml names --physical-unverified-handoff outside a lab root"

# A listed root that no longer uses its exemption must leave the list.
reset
overlay overlays/physical-catalog-staging ../synthetic-staging --physical-catalog-publication
expect_failure "a lab root that no longer turns the setting on" "overlays/physical-catalog-staging is listed as a lab root but does not turn on"

reset
rm -rf "$fixture_root/config/overlays/physical-catalog-staging"
expect_failure "a lab root that was removed" "overlays/physical-catalog-staging is listed as a lab root but does not turn on"

# A root that does not render proves nothing.
reset
mkdir -p "$fixture_root/config/overlays/broken"
cat >"$fixture_root/config/overlays/broken/kustomization.yaml" <<'KUSTOMIZATION'
apiVersion: kustomize.config.k8s.io/v1beta1
kind: Kustomization
resources: [missing.yaml]
KUSTOMIZATION
expect_failure "a root that does not render" "overlays/broken: kustomize build"

echo "unverified-handoff validator tests passed"
