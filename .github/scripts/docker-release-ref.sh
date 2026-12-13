#!/usr/bin/env bash
# Run inside the publication concurrency group, before staging bytes and again before assigning tags.
set -euo pipefail
export LC_ALL=C

refs=$(git ls-remote --exit-code origin "$GITHUB_REF" "${GITHUB_REF}^{}")
tip=$(awk -v ref="$GITHUB_REF" '$2 == ref {base=$1} $2 == ref "^{}" {peeled=$1} END {print peeled ? peeled : base}' <<< "$refs")
if [[ $(git rev-parse HEAD) != "$GITHUB_SHA" || $tip != "$GITHUB_SHA" ]]; then
  echo "::error::The checkout or current ref no longer matches the verified commit; not publishing."
  exit 1
fi

# Main/master and release-version tags keep their public names. Separate all
# other manual branch/tag aliases, including a ref literally named 'latest'.
case "$GITHUB_REF" in
  refs/heads/main|refs/heads/master|refs/tags/v*) alias=$GITHUB_REF_NAME ;;
  refs/heads/*) alias=branch-$GITHUB_REF_NAME ;;
  refs/tags/*) alias=tag-$GITHUB_REF_NAME ;;
  *) exit 1 ;;
esac
# Never let Docker's lossy ref normalization turn two different refs into one alias.
if [[ ! $alias =~ ^[a-zA-Z0-9_][a-zA-Z0-9_.-]{0,127}$ ]]; then
  hash=$(printf '%s' "$GITHUB_REF" | sha256sum)
  alias=ref-${hash%% *}
fi

latest=false
if [[ $GITHUB_REF == refs/heads/* ]]; then
  default_branch=$(gh api "repos/$GITHUB_REPOSITORY" --jq .default_branch)
  [[ -n $default_branch ]] || exit 1
  if [[ $GITHUB_REF == "refs/heads/$default_branch" ]]; then latest=true; fi
fi
printf 'alias=%s\nlatest=%s\n' "$alias" "$latest" >> "$GITHUB_OUTPUT"
