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

# Bump the Go toolchain to the newest patch release of its minor line.
#
# Usage: ./bump-go-toolchain.sh
#
# The version is read from the "go" directive in go.mod, which the workflows
# follow through go-version-file. The newest X.Y.Z tag of the builder image is
# then written to go.mod and to every Dockerfile under build/ that uses that
# image. A minor upgrade is never made. When running in GitHub Actions,
# "old_version" and "new_version" are written to $GITHUB_OUTPUT after a bump.
#
# Requires: curl, jq.

set -euo pipefail

image='mcr.microsoft.com/oss/go/microsoft/golang'

cd "$(dirname "$0")/.."

old_version="$(sed -nE 's/^go ([0-9]+\.[0-9]+\.[0-9]+)$/\1/p' go.mod)"
if [[ -z "${old_version}" ]]; then
  echo "no 'go X.Y.Z' directive found in go.mod" >&2
  exit 1
fi
minor="${old_version%.*}"

new_version="$(curl -fsSL --retry 3 "https://${image%%/*}/v2/${image#*/}/tags/list" |
  jq -r '.tags[]' | grep -E "^${minor//./\\.}\.[0-9]+$" | sort -t. -k3,3n | tail -n1)"
if [[ -z "${new_version}" ]]; then
  echo "no ${minor}.Z tag found for ${image}" >&2
  exit 1
fi

if [[ "${new_version##*.}" -le "${old_version##*.}" ]]; then
  echo "Go ${old_version} is the newest ${minor} release of ${image}"
  exit 0
fi

sed -i.bak -E "s/^go ${old_version//./\\.}$/go ${new_version}/" go.mod
rm -f go.mod.bak
while IFS= read -r dockerfile; do
  sed -i.bak "s|${image}:${old_version}|${image}:${new_version}|g" "${dockerfile}"
  rm -f "${dockerfile}.bak"
  echo "updated ${dockerfile}"
done < <(grep -rlF "${image}:${old_version}" build)

echo "Go ${old_version} -> ${new_version}"
if [[ -n "${GITHUB_OUTPUT:-}" ]]; then
  {
    echo "old_version=${old_version}"
    echo "new_version=${new_version}"
  } >> "${GITHUB_OUTPUT}"
fi
