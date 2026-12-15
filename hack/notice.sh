#!/usr/bin/env bash
set -euo pipefail

GO_LICENSES_VERSION=v1.6.0
GO_PLATFORMS="linux/amd64 linux/arm64"
UI_PLUGINS="consumer provider"
IDRAC_EXPORTER_REPOSITORY=https://github.com/mrlhansen/idrac_exporter.git

root=$(cd "$(dirname "$0")/.." && pwd)
cd "$root"
VENDORED_LICENSES="$root/hack/notice-licenses"

check=0
case "${1-}" in
  --check) check=1 ;;
  "") ;;
  *) echo "usage: $0 [--check]" >&2; exit 2 ;;
esac

export LC_ALL=C
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT

toolchain=$(go env GOVERSION)
GOTOOLCHAIN=$toolchain GOBIN="$work/bin" go install "github.com/google/go-licenses@$GO_LICENSES_VERSION"
printf '{{ range . }}{{ .Name }}\t{{ .LicenseName }}\t{{ .LicensePath }}\n{{ end }}' > "$work/row.tmpl"

go_report() {
  local dir=$1 ignore=${2-} platform
  for platform in $GO_PLATFORMS; do
    (
      cd "$dir"
      GOTOOLCHAIN=$toolchain GOOS=${platform%/*} GOARCH=${platform#*/} CGO_ENABLED=0 \
        "$work/bin/go-licenses" report ./... ${ignore:+--ignore "$ignore"} --template "$work/row.tmpl"
    ) >> "$work/go.tsv" 2>> "$work/go-licenses.log" || {
      cat "$work/go-licenses.log" >&2
      echo "error: go-licenses failed for $dir on $platform" >&2
      exit 1
    }
  done
}

: > "$work/go.tsv"
go_report "$root" "$(go list -m)"

revision=$(cat third_party/idrac_exporter/REVISION)
git init --quiet "$work/idrac_exporter"
for attempt in 1 2 3; do
  git -C "$work/idrac_exporter" fetch --quiet --depth=1 "$IDRAC_EXPORTER_REPOSITORY" "$revision" && break
  [ "$attempt" -lt 3 ] || { echo "error: could not fetch idrac_exporter $revision" >&2; exit 1; }
  sleep $((attempt * 10))
done
git -C "$work/idrac_exporter" checkout --quiet FETCH_HEAD
[ "$(git -C "$work/idrac_exporter" rev-parse HEAD)" = "$revision" ]
go_report "$work/idrac_exporter"

awk -F'\t' '$2 == "" || $2 == "Unknown" || $3 == "" { print "error: no license found for Go package " $1; bad = 1 } END { exit bad }' "$work/go.tsv" >&2
sort -t "$(printf '\t')" -k1,1 -k3,3 "$work/go.tsv" | awk -F'\t' '!seen[$1]++' > "$work/go-sections.tsv"
[ -s "$work/go-sections.tsv" ] || { echo "error: go-licenses reported no Go packages" >&2; exit 1; }

: > "$work/npm.tsv"
for plugin in $UI_PLUGINS; do
  want=$(sed -n 's/.*"packageManager": *"pnpm@\([^"]*\)".*/\1/p' "ui/$plugin/package.json")
  have=$(cd "ui/$plugin" && pnpm --version)
  [ -n "$want" ] && [ "$have" = "$want" ] || { echo "error: ui/$plugin pins pnpm ${want:-nothing}, found $have" >&2; exit 1; }
  mkdir "$work/ui-$plugin"
  cp "ui/$plugin/package.json" "ui/$plugin/pnpm-lock.yaml" "ui/$plugin/pnpm-workspace.yaml" "$work/ui-$plugin/"
  (
    cd "$work/ui-$plugin"
    pnpm install --frozen-lockfile --ignore-scripts --reporter=silent >&2
    pnpm licenses list --json
  ) > "$work/$plugin.json"
  jq -r 'to_entries[] | .key as $license | .value[] | .name as $name | .paths[] | [$name, $license, .] | @tsv' \
    "$work/$plugin.json" > "$work/$plugin.tsv"
  [ -s "$work/$plugin.tsv" ] || { echo "error: pnpm reported no packages for ui/$plugin" >&2; exit 1; }
  while IFS="$(printf '\t')" read -r name license path; do
    jq -e 'has("os") or has("cpu") or has("libc")' "$path/package.json" > /dev/null ||
      printf '%s\t%s\t%s\t%s\n' "$name" "$license" "$path" "$(jq -r .version "$path/package.json")"
  done < "$work/$plugin.tsv" >> "$work/npm.tsv"
done
awk -F'\t' '$2 == "" || $2 == "Unknown" || $2 == "UNLICENSED" { print "error: no license declared for npm package " $1 "@" $4; bad = 1 } END { exit bad }' "$work/npm.tsv" >&2
sort -t "$(printf '\t')" -k1,1 -k2,2 -k3,3 "$work/npm.tsv" | awk -F'\t' '!seen[$1 FS $2]++' > "$work/npm-sections.tsv"

section() {
  local name=$1 license=$2
  shift 2
  printf '## %s\n\n* Name: %s\n* License: %s\n\n```\n' "$name" "$name" "$license"
  local file first=1
  for file in "$@"; do
    [ "$first" = 1 ] || printf '\n'
    first=0
    printf '%s\n' "$(cat "$file")"
  done
  printf '```\n\n'
}

{
  while IFS="$(printf '\t')" read -r name license path; do
    section "$name" "$license" "$path"
  done < "$work/go-sections.tsv"
  while IFS="$(printf '\t')" read -r name license path version; do
    vendored="$VENDORED_LICENSES/$(printf '%s' "$name" | tr / %)@$version"
    files=()
    if [ -f "$vendored" ]; then
      files=("$vendored")
      printf '%s\n' "$vendored" >> "$work/vendored-used"
    else
      while IFS= read -r file; do
        files+=("$file")
      done < <(find "$path" -maxdepth 1 -type f \( -iname 'licen[cs]e*' -o -iname 'copying*' \) | sort)
    fi
    [ "${#files[@]}" -gt 0 ] || {
      echo "error: npm package $name@$version ships no license file; add its upstream license text as $vendored" >&2
      exit 1
    }
    section "$name" "$license" "${files[@]}"
  done < "$work/npm-sections.tsv"
} > "$work/NOTICE"

: >> "$work/vendored-used"
for file in "$VENDORED_LICENSES"/*; do
  grep -qxF "$file" "$work/vendored-used" || { echo "error: $file names no npm package version the plugins install; remove or rename it" >&2; exit 1; }
done

if [ "$check" = 1 ]; then
  if ! diff -u NOTICE "$work/NOTICE" > "$work/NOTICE.diff"; then
    cat "$work/NOTICE.diff"
    echo "error: NOTICE does not match the dependencies of this commit; run hack/notice.sh and commit the result" >&2
    exit 1
  fi
  echo "NOTICE matches the dependencies of this commit"
else
  cp "$work/NOTICE" NOTICE
fi
