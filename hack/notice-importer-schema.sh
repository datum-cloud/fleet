#!/usr/bin/env bash
# Say when a change moves the Device, Cable or PowerFeed schema, because a
# downstream importer pins it: the importer writes nothing once Fleet serves a
# schema it has not reviewed. Compares the working tree with BASE, by default
# the first parent of a pull request's merge commit. It only informs: a moved
# schema exits 0, and only a comparison that could not be made fails.
set -euo pipefail
base=${1:-HEAD^1}
crds=config/components/inventory/crds/fleet.datumapis.com.yaml
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
git show "$base:$crds" > "$work/base.yaml"

# schema FILE KIND prints what the API server publishes for KIND. Formatting,
# comments, key order and printer columns are not part of it.
schema() {
  KIND=$2 yq -o=json -I=0 '
    select(.kind == "CustomResourceDefinition" and .spec.names.kind == strenv(KIND)) | .spec.versions[]
    | {"name": .name, "served": .served, "schema": .schema, "selectableFields": .selectableFields}
    | sort_keys(..)' "$1"
}

moved=()
for kind in Device Cable PowerFeed; do
  before=$(schema "$work/base.yaml" "$kind")
  after=$(schema "$crds" "$kind")
  [[ $before == '{'* ]] || { echo "no $kind schema at $base, so nothing was compared" >&2; exit 1; }
  [ "$before" = "$after" ] || moved+=("$kind")
done

if [ ${#moved[@]} -eq 0 ]; then
  echo "The Device, Cable and PowerFeed schemas are unchanged."
  exit 0
fi
kinds=$(printf '%s, ' "${moved[@]}")
message="This change moves the ${kinds%, } schema, which a downstream importer pins. Where the importer enforces its pin, its import stops once Fleet serves this schema. First release an importer that has reviewed the new schema, then pin it there together with this Fleet build. This notice does not block the merge."
echo "::warning file=$crds,title=A downstream importer pins this schema::$message"
[ -z "${GITHUB_STEP_SUMMARY:-}" ] || printf '### A downstream importer pins this schema\n\n%s\n' "$message" >> "$GITHUB_STEP_SUMMARY"
