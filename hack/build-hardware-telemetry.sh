#!/bin/sh
set -eu

root=$(CDPATH= cd -- "$(dirname -- "$0")/.." && pwd)
revision=$(cat "$root/third_party/idrac_exporter/REVISION")
printf '%s\n' "$revision" | grep -Eq '^[0-9a-f]{40}$' || exit 1
output=${1:?usage: build-hardware-telemetry.sh /absolute/output/binary [upstream-checkout]}
case "$output" in /*) ;; *) echo 'output path must be absolute' >&2; exit 1;; esac
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT HUP INT TERM
source=${2:-}
if [ -z "$source" ]; then
  source="$work/source"
  git init -q "$source"
  git -C "$source" fetch --quiet --depth=1 https://github.com/mrlhansen/idrac_exporter.git "$revision"
fi
test "$(git -C "$source" rev-parse "$revision^{commit}")" = "$revision"
mkdir "$work/build"
git -C "$source" archive "$revision" | tar -x -C "$work/build"
find "$root/third_party/idrac_exporter/overlay" -name '*.go.txt' | while IFS= read -r file; do
  relative=${file#"$root/third_party/idrac_exporter/overlay/"}
  destination="$work/build/${relative%.txt}"
  mkdir -p "$(dirname "$destination")"
  cp "$file" "$destination"
done
mkdir -p "$work/build/internal/hardwarequalification"
cp "$root"/internal/hardwarequalification/*.go "$work/build/internal/hardwarequalification/"
for package in hardwaretelemetryadmission hardwaretelemetryexecutor; do
  mkdir -p "$work/build/internal/$package"
  for file in "$root"/internal/"$package"/*.go; do
    sed 's|go.datum.net/fleet/internal/|github.com/mrlhansen/idrac_exporter/internal/|g' "$file" > "$work/build/internal/$package/$(basename "$file")"
  done
done
cd "$work/build"
# Test and build with the Go release the image uses, not the upstream minimum.
GOTOOLCHAIN=go$(sed -n 's/^FROM .*golang:\([0-9.]*\)-.*/\1/p' "$root/build/hardware-telemetry.Dockerfile" | head -n 1)
export GOTOOLCHAIN
test -z "$(gofmt -l internal/collector/fleet*.go cmd/fleet-telemetry/*.go internal/hardwarequalification/*.go)"
test "$(go list -mod=readonly -deps -f '{{if not .Standard}}{{.ImportPath}}{{end}}' ./internal/hardwarequalification | sed '/^$/d')" = github.com/mrlhansen/idrac_exporter/internal/hardwarequalification
go test -mod=readonly -race ./internal/hardwarequalification ./internal/hardwaretelemetryadmission ./internal/hardwaretelemetryexecutor ./internal/collector ./cmd/fleet-telemetry
CGO_ENABLED=0 go build -mod=readonly -trimpath -ldflags='-s -w' -o "$output" ./cmd/fleet-telemetry
