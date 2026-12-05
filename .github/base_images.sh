#!/bin/bash

# Copyright KAITO authors.
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

# Build the KAITO base images once per set of build inputs and reuse them.
#
# Each image is identified by the content hash of its build inputs
# (hack/base-image-hash.sh). GHCR holds the builds:
#
#   <GHCR_REPO>/kaito-<name>:<full-hash>         built from main
#   <GHCR_REPO>/kaito-<name>:deps-<deps-hash>    same image, by dependency hash
#   <GHCR_REPO>/ci/kaito-<name>:pr-<full-hash>   built by a pull request
#
# Usage: ./base_images.sh <command>
#
#   missing   print the images that main has not published for this commit.
#   publish   build and push those images. Run on main only.
#   e2e       put the images for this commit into the E2E registry, reusing a
#             published build when there is one, and point
#             pkg/catalog/base_images.yaml at them.
#
# Environment:
#   GHCR_REPO   GHCR repository prefix, such as ghcr.io/kaito-project/kaito.
#   REGISTRY    (e2e) registry the cluster pulls from.
#   VERSION     (e2e) tag to give the images in that registry.
#   GHCR_PUSH   (e2e) "true" when this run may push to GHCR.
#   BASE_IMAGE_SAVE_LIST  (e2e) file that receives "<source> <destination>"
#               lines for the builds to save once they are verified.

set -o errexit
set -o nounset
set -o pipefail

IMAGES="base base-cpu"
BUILDER="${BUILDX_BUILDER_NAME:-img-builder}"

main_repo() { echo "${GHCR_REPO}/kaito-$1"; }
ci_repo() { echo "${GHCR_REPO}/ci/kaito-$1"; }

# Succeed when the image reference exists. A registry error other than
# "not found" also counts as missing, but is reported.
image_exists() {
    local err
    if err="$(crane manifest "$1" 2>&1 >/dev/null)"; then
        return 0
    fi
    if ! grep -qE 'MANIFEST_UNKNOWN|NAME_UNKNOWN|NOT_FOUND' <<<"${err}"; then
        echo "::warning::could not look up $1, treating it as missing: ${err}" >&2
    fi
    return 1
}

# build <name> <cache-to ref or ""> <image ref>...
build_image() {
    local name="$1" cache_to="$2" ref
    shift 2
    local args=(
        --builder "${BUILDER}"
        --build-arg "VERSION=$(hack/base-image-hash.sh "${name}" full)"
        --cache-from "type=registry,ref=$(main_repo "${name}"):buildcache"
        --cache-from "type=registry,ref=$(ci_repo "${name}"):buildcache"
        --output "type=image,push=true,compression=zstd"
    )
    for ref in "$@"; do
        args+=(--tag "${ref}")
    done
    if [[ -n "${cache_to}" ]]; then
        args+=(--cache-to "type=registry,ref=${cache_to},mode=max,compression=zstd")
    fi
    case "${name}" in
        base)
            args+=(--build-arg MODEL_TYPE=text-generation -f docker/presets/models/tfs/Dockerfile)
            ;;
        base-cpu)
            args+=(--platform linux/amd64 -f docker/presets/models/cpu/Dockerfile)
            ;;
    esac
    docker buildx build "${args[@]}" .
}

missing_images() {
    local name
    for name in ${IMAGES}; do
        if ! image_exists "$(main_repo "${name}"):$(hack/base-image-hash.sh "${name}" full)"; then
            echo "${name}"
        fi
    done
}

publish_images() {
    local name repo
    for name in $(missing_images); do
        repo="$(main_repo "${name}")"
        # E2E reads the deps-<hash> tag to tell whether a commit changes the
        # dependency layers.
        build_image "${name}" "${repo}:buildcache" \
            "${repo}:$(hack/base-image-hash.sh "${name}" full)" \
            "${repo}:deps-$(hack/base-image-hash.sh "${name}" deps)"
    done
}

resolve_e2e_images() {
    : "${REGISTRY:?}" "${VERSION:?}"
    local push="${GHCR_PUSH:-false}"
    local name full_hash target source ref cache_to
    local deps_changed=false base_built=false

    for name in ${IMAGES}; do
        full_hash="$(hack/base-image-hash.sh "${name}" full)"
        target="${REGISTRY}/kaito-${name}:${VERSION}"

        if ! image_exists "$(main_repo "${name}"):deps-$(hack/base-image-hash.sh "${name}" deps)"; then
            deps_changed=true
        fi

        source=""
        for ref in "$(main_repo "${name}"):${full_hash}" "$(ci_repo "${name}"):pr-${full_hash}"; do
            if image_exists "${ref}"; then
                source="${ref}"
                break
            fi
        done

        if [[ -n "${source}" ]]; then
            echo "Reusing ${source} for kaito-${name}"
            crane copy "${source}" "${target}"
        else
            echo "Building kaito-${name} (${full_hash})"
            cache_to=""
            if [[ "${push}" == "true" ]]; then
                cache_to="$(ci_repo "${name}"):buildcache"
                # Saved by the caller after the image passes its checks.
                echo "${target} $(ci_repo "${name}"):pr-${full_hash}" >>"${BASE_IMAGE_SAVE_LIST:?}"
            fi
            build_image "${name}" "${cache_to}" "${target}"
            if [[ "${name}" == "base" ]]; then
                base_built=true
            fi
        fi

        # The Workspace controller embeds base_images.yaml via go:embed.
        IMAGE_NAME="${name}" yq -i '
            (.images[] | select(.name == strenv(IMAGE_NAME)) | .registry) = strenv(REGISTRY) |
            (.images[] | select(.name == strenv(IMAGE_NAME)) | .tag) = strenv(VERSION)
        ' pkg/catalog/base_images.yaml
    done

    cat pkg/catalog/base_images.yaml

    if [[ -n "${GITHUB_ENV:-}" ]]; then
        {
            echo "BASE_IMAGE_DEPS_CHANGED=${deps_changed}"
            echo "BASE_IMAGE_BUILT=${base_built}"
        } >>"${GITHUB_ENV}"
    fi
}

: "${GHCR_REPO:?}"

case "${1:-}" in
    missing) missing_images ;;
    publish) publish_images ;;
    e2e) resolve_e2e_images ;;
    *)
        echo "Usage: $0 <missing|publish|e2e>" >&2
        exit 1
        ;;
esac
