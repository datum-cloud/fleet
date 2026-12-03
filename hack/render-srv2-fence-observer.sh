#!/bin/sh
set -eu

case "${1:-}" in
  member) set -- "--render-member=${MEMBER_IMAGE:?digest-pinned commissioning member image required}" ;;
  hub) set -- --render-hub-report ;;
  *) echo 'usage: render-srv2-fence-observer.sh member|hub' >&2; exit 2 ;;
esac

cd "$(dirname "$0")/.."
exec go run ./cmd/fleet-fence-observer "$@" \
  --project=datum-cloud --cell=us-central-1-staging-lab \
  --device=default/netbox-9c765be1930a10a29c01702d \
  --device-uid="${DEVICE_UID:?independently verified current SRV2 Device UID required}" \
  --authority-uid="${AUTHORITY_UID:?independently verified singleton UID required}" \
  --journal-uid="${JOURNAL_UID:?independently verified journal UID required}" \
  --journal-binding="${JOURNAL_BINDING:?independently verified journal enrollmentID required}"
