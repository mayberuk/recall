#!/usr/bin/env bash
# Picks the jobs a change needs. Expects a checkout of depth 2, where HEAD^1 is the base.
set -euo pipefail

docs=true
code=true

changed=$(git diff --name-only --no-renames HEAD^1 HEAD) || changed=

if [ "$GITHUB_EVENT_NAME" = push ]; then
  # Only main's caches reach pull requests, so a new go.sum still runs every job once here.
  if ! grep -qxF go.sum <<<"$changed" &&
    [ "$(bash "$(dirname "$0")/tested-tree.sh" check || echo false)" = true ]; then
    docs=false code=false
  fi
elif [ -n "$changed" ]; then
  code=false
  while IFS= read -r path; do
    case $path in
      docs/* | site/* | .github/ISSUE_TEMPLATE/* | .github/pull_request_template.md) ;;
      */*) code=true ;;
      *.md | LICENSE | llms.txt | ai.txt) ;;
      *) code=true ;;
    esac
  done <<<"$changed"
fi

printf 'docs=%s\ncode=%s\n' "$docs" "$code"
