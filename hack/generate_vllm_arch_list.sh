#!/usr/bin/env bash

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

# Script to regenerate pkg/catalog/vllm_model_arch_list.txt by
# running list_supported_llm_archs.py inside the kaito-base Docker image.
# The image defaults to the one that main publishes for the current build
# inputs; set BASE_IMAGE to use another, such as one built from a change that
# has not merged.
# The resulting text file (one architecture per line) is embedded in Go via
# //go:embed in vllm_model_arch_list.go.
#
# Usage: [BASE_IMAGE=<image>] ./hack/generate_vllm_arch_list.sh

set -o errexit
set -o nounset
set -o pipefail

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
OUTPUT_FILE="${ROOT_DIR}/pkg/catalog/vllm_model_arch_list.txt"
DEFAULT_REPOSITORY="ghcr.io/kaito-project/kaito/kaito-base"

if ! command -v docker &>/dev/null; then
    echo "ERROR: 'docker' is required but not found in PATH" >&2
    exit 1
fi

# ---------------------------------------------------------------------------
# 1. Pick the base image
# ---------------------------------------------------------------------------
IMAGE="${BASE_IMAGE:-${DEFAULT_REPOSITORY}:$("${ROOT_DIR}/hack/base-image-hash.sh" base)}"
echo "Using base image: ${IMAGE}"

# ---------------------------------------------------------------------------
# 2. Run the architecture list script inside the container
# ---------------------------------------------------------------------------
echo "Pulling and running ${IMAGE} ..."
docker run --rm \
    --entrypoint python3 \
    "${IMAGE}" \
    /workspace/vllm/list_supported_llm_archs.py > "${OUTPUT_FILE}"

if [[ ! -s "${OUTPUT_FILE}" ]]; then
    echo "ERROR: Docker command produced no output" >&2
    exit 1
fi

echo "Generated ${OUTPUT_FILE}"
echo "Done."
