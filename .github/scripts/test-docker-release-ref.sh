#!/usr/bin/env bash
# Real local Git refs, no GitHub credentials, transports or registry writes.
set -euo pipefail
script=$(cd "$(dirname "$0")" && pwd)/docker-release-ref.sh
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
export HOME=$tmp GIT_CONFIG_NOSYSTEM=1
mkdir "$tmp/bin"
cat > "$tmp/bin/gh" <<'SH'
#!/bin/sh
echo "$FIXTURE_DEFAULT"
SH
chmod +x "$tmp/bin/gh"
export PATH="$tmp/bin:$PATH" FIXTURE_DEFAULT=main GITHUB_REPOSITORY=fixture/repo GITHUB_OUTPUT="$tmp/output"

git init -q --initial-branch main "$tmp/origin"
cd "$tmp/origin"
git -c user.name=test -c user.email=test@example.invalid commit --allow-empty -qm A
git branch master; git branch latest; git branch 'feature/one'
git -c user.name=test -c user.email=test@example.invalid tag -am release v1.0.0
git tag v0.1.0; git tag v2.0.0-rc.1; git tag latest
git clone -q . "$tmp/checkout"
cd "$tmp/checkout"
GITHUB_SHA=$(git rev-parse HEAD); export GITHUB_SHA

check() {
  : > "$GITHUB_OUTPUT"
  GITHUB_REF=$1 GITHUB_REF_NAME=${1#refs/*/} bash "$script"
  diff -u <(printf 'alias=%s\nlatest=%s\n' "$2" "$3") "$GITHUB_OUTPUT"
}
check refs/heads/main main true
check refs/heads/master master false
FIXTURE_DEFAULT=master check refs/heads/main main false
FIXTURE_DEFAULT=master check refs/heads/master master true
check refs/heads/latest branch-latest false
check refs/tags/latest tag-latest false
check refs/tags/v1.0.0 v1.0.0 false
check refs/tags/v0.1.0 v0.1.0 false
check refs/tags/v2.0.0-rc.1 v2.0.0-rc.1 false
hash=$(printf '%s' refs/heads/feature/one | sha256sum)
check refs/heads/feature/one "ref-${hash%% *}" false

git -C "$tmp/origin" -c user.name=test -c user.email=test@example.invalid commit --allow-empty -qm B
: > "$GITHUB_OUTPUT"
if GITHUB_REF=refs/heads/main GITHUB_REF_NAME=main bash "$script" > "$tmp/rejected.log" 2>&1; then exit 1; fi
[[ ! -s $GITHUB_OUTPUT ]]
if GITHUB_REF=refs/heads/deleted GITHUB_REF_NAME=deleted bash "$script" > "$tmp/rejected.log" 2>&1; then exit 1; fi
[[ ! -s $GITHUB_OUTPUT ]]
