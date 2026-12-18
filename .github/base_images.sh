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
# (hack/base-image-hash.sh). GHCR holds the builds from main, and only main
# writes there:
#
#   <GHCR_REPO>/kaito-<name>:<full-hash>         the image
#   <GHCR_REPO>/kaito-<name>:deps-<deps-hash>    same image, by dependency hash
#   <GHCR_REPO>/kaito-<name>:buildcache          build cache
#   <GHCR_REPO>/kaito-<name>:latest              the image of the last nightly
#
# Usage: ./base_images.sh <command> [argument...]
#
#   missing   print the images that main has not published for this commit.
#   publish   build and push those images. Run on main only.
#   tag       point the tags in the arguments at the images of this commit.
#             Run by the nightly build only.
#   e2e       pick the images for this commit: the builds from main when both
#             exist, otherwise build the missing ones into the E2E registry
#             with main's cache and copy the other one there. Export the
#             registry and tags for the Helm install of the Workspace
#             controller.
#
# Environment:
#   GHCR_REPO   GHCR repository prefix, such as ghcr.io/kaito-project/kaito.
#   REGISTRY    (e2e) registry of the run, for images that main lacks.
#   VERSION     (e2e) tag to give the images in that registry.

set -o errexit
set -o nounset
set -o pipefail

IMAGES="base base-cpu"
BUILDER="${BUILDX_BUILDER_NAME:-img-builder}"

main_repo() { echo "${GHCR_REPO}/kaito-$1"; }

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

# Needs only docker, so that it runs where crane is not installed.
tag_images() {
    local name repo tag args
    if [[ $# -eq 0 ]]; then
        echo "Usage: $0 tag <tag>..." >&2
        exit 1
    fi
    for name in ${IMAGES}; do
        repo="$(main_repo "${name}")"
        args=()
        for tag in "$@"; do
            args+=(--tag "${repo}:${tag}")
        done
        # Fails when main has not published the image of this commit.
        docker buildx imagetools create "${args[@]}" \
            "${repo}:$(hack/base-image-hash.sh "${name}" full)"
    done
}

# Uploads of the large layers sometimes fail midway. A retry skips the layers
# that are already in the target registry.
copy_image() {
    local attempt
    for attempt in 1 2 3; do
        if crane copy "$1" "$2"; then
            return 0
        fi
        echo "::warning::copy of $1 failed (attempt ${attempt} of 3)" >&2
        sleep 10
    done
    return 1
}

resolve_e2e_images() {
    : "${REGISTRY:?}" "${VERSION:?}"
    local name missing registry base_tag cpu_tag
    local deps_changed=false base_built=false

    for name in ${IMAGES}; do
        if ! image_exists "$(main_repo "${name}"):deps-$(hack/base-image-hash.sh "${name}" deps)"; then
            deps_changed=true
        fi
    done

    missing="$(missing_images)"
    if [[ -z "${missing}" ]]; then
        # GHCR is public, so the cluster pulls the builds from main directly.
        echo "Using the base images that main published to ${GHCR_REPO}"
        registry="${GHCR_REPO}"
        base_tag="$(hack/base-image-hash.sh base full)"
        cpu_tag="$(hack/base-image-hash.sh base-cpu full)"
    else
        # The chart takes one registry for both images, so both go into the
        # registry of the run.
        for name in ${IMAGES}; do
            if grep -qx "${name}" <<<"${missing}"; then
                echo "Building kaito-${name}"
                build_image "${name}" "" "${REGISTRY}/kaito-${name}:${VERSION}"
                if [[ "${name}" == "base" ]]; then
                    base_built=true
                fi
            else
                copy_image "$(main_repo "${name}"):$(hack/base-image-hash.sh "${name}" full)" \
                    "${REGISTRY}/kaito-${name}:${VERSION}"
            fi
        done
        registry="${REGISTRY}"
        base_tag="${VERSION}"
        cpu_tag="${VERSION}"
    fi

    if [[ -n "${GITHUB_ENV:-}" ]]; then
        {
            echo "BASE_IMAGE_DEPS_CHANGED=${deps_changed}"
            echo "BASE_IMAGE_BUILT=${base_built}"
            # Read by the Makefile when it installs the Workspace chart.
            echo "BASE_IMAGE_REGISTRY=${registry}"
            echo "BASE_IMAGE_TAG=${base_tag}"
            echo "BASE_CPU_IMAGE_TAG=${cpu_tag}"
        } >>"${GITHUB_ENV}"
    fi
}

: "${GHCR_REPO:?}"

case "${1:-}" in
    missing) missing_images ;;
    publish) publish_images ;;
    tag)
        shift
        tag_images "$@"
        ;;
    e2e) resolve_e2e_images ;;
    *)
        echo "Usage: $0 <missing|publish|tag|e2e>" >&2
        exit 1
        ;;
esac
