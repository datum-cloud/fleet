#!/bin/sh
# Fails when a Kustomize root other than a listed lab root turns on the
# manager's --physical-unverified-handoff setting, which binds a physical
# server nobody has held yet without a verified wipe, or gives the manager an
# argument that could turn it on unseen. See
# config/README.md#unverified-handoff.
set -eu

repo_root=$(CDPATH= cd -- "$(dirname "$0")/.." && pwd -P)
GOCACHE=${GOCACHE:-${TMPDIR:-/tmp}/fleet-unverified-handoff-go-cache}
export GOCACHE
mkdir -p "$GOCACHE"
exec go run "$repo_root/hack/unverified-handoff-validator.go" "${1:-config}"
