#!/bin/sh
set -eu
destination=${1:?usage: build-iso-go.sh OUTPUT_DIRECTORY}
source=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
repository=$(CDPATH= cd -- "$source/../.." && pwd)
context=$(mktemp -d)
trap 'rm -rf "$context"' EXIT HUP INT TERM
for file in Containerfile.go-v2 fleet-install-go.service installer.network grub.cfg 99-fleet-optical-go.rules; do
    cp "$source/$file" "$context/$file"
done
(cd "$repository" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o "$context/fleet-bootstrap" ./cmd/fleet-bootstrap && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -o "$context/fleet-install" ./cmd/fleet-install)
mkdir -p "$destination"
docker --context "${FLEET_DOCKER_CONTEXT:-colima-fleet-acceptance-tcg}" buildx build --platform linux/amd64 --file "$context/Containerfile.go-v2" --target artifacts --output "type=local,dest=$destination" "$context"
