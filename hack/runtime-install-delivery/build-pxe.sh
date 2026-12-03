#!/bin/sh
set -eu
destination=${1:?usage: build-pxe.sh OUTPUT_DIRECTORY}
source=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
context=$(mktemp -d)
trap 'rm -rf "$context"' EXIT HUP INT TERM
cp "$source/PXE.Containerfile" "$context/Containerfile"
mkdir -p "$destination"
docker --context "${FLEET_DOCKER_CONTEXT:-colima-fleet-acceptance-tcg}" buildx build --platform linux/amd64 --file "$context/Containerfile" --target artifacts --output "type=local,dest=$destination" "$context"
