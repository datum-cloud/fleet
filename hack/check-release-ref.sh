#!/usr/bin/env bash
set -euo pipefail

case "${GITHUB_REF:?}" in
  refs/tags/*) ;;
  *) exit 0 ;;
esac

git fetch --no-tags --quiet origin main
if ! git merge-base --is-ancestor "${GITHUB_SHA:?}" FETCH_HEAD; then
  echo "::error::${GITHUB_REF} points at ${GITHUB_SHA}, which is not on main; release tags publish only from main"
  exit 1
fi
