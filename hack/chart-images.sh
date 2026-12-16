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

# List, check, and bump the container images a Helm chart deploys.
#
# Usage: ./chart-images.sh list  <chart-dir>...
#        ./chart-images.sh check <chart-dir>...
#        ./chart-images.sh bump [--drift-only] <chart-dir>...
#
# list   Renders the chart with every subchart enabled and prints each image.
# check  Fails when a pinned image does not match its vendored subchart.
# bump   Moves pinned images to the newest patch and rebuild of their release
#        line. With --drift-only, only pins that fail the check are changed.
#
# A pinned image is a values.yaml line that ends its tag with a marker naming
# the repository to query:
#
#   tag: v1.6.5-8 # image-bump: mcr.microsoft.com/oss/v2/fluxcd/helm-controller
#
# Tags look like [v]X.Y.Z[-N], where N is the registry's rebuild number. A pin
# stays on the X.Y line of the same-named image in a vendored subchart (or on
# its own X.Y line when no subchart ships that image), at or above the
# subchart's patch version.
#
# Requires: helm (v3.8+), curl, jq.

set -euo pipefail

marker='# image-bump:'
namespace='chart-images'
version_re='(v?)([0-9]+)\.([0-9]+)\.([0-9]+)(-([0-9]+))?'

usage() {
  sed -n 's/^# \(Usage: .*\)$/\1/p; s/^#        \(\.\/chart-images.*\)$/       \1/p' "$0" >&2
  exit 1
}

# Reads manifests on stdin and prints the image of every container.
extract_images() {
  awk '/^[[:space:]]*(-[[:space:]]+)?image:[[:space:]]*[^[:space:]]/ {
    sub(/^[[:space:]]*(-[[:space:]]+)?image:[[:space:]]*/, "")
    gsub(/["\047]|[[:space:]]+$/, "")
    print
  }' | sort -u
}

list_images() {
  local chart="$1" condition
  local set_flags=()
  while read -r condition; do
    set_flags+=(--set "${condition}=true")
  done < <(sed -nE 's/^[[:space:]]*condition:[[:space:]]*([^[:space:]#]+).*/\1/p' "${chart}/Chart.yaml" | tr ',' '\n')
  helm template chart-images "${chart}" --namespace "${namespace}" ${set_flags[@]+"${set_flags[@]}"} | extract_images
}

# Prints the images each vendored subchart deploys with its own default values.
subchart_images() {
  local chart="$1" tgz
  for tgz in "${chart}"/charts/*.tgz; do
    [[ -e "${tgz}" ]] || continue
    helm template chart-images "${tgz}" --namespace "${namespace}" | extract_images
  done
}

# Prints the tag a vendored subchart uses for the image named like <repository>.
expected_tag() {
  local repository="$1" subchart_image_list="$2" tags
  tags="$(sed -nE "s|^(.*/)?${repository##*/}:([^:@]+)(@.*)?$|\2|p" "${subchart_image_list}" | sort -u)"
  if [[ "$(grep -c . <<<"${tags}")" -gt 1 ]]; then
    echo "::error::subcharts disagree on the version of ${repository##*/}: ${tags//$'\n'/ }" >&2
    return 1
  fi
  echo "${tags}"
}

# Prints the newest "<prefix><major>.<minor>.Z[-N]" tag of <repository>.
newest_tag() {
  local repository="$1" prefix="$2" major="$3" minor="$4"
  curl -fsSL --retry 3 "https://${repository%%/*}/v2/${repository#*/}/tags/list" |
    jq -r '.tags[]' |
    awk -v prefix="${prefix}" -v major="${major}" -v minor="${minor}" '{
      if (substr($0, 1, length(prefix)) != prefix) next
      version = substr($0, length(prefix) + 1)
      if (version !~ /^[0-9]+\.[0-9]+\.[0-9]+(-[0-9]+)?$/) next
      split(version, part, /[.-]/)
      if (part[1] != major || part[2] != minor) next
      print part[3] + 0, part[4] + 0, $0
    }' | sort -k1,1n -k2,2n | tail -n1 | cut -d' ' -f3
}

# Checks or bumps every pinned image in <chart>/values.yaml. Problems set the
# global status instead of the return code, so that errexit stays active here.
process_chart() {
  local mode="$1" chart="$2"
  local values="${chart}/values.yaml"
  local subchart_image_list line_no line repository current expected new seen=""
  local prefix major minor patch want_major want_minor want_patch

  subchart_image_list="$(mktemp)"
  subchart_images "${chart}" >"${subchart_image_list}"

  while IFS=: read -r line_no line; do
    if [[ ! "${line}" =~ (^|[^0-9A-Za-z.])(${version_re})[\"\']?[[:space:]]+${marker}[[:space:]]*([^[:space:]]+)[[:space:]]*$ ]]; then
      echo "::error file=${values},line=${line_no}::'${marker}' must follow a [v]X.Y.Z[-N] tag and name a repository" >&2
      status=1
      continue
    fi
    current="${BASH_REMATCH[2]}"
    prefix="${BASH_REMATCH[3]}"
    major="${BASH_REMATCH[4]}"
    minor="${BASH_REMATCH[5]}"
    patch="${BASH_REMATCH[6]}"
    repository="${BASH_REMATCH[9]}"

    want_major="${major}"
    want_minor="${minor}"
    want_patch=0
    expected="$(expected_tag "${repository}" "${subchart_image_list}")" || { status=1; continue; }
    if [[ -n "${expected}" ]]; then
      if [[ ! "${expected}" =~ ^${version_re}$ ]]; then
        echo "::error::subchart tag '${expected}' of ${repository##*/} is not a [v]X.Y.Z version" >&2
        status=1
        continue
      fi
      want_major="${BASH_REMATCH[2]}"
      want_minor="${BASH_REMATCH[3]}"
      want_patch="${BASH_REMATCH[4]}"
    fi
    local drift=0
    if [[ "${major}" != "${want_major}" || "${minor}" != "${want_minor}" || "${patch}" -lt "${want_patch}" ]]; then
      drift=1
    fi

    if [[ "${mode}" == "check" ]]; then
      if [[ "${drift}" -eq 1 ]]; then
        echo "::error file=${values},line=${line_no}::${repository} is pinned to ${current}, but the vendored subchart expects ${want_major}.${want_minor}.x at or above ${expected}" >&2
        status=1
      fi
      local earlier_tag
      earlier_tag="$(awk -v r="${repository}" '$1 == r { print $2; exit }' <<<"${seen}")"
      if [[ -n "${earlier_tag}" && "${earlier_tag}" != "${current}" ]]; then
        echo "::error file=${values},line=${line_no}::${repository} is pinned to both ${earlier_tag} and ${current}" >&2
        status=1
      fi
      seen+="${repository} ${current}"$'\n'
      continue
    fi

    if [[ "${mode}" == "bump-drift" && "${drift}" -eq 0 ]]; then
      continue
    fi
    if ! new="$(newest_tag "${repository}" "${prefix}" "${want_major}" "${want_minor}")"; then
      echo "::error::failed to list the tags of ${repository}" >&2
      status=1
      continue
    fi
    if [[ -z "${new}" ]]; then
      echo "::error::${repository} has no ${prefix}${want_major}.${want_minor}.x tag" >&2
      status=1
      continue
    fi
    [[ "${new}" =~ ^${version_re}$ ]]
    if [[ "${BASH_REMATCH[4]}" -lt "${want_patch}" ]]; then
      echo "::error::${repository} has no tag at or above ${expected}; newest is ${new}" >&2
      status=1
      continue
    fi
    if [[ "${new}" == "${current}" ]]; then
      echo "${repository}: ${current} is up to date"
      continue
    fi
    # Edit only the tag; rewriting the file with a YAML tool would reformat it.
    sed -i.bak "${line_no}s|${current//./\\.}\([\"']\{0,1\}[[:space:]]*${marker}\)|${new}\1|" "${values}"
    rm -f "${values}.bak"
    if ! sed -n "${line_no}p" "${values}" | grep -qF "${new}"; then
      echo "::error file=${values},line=${line_no}::failed to update ${repository} to ${new}" >&2
      status=1
      continue
    fi
    echo "${repository}: bumping ${current} -> ${new}"
    changes+="- \`${repository}\`: \`${current}\` -> \`${new}\` in \`${values}\`"$'\n'
  done < <(grep -nF "${marker}" "${values}" || true)

  rm -f "${subchart_image_list}"
}

[[ $# -ge 2 ]] || usage
command="$1"
shift
mode="${command}"
if [[ "${command}" == "bump" && "$1" == "--drift-only" ]]; then
  mode="bump-drift"
  shift
fi
[[ $# -ge 1 ]] || usage

changes=""
status=0
for chart in "$@"; do
  chart="${chart%/}"
  if [[ ! -f "${chart}/Chart.yaml" ]]; then
    echo "Chart.yaml not found in ${chart}" >&2
    exit 1
  fi
  case "${command}" in
    list) list_images "${chart}" ;;
    check) process_chart check "${chart}" ;;
    bump)
      process_chart "${mode}" "${chart}"
      # A bump must leave every pin consistent, including ones it skipped.
      process_chart check "${chart}"
      ;;
    *) usage ;;
  esac
done

if [[ "${command}" == "bump" && -n "${changes}" && -n "${GITHUB_OUTPUT:-}" ]]; then
  {
    echo "changes<<CHART_IMAGES_EOF"
    printf '%s' "${changes}"
    echo "CHART_IMAGES_EOF"
  } >>"${GITHUB_OUTPUT}"
fi
exit "${status}"
