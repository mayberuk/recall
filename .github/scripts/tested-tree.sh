#!/usr/bin/env bash
# Lets main skip tests a pull request already passed on an identical tree. The tree travels in a
# commit status because main cannot read caches that pull requests save.
set -euo pipefail

context=ci/tested-tree
tree=$(gh api "repos/$GITHUB_REPOSITORY/git/commits/$GITHUB_SHA" --jq .tree.sha)

case ${1-} in
  record)
    gh api "repos/$GITHUB_REPOSITORY/statuses/$HEAD_SHA" --silent \
      -f state=success -f "context=$context" -f "description=$tree"
    ;;
  check)
    tested=false
    for head in $(gh api "repos/$GITHUB_REPOSITORY/commits/$GITHUB_SHA/pulls" --jq '.[].head.sha'); do
      recorded=$(gh api --paginate "repos/$GITHUB_REPOSITORY/commits/$head/statuses?per_page=100" --jq "
        .[] | select(.context == \"$context\" and .state == \"success\"
          and .creator.login == \"github-actions[bot]\") | .description")
      if grep -qxF "$tree" <<<"$recorded"; then tested=true; fi
    done
    echo "$tested"
    ;;
  *)
    echo 'usage: tested-tree.sh record|check' >&2
    exit 64
    ;;
esac
