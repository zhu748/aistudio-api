#!/usr/bin/env bash
# Only the serialized writer has registry credentials. Never execute image contents.
set -euo pipefail
ref_script=$(dirname "$0")/docker-release-ref.sh
ref_file="$RUNNER_TEMP/release-ref"
check_ref() {
  : > "$ref_file"
  GITHUB_OUTPUT="$ref_file" bash "$ref_script"
}

images=("ghcr.io/${GITHUB_REPOSITORY,,}")
if [[ ${HUB_ENABLED:-false} == true ]]; then images+=("docker.io/$DOCKERHUB_REPO"); fi

# Require both native images from this run at the tested revision before any upload.
declare -A digests
for arch in amd64 arm64; do
  dir="$RUNNER_TEMP/images/oci-$GITHUB_SHA-$arch"
  digests[$arch]=$(jq -er '.manifests | select(length == 1) | .[0].digest |
    select(test("^sha256:[0-9a-f]{64}$"))' "$dir/index.json")
  skopeo --override-arch "$arch" inspect --config "oci:$dir" |
    jq -e --arg arch "$arch" --arg sha "$GITHUB_SHA" '
      .os == "linux" and .architecture == $arch and
      .config.Labels["org.opencontainers.image.revision"] == $sha' >/dev/null ||
    { echo "::error::Invalid $arch image or revision; not publishing."; exit 1; }
done

for image in "${images[@]}"; do
  check_ref
  sources=()
  for arch in amd64 arm64; do
    # Upload content by digest only, preserving the BuildKit attestations.
    source_ref="$image@${digests[$arch]}"
    if ! skopeo copy --all --preserve-digests "oci:$RUNNER_TEMP/images/oci-$GITHUB_SHA-$arch" "docker://$source_ref"; then
      echo "::error::Failed to stage $arch for $image. For GHCR write_package errors, grant $GITHUB_REPOSITORY Write in the package's Manage Actions access settings."
      exit 1
    fi
    sources+=("$source_ref")
  done

  # The branch can move or the default can change while uploading blobs.
  check_ref
  alias=$(sed -n 's/^alias=//p' "$ref_file")
  tags=(-t "$image:$alias" -t "$image:sha-${GITHUB_SHA:0:7}")
  if grep -qx 'latest=true' "$ref_file"; then tags+=(-t "$image:latest"); fi
  docker buildx imagetools create "${tags[@]}" "${sources[@]}"
done
