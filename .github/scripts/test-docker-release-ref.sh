#!/usr/bin/env bash
# Real local Git refs, no GitHub credentials, transports or registry writes.
set -euo pipefail
script=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)/docker-release-ref.sh
tmp=$(mktemp -d)
trap 'rm -rf -- "$tmp"' EXIT
export HOME=$tmp GIT_CONFIG_NOSYSTEM=1
mkdir "$tmp/bin"
printf '#!/bin/sh\necho "$FIXTURE_DEFAULT"\n' > "$tmp/bin/gh"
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

# Exercise the actual publisher with local refs and recorded registry commands.
export RUNNER_TEMP=$tmp DOCKERHUB_REPO=fixture/hub GITHUB_REF=refs/heads/main GITHUB_REF_NAME=main
publish=$(dirname "$script")/docker-publish.sh
for arch in amd64 arm64; do
  dir="$tmp/images/oci-$GITHUB_SHA-$arch"
  mkdir -p "$dir"
  printf '{"manifests":[{"digest":"sha256:%s"}]}' "$(printf %s "$arch" | sha256sum | cut -d' ' -f1)" > "$dir/index.json"
done
cat > "$tmp/bin/skopeo" <<'SH'
#!/usr/bin/env bash
set -eu
if [[ $1 == --override-arch ]]; then
  [[ $5 == "oci:$RUNNER_TEMP/images/oci-$GITHUB_SHA-$2" ]]
  jq -n --arg a "$2" --arg rev "${BAD_REV:-$GITHUB_SHA}" \
    '{os:"linux",architecture:$a,config:{Labels:{"org.opencontainers.image.revision":$rev}}}'
  exit
fi
[[ $1 == copy && $2 == --all && $3 == --preserve-digests && $5 == docker://*@sha256:* ]]
echo "$5" >> "$RUNNER_TEMP/uploads"
if [[ ${FAIL_COPY:-} == arm64 && $4 == *-arm64 ]]; then echo 'fixture: transfer interrupted' >&2; exit 1; fi
if [[ ${MOVE_REF:-} == true && $4 == *-arm64 ]]; then
  git -C "$RUNNER_TEMP/origin" -c user.name=test -c user.email=test@example.invalid commit --allow-empty -qm B
fi
SH
cat > "$tmp/bin/docker" <<'SH'
#!/usr/bin/env bash
set -eu
[[ $1 == buildx && $2 == imagetools && $3 == create ]]
echo "$*" >> "$RUNNER_TEMP/promotions"
SH
chmod +x "$tmp/bin/skopeo" "$tmp/bin/docker"

HUB_ENABLED=true bash "$publish"
[[ $(wc -l < "$tmp/uploads") == 4 && $(wc -l < "$tmp/promotions") == 2 ]]
for image in ghcr.io/fixture/repo docker.io/fixture/hub; do
  grep -Fq -- "-t $image:main -t $image:sha-${GITHUB_SHA:0:7} -t $image:latest $image@sha256:" "$tmp/promotions"
done
: > "$tmp/promotions"
GITHUB_REF=refs/tags/v1.0.0 GITHUB_REF_NAME=v1.0.0 bash "$publish"
[[ $(wc -l < "$tmp/promotions") == 1 ]]
grep -Fq -- '-t ghcr.io/fixture/repo:v1.0.0' "$tmp/promotions"
if grep -q ':latest' "$tmp/promotions"; then exit 1; fi

reject_publish() {
  : > "$tmp/promotions"
  : > "$tmp/uploads"
  if bash "$publish" > "$tmp/rejected.log" 2>&1; then exit 1; fi
  [[ ! -s $tmp/promotions ]]
}
BAD_REV=other reject_publish
[[ ! -s $tmp/uploads ]]
FAIL_COPY=arm64 reject_publish
grep -Fxq 'fixture: transfer interrupted' "$tmp/rejected.log"
grep -Fxq '::error::Failed to stage arm64 for ghcr.io/fixture/repo; see the preceding skopeo copy error.' "$tmp/rejected.log"
MOVE_REF=true reject_publish
[[ $(wc -l < "$tmp/uploads") == 2 ]]
reject_publish
[[ ! -s $tmp/uploads ]]
for ref in main deleted; do
  : > "$GITHUB_OUTPUT"
  if GITHUB_REF=refs/heads/$ref GITHUB_REF_NAME=$ref bash "$script" > "$tmp/rejected.log" 2>&1; then exit 1; fi
  [[ ! -s $GITHUB_OUTPUT ]]
  grep -q 'no longer matches' "$tmp/rejected.log"
done
