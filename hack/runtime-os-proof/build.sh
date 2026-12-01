#!/bin/sh
set -eu
destination=${1:?usage: build.sh OUTPUT_DIRECTORY}
source=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
mkdir -p "$destination"
docker buildx build --platform linux/amd64 --file "$source/Containerfile" --target artifacts --output "type=local,dest=$destination" "$source"
