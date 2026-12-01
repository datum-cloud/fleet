#!/bin/sh
set -eu
destination=${1:?usage: build-iso.sh OUTPUT_DIRECTORY}
source=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
context=$(mktemp -d)
trap 'rm -rf "$context"' EXIT HUP INT TERM
for file in Containerfile run.py load-medium.py start-install.sh fleet-install.service installer.network grub.cfg; do
    cp "$source/$file" "$context/$file"
done
cp "$source/../runtime-os-proof/install.py" "$context/install.py"
mkdir -p "$destination"
docker --context "${FLEET_DOCKER_CONTEXT:-colima-fleet-acceptance-tcg}" buildx build --platform linux/amd64 --file "$context/Containerfile" --target artifacts --output "type=local,dest=$destination" "$context"
