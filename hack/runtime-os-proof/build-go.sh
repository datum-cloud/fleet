#!/bin/sh
set -eu
destination=${1:?usage: build-go.sh OUTPUT_DIRECTORY}
source=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
repository=$(CDPATH= cd -- "$source/../.." && pwd)
context=$(mktemp -d)
trap 'rm -rf "$context"' EXIT HUP INT TERM
cp "$source/Containerfile.go-v2" "$context/Containerfile.go-v2"
builder_context=${FLEET_DOCKER_CONTEXT:-colima-fleet-acceptance-tcg}
builder_arch=$(docker --context "$builder_context" info --format '{{.Architecture}}')
case "$builder_arch" in
    aarch64|arm64) checker_arch=arm64 ;;
    x86_64|amd64) checker_arch=amd64 ;;
    *) echo 'unsupported native archive-checker architecture' >&2; exit 1 ;;
esac
(cd "$repository" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o "$context/fleet-runtime-proof" ./cmd/fleet-runtime-proof && CGO_ENABLED=0 GOOS=linux GOARCH="$checker_arch" go build -trimpath -o "$context/check-go-rootfs" ./hack/runtime-os-proof/check-go-rootfs)
mkdir -p "$destination"
docker --context "${FLEET_DOCKER_CONTEXT:-colima-fleet-acceptance-tcg}" buildx build --platform linux/amd64 --file "$context/Containerfile.go-v2" --target artifacts --output "type=local,dest=$destination" "$context"
