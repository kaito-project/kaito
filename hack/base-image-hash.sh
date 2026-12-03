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

# Print a content hash of the build inputs of a KAITO base image.
#
# Usage: ./base-image-hash.sh <base|base-cpu> [full|deps]
#
#   full (default)  hash of every build input; identifies the image.
#   deps            hash of the inputs of the dependency layers only.
#
# The inputs are whole directories, so files added to them are picked up
# without a change here. Tests and documentation are left out.

set -o errexit
set -o nounset
set -o pipefail

# Runtime sources that the images copy.
RUNTIME_DIR="presets/workspace"
# Python dependencies, a subset of RUNTIME_DIR.
DEPS_DIR="presets/workspace/dependencies"

# Tracked files that are not build inputs: tests and documentation.
EXCLUDE='(^|/)tests/|(^|/)test_[^/]*$|-test\.[^/]*$|\.md$'

# Directory of the Dockerfile and the scripts it uses.
image_dir() {
    case "$1" in
        base) echo "docker/presets/models/tfs" ;;
        base-cpu) echo "docker/presets/models/cpu" ;;
    esac
}

sha256() {
    if command -v sha256sum >/dev/null 2>&1; then
        sha256sum "$@"
    else
        shasum -a 256 "$@"
    fi
}

# Hash the build inputs under the given directories: contents and paths.
hash_dirs() {
    local dir files all=""
    for dir in "$@"; do
        files="$(git ls-files -- "${dir}" | grep -Ev "${EXCLUDE}" || true)"
        if [[ -z "${files}" ]]; then
            echo "ERROR: ${dir} holds no build input" >&2
            return 1
        fi
        all="${all}${files}"$'\n'
    done
    printf '%s' "${all}" | LC_ALL=C sort -u | while IFS= read -r file; do
        sha256 "${file}"
    done | sha256 | cut -c1-16
}

IMAGE="${1:-}"
KIND="${2:-full}"

if [[ -z "$(image_dir "${IMAGE}")" || ( "${KIND}" != "full" && "${KIND}" != "deps" ) ]]; then
    echo "Usage: $0 <base|base-cpu> [full|deps]" >&2
    exit 1
fi

cd "$(git -C "$(dirname "$0")" rev-parse --show-toplevel)"

if [[ "${KIND}" == "deps" ]]; then
    hash_dirs "$(image_dir "${IMAGE}")" "${DEPS_DIR}"
else
    hash_dirs "$(image_dir "${IMAGE}")" "${RUNTIME_DIR}"
fi
