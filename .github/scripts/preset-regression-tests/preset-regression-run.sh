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

# Deploys every preset model targeting a single GPU pool, one at a time, on the
# currently selected Kubernetes cluster and records a machine-readable result per
# model. A model passes the same checks as test/e2e/preset_vllm_test.go:
# WorkspaceSucceeded, BenchmarkCompleted with a valid peakTokensPerMinute metric,
# a /v1/models response carrying the model id, and a working /v1/chat/completions.
# Never aborts on a model failure: each model is isolated, torn down, and the run
# continues so the aggregated report covers the whole matrix. The script exits
# non-zero once every model has run if any of them failed.
#
# Driven by .github/workflows/preset-model-regression.yaml.
#
# Required environment:
#   GPU            gpu pool key from the config (a10 | a100 | h100)
# Optional environment:
#   MODEL_CATALOG_FILE  model catalog YAML (default pkg/catalog/model_catalog.yaml)
#   REGRESSION_CONFIG_FILE  shared regression JSON (default .github/preset-regression-config.json)
#   REGRESSION_PROFILE  target profile to run (default standard)
#   RESULTS_FILE   where the json result array is written
#   ARTIFACT_DIR   directory for per-model diagnostics
#   MODEL_FILTER   comma-separated substrings; only matching models run
#   NAMESPACE      namespace for the Workspaces (default "default")
#   BYO_NODE_LABEL  "key=value" of a label on pre-provisioned GPU nodes. When set,
#                   the Workspace selects those nodes and omits instanceType (BYO mode).
#   GLOBAL_DEADLINE_EPOCH  unix time after which remaining models are skipped (0 = no budget)
#   POLL_INTERVAL_SECONDS  workspace status poll interval (default 20)
#   ENDPOINT_TIMEOUT_SECONDS  per-endpoint validation budget (default 300)
#   RESOURCE_READY_TIMEOUT_MINUTES  GPU node provisioning budget (default 30)
#   INFERENCE_FAILURE_GRACE_MINUTES  how long a terminal InferenceReady reason must
#                                    persist after ResourceReady before the model is
#                                    failed (default 5)
#   TRANSIENT_FAILURE_RETRY_INTERVAL_SEC  wait before recreating a Workspace after
#                                         a transient failure (default 180)
#   DIAG_LOG_LINES  pod log lines echoed into the job log on failure (default 200)
#   KEEP_SUCCESS_ARTIFACTS  retain raw successful benchmark artifacts for baseline collection
#   PYTHON_BIN  Python interpreter used to create the benchmark virtual environment
#   STREAMING_ENABLED  route streaming presets through DACS (default false)
#   DACS_CHART  pinned standalone chart used to prepare fresh streaming nodes

set -euo pipefail

GPU="${GPU:?GPU must be set (a10 | a100 | h100)}"
MODEL_CATALOG_FILE="${MODEL_CATALOG_FILE:-pkg/catalog/model_catalog.yaml}"
REGRESSION_CONFIG_FILE="${REGRESSION_CONFIG_FILE:-.github/preset-regression-config.json}"
GSM8K_CONFIG_FILE="${GSM8K_CONFIG_FILE:-test/benchmarks/gsm8k/config.yaml}"
GSM8K_BASELINES_FILE="${GSM8K_BASELINES_FILE:-test/benchmarks/gsm8k/baselines.yaml}"
REGRESSION_PROFILE="${REGRESSION_PROFILE:-standard}"
RESULTS_FILE="${RESULTS_FILE:-results-${GPU}.json}"
ARTIFACT_DIR="${ARTIFACT_DIR:-artifacts/${GPU}}"
MODEL_FILTER="${MODEL_FILTER:-}"
NAMESPACE="${NAMESPACE:-default}"
BYO_NODE_LABEL="${BYO_NODE_LABEL:-}"
GLOBAL_DEADLINE_EPOCH="${GLOBAL_DEADLINE_EPOCH:-0}"
POLL_INTERVAL_SECONDS="${POLL_INTERVAL_SECONDS:-20}"
ENDPOINT_TIMEOUT_SECONDS="${ENDPOINT_TIMEOUT_SECONDS:-300}"
RESOURCE_READY_TIMEOUT_MINUTES="${RESOURCE_READY_TIMEOUT_MINUTES:-30}"
INFERENCE_FAILURE_GRACE_MINUTES="${INFERENCE_FAILURE_GRACE_MINUTES:-5}"
TRANSIENT_FAILURE_RETRY_INTERVAL_SEC="${TRANSIENT_FAILURE_RETRY_INTERVAL_SEC:-180}"
DIAG_LOG_LINES="${DIAG_LOG_LINES:-200}"
KEEP_SUCCESS_ARTIFACTS="${KEEP_SUCCESS_ARTIFACTS:-false}"

# Exit 137 is a SIGKILL from the startup/liveness probe, which large models hit
# legitimately while weights download, so only the restart count catches those.
MAX_CONTAINER_RESTARTS=3

# Retries for a Workspace apply rejected by an unreachable validating webhook.
MAX_WORKSPACE_CREATION_ATTEMPTS=6

# Recreate the whole Workspace for transient registry or network failures.
MAX_RETRIES_FOR_TRANSIENT_FAILURE=2

WORKDIR="$(mktemp -d)"
trap 'rm -rf "$WORKDIR"' EXIT
BENCHMARK_VENV="${WORKDIR}/benchmark-venv"
BENCHMARK_PYTHON="${BENCHMARK_VENV}/bin/python"

mkdir -p "$ARTIFACT_DIR"

log() { printf '[%s] %s\n' "$(date -u +%H:%M:%S)" "$*"; }

# ---------------------------------------------------------------------------
# Build the ordered list of targets for this GPU pool.
# ---------------------------------------------------------------------------
targets_file="${WORKDIR}/targets.json"
bash .github/scripts/preset-regression-tests/preset-regression-matrix.sh >"$targets_file"

TARGET_COUNT="$(jq 'length' "$targets_file")"
log "GPU pool '${GPU}': ${TARGET_COUNT} target(s) to process."

results_file="${WORKDIR}/results.ndjson"
: >"$results_file"

REGRESSION_UTILS=".github/scripts/preset-regression-tests/preset_regression_test_utils.py"

# Appends to the GitHub job summary; a no-op outside Actions and never fatal.
write_summary() {
  [[ -n "${GITHUB_STEP_SUMMARY:-}" ]] || return 0
  "$BENCHMARK_PYTHON" "$REGRESSION_UTILS" "$@" >>"$GITHUB_STEP_SUMMARY" ||
    log "  could not write the job summary"
}

# collect_timings <workspace>: prints the phase timings of the current attempt as JSON.
collect_timings() {
  local ws_file="${WORKDIR}/timings-ws.json" pods_file="${WORKDIR}/timings-pods.json"
  if kubectl get workspace "$1" -n "$NAMESPACE" -o json >"$ws_file" 2>/dev/null &&
    kubectl get pods -n "$NAMESPACE" -l "kaito.sh/workspace=$1" -o json >"$pods_file" 2>/dev/null &&
    "$BENCHMARK_PYTHON" "$REGRESSION_UTILS" timings \
      --workspace "$ws_file" --pods "$pods_file" 2>/dev/null; then
    return 0
  fi
  printf '{}'
}

record() {
  # record <target-json> <status> <reason> <duration> <actual-nodes> <peak-tpm> <artifacts> [correctness-json] [timings-json] [retries]
  local correctness="${8:-null}" timings="${9:-}"
  [[ -n "$timings" ]] || timings='{}'
  jq -c -n \
    --argjson target "$1" \
    --arg status "$2" \
    --arg reason "$3" \
    --argjson durationSeconds "$4" \
    --arg actualNodes "$5" \
    --arg peakTPM "$6" \
    --arg artifacts "$7" \
    --argjson correctness "$correctness" \
    --argjson timings "$timings" \
    --argjson retries "${10:-0}" \
    '$target + {
       status: $status,
       reason: $reason,
       retries: $retries,
       durationSeconds: $durationSeconds,
       timings: $timings,
       actualNodes: $actualNodes,
       peakTPM: $peakTPM,
      correctness: $correctness,
       artifacts: $artifacts
     }' >>"$results_file"
  tail -n 1 "$results_file" | write_summary summary-row
}

slugify() {
  local name="${1##*/}"
  name="$(printf '%s' "$name" | tr '[:upper:]' '[:lower:]' | sed -e 's/[^a-z0-9]/-/g' -e 's/--*/-/g')"
  name="${name:0:40}"
  printf '%s' "${name%-}"
}

condition_of() {
  # condition_of <workspace-json-file> <condition-type> <field>
  jq -r --arg t "$2" --arg f "$3" \
    '(.status.conditions // []) | map(select(.type == $t)) | (.[0][$f] // "")' "$1"
}

nodeclaim_selector() {
  # nodeclaim_selector <workspace-name>
  if [[ "${TEST_SUITE:-gpuprovisioner}" == "azkarpenter" ]]; then
    printf 'karpenter.kaito.sh/workspace-name=%s,karpenter.kaito.sh/workspace-namespace=%s' "$1" "$NAMESPACE"
  else
    printf 'kaito.sh/workspace=%s,kaito.sh/workspacenamespace=%s' "$1" "$NAMESPACE"
  fi
}

nodeclaim_failure_reason() {
  # nodeclaim_failure_reason <workspace-name>
  kubectl get nodeclaims.karpenter.sh \
    -l "$(nodeclaim_selector "$1")" \
    -o json 2>/dev/null |
    jq -r '
      [ .items[] as $claim
        | ($claim.status.conditions // [])[]
        | select(.status != "True")
        | select((.reason // "") != "" or (.message // "") != "")
        | {
            priority: (if .type == "Ready" then 1 else 0 end),
            text: ("NodeClaim \($claim.metadata.name) \(.type)=\(.status)" +
              (if (.reason // "") != "" then " reason=\(.reason)" else "" end) +
              (if (.message // "") != "" then ": \(.message)" else "" end))
          }
      ]
      | sort_by(.priority)
      | map(.text)
      | unique
      | join("; ")
    ' | cut -c1-1200 || true
}

# Mirrors validateWorkspaceBenchmarkCompleted in test/e2e/preset_vllm_test.go.
benchmark_metrics_valid() {
  jq -e '
    (.status.performance.metrics.peakTokensPerMinute // {}) as $m
    | (($m.value // "") | tonumber? // 0) > 0
      and (((["durationSec", "inputTokens", "outputTokens", "maxConcurrency"])
             - (($m.config // {}) | keys)) | length) == 0
  ' "$1" >/dev/null 2>&1
}

prepare_benchmark_environment() {
  local lm_eval_version python_bin
  lm_eval_version="$(yq -r '.benchmark.evaluatorVersion' "$GSM8K_CONFIG_FILE")"
  python_bin="${PYTHON_BIN:-}"
  if [[ -z "$python_bin" ]]; then
    if command -v python3.12 >/dev/null 2>&1; then
      python_bin="python3.12"
    else
      python_bin="python3"
    fi
  fi
  log "Installing lm-eval ${lm_eval_version} for correctness checks..."
  "$python_bin" -m venv "$BENCHMARK_VENV"
  "$BENCHMARK_VENV/bin/pip" install --disable-pip-version-check --quiet "lm_eval[api]==${lm_eval_version}"
}

run_gsm8k() {
  # run_gsm8k <workspace> <model> <instance-type> <nodes> <artifact-dir>
  local ws="$1" model="$2" instance_type="$3" nodes="$4" artifact_dir="$5"
  local served_model port forward_pid result ready attempt evaluator_log forward_log
  served_model="$(printf '%s' "${model##*/}" | tr '[:upper:]' '[:lower:]')"
  for attempt in 1 2; do
    result=0
    ready=false
    evaluator_log="${artifact_dir}/gsm8k-evaluator.log"
    forward_log="${artifact_dir}/gsm8k-port-forward.log"
    : >"$evaluator_log"
    port="$($BENCHMARK_PYTHON - <<'PY'
import socket
with socket.socket() as sock:
    sock.bind(("127.0.0.1", 0))
    print(sock.getsockname()[1])
PY
)"
    kubectl port-forward -n "$NAMESPACE" "service/${ws}" "${port}:80" \
      >"$forward_log" 2>&1 &
    forward_pid=$!
    for _ in $(seq 1 30); do
      if curl -fsS "http://127.0.0.1:${port}/v1/models" >/dev/null 2>&1; then
        ready=true
        break
      fi
      if ! kill -0 "$forward_pid" 2>/dev/null; then
        result=1
        break
      fi
      sleep 1
    done
    if [[ "$ready" != true ]]; then
      result=1
      jq -n \
        --arg model "$model" \
        --arg instanceType "$instance_type" \
        --argjson nodes "$nodes" \
        '{model: $model, instanceType: $instanceType, nodes: $nodes,
          status: "correctness-invalid", passed: false,
          error: "port-forward did not expose the inference endpoint within 30 seconds"}' \
        >"${artifact_dir}/gsm8k-summary.json"
    fi

    if [[ "$result" -eq 0 ]]; then
      "$BENCHMARK_PYTHON" .github/scripts/preset-regression-tests/preset_regression_gsm8k.py \
        --model "$model" \
        --served-model "$served_model" \
        --endpoint "http://127.0.0.1:${port}/v1/chat/completions" \
        --instance-type "$instance_type" \
        --nodes "$nodes" \
        --config "$GSM8K_CONFIG_FILE" \
        --baselines "$GSM8K_BASELINES_FILE" \
        --summary-output "${artifact_dir}/gsm8k-summary.json" \
        --raw-output "${artifact_dir}/gsm8k-raw.json" \
        > >(tee "$evaluator_log") 2>&1 || result=$?
    fi
    kill "$forward_pid" >/dev/null 2>&1 || true
    wait "$forward_pid" >/dev/null 2>&1 || true
    if [[ "$result" -eq 0 ]]; then
      return 0
    fi
    if [[ "$attempt" -eq 1 ]] && grep -Eq \
      'ClientConnectorError|ServerDisconnectedError|lost connection to pod' \
      "$evaluator_log" "$forward_log"; then
      log "GSM8K tunnel disconnected for ${model}; retrying once with a new port-forward..."
      if [[ -f "$evaluator_log" ]]; then
        mv "$evaluator_log" "${artifact_dir}/gsm8k-evaluator-attempt-1.log"
      fi
      if [[ -f "$forward_log" ]]; then
        mv "$forward_log" "${artifact_dir}/gsm8k-port-forward-attempt-1.log"
      fi
      continue
    fi
    break
  done
  return "$result"
}

# Prints a non-empty reason when the Workspace reports a transient failure. Add
# new retryable condition reasons here without changing the retry lifecycle.
transient_failure_reason() {
  local reason message
  reason="$(condition_of "$1" InferenceReady reason)"
  message="$(condition_of "$1" InferenceReady message)"

  case "$reason" in
    ImagePullError)
      case "$message" in
        *"(ErrImagePull)"* | *"(ImagePullBackOff)"*) printf '%s' "$message" ;;
      esac
      ;;
    Unschedulable)
      printf '%s' "${message:-$reason}"
      ;;
  esac
}

# Prints a non-empty reason when the inference pod is failing for good, so the
# model can be failed without waiting out its timeout.
pod_crash_reason() {
  local ws="$1" reason previous_sigkills pod_name container_name restarts fatal_line
  reason="$(kubectl get pods -n "$NAMESPACE" -l "kaito.sh/workspace=${ws}" -o json 2>/dev/null |
    jq -r --argjson maxRestarts "$MAX_CONTAINER_RESTARTS" '
      [ .items[] | .metadata.name as $pod | ((.status.containerStatuses // []) + (.status.initContainerStatuses // []))[]
        | { pod: $pod,
            name: .name,
            restarts: .restartCount,
            waiting: (.state.waiting.reason // ""),
            exit: (.lastState.terminated.exitCode // .state.terminated.exitCode) } ]
      | map(
          if (.waiting | test("CreateContainerError|CreateContainerConfigError|InvalidImageName")) then
            "\(.pod)/\(.name) cannot start (\(.waiting))"
          elif (.exit != null and .exit != 0 and .exit != 137) then
            "\(.pod)/\(.name) exited with code \(.exit) after \(.restarts) restart(s)"
          elif (.restarts >= $maxRestarts) then
            "\(.pod)/\(.name) crash-looping (\(.restarts) restarts)"
          else empty end)
      | .[0] // ""' || true)"
  if [[ -n "$reason" ]]; then
    printf '%s' "$reason"
    return
  fi

  # Exit 137 can be a legitimate probe kill while a large model downloads, but
  # it is terminal when the previous container already reported an engine-init
  # failure. Detect that case after the first restart instead of burning the
  # entire per-model timeout.
  previous_sigkills="$(kubectl get pods -n "$NAMESPACE" -l "kaito.sh/workspace=${ws}" -o json 2>/dev/null |
    jq -r '
      .items[] | .metadata.name as $pod
      | ((.status.containerStatuses // []) + (.status.initContainerStatuses // []))[]
      | select(.restartCount > 0 and .lastState.terminated.exitCode == 137)
      | [$pod, .name, (.restartCount | tostring)] | @tsv' || true)"
  while IFS=$'\t' read -r pod_name container_name restarts; do
    [[ -n "$pod_name" && -n "$container_name" ]] || continue
    fatal_line="$(kubectl logs -n "$NAMESPACE" "$pod_name" -c "$container_name" \
      --previous --tail="$DIAG_LOG_LINES" 2>/dev/null |
      grep -m1 -E 'EngineCore failed to start|Engine core initialization failed|Could not find nvcc|RuntimeError: Worker failed with error' |
      cut -c1-500 || true)"
    if [[ -n "$fatal_line" ]]; then
      printf '%s/%s failed during startup before exit 137 after %s restart(s): %s' \
        "$pod_name" "$container_name" "$restarts" "$fatal_line"
      return
    fi
  done <<<"$previous_sigkills"
}

# Reasons the workspace controller sets on InferenceReady when the workload cannot
# make progress on its own (workspace_controller.go). Waiting out the per-model
# timeout on these only burns GPU hours.
is_terminal_inference_reason() {
  case "$1" in
    Unschedulable | ImagePullError | ContainerCrashLoopBackOff | ContainerOOMKilled | \
      ContainerStartError | PodEvicted | NodeDiskPressure | NodeMemoryPressure | \
      SASTokenFetchFailed)
      return 0
      ;;
    *) return 1 ;;
  esac
}

exec_until_ok() {  # exec_until_ok <workspace-name> <remote-sh-command>
  local ws="$1" cmd="$2" end
  end=$(($(date +%s) + ENDPOINT_TIMEOUT_SECONDS))
  while [[ "$(date +%s)" -lt "$end" ]]; do
    if kubectl exec -n "$NAMESPACE" "${ws}-0" -c "$ws" -- bash -c "$cmd" >/dev/null 2>&1; then
      return 0
    fi
    sleep "$POLL_INTERVAL_SECONDS"
  done
  return 1
}

# Mirrors validateModelsEndpoint + validateChatCompletionsEndpoint in
# test/e2e/preset_vllm_test.go: the served model id is the lowercased repo name.
validate_endpoints() {
  local ws="$1" model="$2" model_id base install_curl payload
  model_id="$(printf '%s' "${model##*/}" | tr '[:upper:]' '[:lower:]')"
  base="http://${ws}.${NAMESPACE}.svc.cluster.local:80"
  install_curl='command -v curl >/dev/null 2>&1 || { apt-get update -qq >/dev/null 2>&1 && apt-get install -y -qq curl >/dev/null 2>&1; }'
  ENDPOINT_FAILURE=""

  log "  validating /v1/models (expecting model id '${model_id}')..."
  if ! exec_until_ok "$ws" "${install_curl}; curl -s --max-time 30 -X GET ${base}/v1/models | grep -q '\"id\":\"${model_id}\"'"; then
    ENDPOINT_FAILURE="/v1/models never reported model id '${model_id}'"
    return 1
  fi

  payload='{"model":"MODEL_ID","messages":[{"role":"user","content":"What is Kubernetes?"}],"max_tokens":7,"temperature":0}'
  payload="${payload//MODEL_ID/$model_id}"

  log "  validating /v1/chat/completions..."
  if ! exec_until_ok "$ws" "${install_curl}; curl -s --max-time 30 -X POST -H 'Content-Type: application/json' -d '${payload}' ${base}/v1/chat/completions | grep -q '\"object\":\"chat.completion'"; then
    ENDPOINT_FAILURE="/v1/chat/completions never returned a chat.completion object"
    return 1
  fi
  return 0
}

# Echoes the diagnostics into the job log so a failure can be triaged from the run
# output. Collapsed via ::group:: on GitHub Actions.
print_diagnostics() {
  # print_diagnostics <workspace-name>
  local ws="$1"
  echo "::group::${ws} — workspace status"
  kubectl get workspace "$ws" -n "$NAMESPACE" -o json 2>/dev/null | jq -r '
    "targetNodeCount: \(.status.targetNodeCount // "n/a")",
    "workerNodes: \(.status.workerNodes // [] | join(", "))",
    ((.status.conditions // [])[]
      | "  \(.type)=\(.status) reason=\(.reason // "-") message=\(.message // "-")")
  ' || true
  echo "::endgroup::"

  # NodeClaim conditions and events carry the real provisioning error (capacity,
  # quota, SKU availability); the workspace condition only says "not ready".
  echo "::group::${ws} — node provisioning (NodePool / NodeClaim)"
  if [[ "${TEST_SUITE:-gpuprovisioner}" == "azkarpenter" ]]; then
    kubectl get nodepools.karpenter.sh -o wide 2>&1 || true
  else
    echo "NodePools are not used by gpu-provisioner."
  fi
  kubectl get nodeclaims.karpenter.sh \
    -l "$(nodeclaim_selector "$ws")" \
    -o wide 2>&1 || true
  echo "--- NodeClaim conditions ---"
  kubectl get nodeclaims.karpenter.sh \
    -l "$(nodeclaim_selector "$ws")" \
    -o json 2>/dev/null | jq -r '
    .items[]
    | "NodeClaim \(.metadata.name) node=\(.status.nodeName // "<none>")",
      ((.status.conditions // [])[]
        | "    \(.type)=\(.status) reason=\(.reason // "-") \(.message // "")")
  ' || true
  echo "--- NodeClaim events ---"
  kubectl get events -A --field-selector involvedObject.kind=NodeClaim \
    --sort-by=.lastTimestamp 2>&1 | tail -n 20 || true
  # gpu-provisioner creates NodeClaims directly and has no NodePools; only the
  # controller to read logs from differs.
  local prov_ns prov_label
  if [[ "${TEST_SUITE:-gpuprovisioner}" == "azkarpenter" ]]; then
    prov_ns="${KARPENTER_NAMESPACE:-karpenter}"
    prov_label="app.kubernetes.io/name=karpenter"
  else
    prov_ns="${GPU_PROVISIONER_NAMESPACE:-gpu-provisioner}"
    prov_label="app.kubernetes.io/name=gpu-provisioner"
  fi
  echo "--- ${prov_label#*=} controller log (warnings and errors) ---"
  # The controller floods INFO reconcile chatter that buries the real failure.
  kubectl logs -n "$prov_ns" -l "$prov_label" \
    --all-containers --tail=2000 2>/dev/null |
    grep -vE '"message":"(no dynamic nodepools found|Starting (EventSource|Controller|workers))"' |
    grep -iE '"level":"(WARN|ERROR)"|launch|capacity|quota|unavailable' |
    tail -n 40 || true
  echo "::endgroup::"

  echo "::group::${ws} — pods"
  kubectl get pods -n "$NAMESPACE" -l "kaito.sh/workspace=${ws}" -o wide 2>&1 || true
  kubectl describe pods -n "$NAMESPACE" -l "kaito.sh/workspace=${ws}" 2>&1 | tail -n 60 || true
  echo "::endgroup::"

  # An unschedulable pod is usually a storage or GPU capacity problem, and neither
  # is visible from the pod alone.
  echo "::group::${ws} — storage and node capacity"
  kubectl get pvc -n "$NAMESPACE" -l "kaito.sh/workspace=${ws}" -o wide 2>&1 || true
  echo "--- CSIStorageCapacity (local NVMe) ---"
  kubectl get csistoragecapacity -A \
    -o custom-columns='NAME:.metadata.name,CLASS:.storageClassName,NODES:.nodeTopology.matchLabels,CAPACITY:.capacity' 2>&1 || true
  echo "--- node allocatable ---"
  kubectl get nodes -o custom-columns='NAME:.metadata.name,GPU:.status.allocatable.nvidia\.com/gpu,EPHEMERAL:.status.allocatable.ephemeral-storage,INSTANCE:.metadata.labels.node\.kubernetes\.io/instance-type' 2>&1 || true
  # A zero CSIStorageCapacity means the driver found no usable local disk. Only the
  # node plugin (DaemonSet app=csi-local-node) does that discovery; the manager and
  # webhook pods say nothing about it.
  echo "--- local disk CSI driver ---"
  kubectl get pods -A -o wide 2>/dev/null |
    grep -iE 'csi-local|local-csi|localdisk|acstor' || echo "no local disk CSI driver pods found"
  local csi_ns csi_pod worker_node
  csi_ns="${KAITO_NAMESPACE:-kaito-workspace}"
  worker_node="$(kubectl get workspace "$ws" -n "$NAMESPACE" \
    -o jsonpath='{.status.workerNodes[0]}' 2>/dev/null || true)"
  if [[ -n "$worker_node" ]]; then
    csi_pod="$(kubectl get pods -n "$csi_ns" -l app=csi-local-node \
      --field-selector "spec.nodeName=${worker_node}" -o name 2>/dev/null | head -1)"
  fi
  if [[ -n "${csi_pod:-}" ]]; then
    echo "--- ${csi_pod} on ${worker_node} ---"
    kubectl logs -n "$csi_ns" "$csi_pod" --all-containers --tail=80 2>&1 || true
  else
    echo "no csi-local-node pod found on worker node '${worker_node:-<unknown>}'"
  fi
  if [[ "${STREAMING_ENABLED:-false}" == "true" ]]; then
    echo "--- DACS cache and pods ---"
    kubectl get cache -n kube-system -o wide 2>&1 || true
    kubectl get pods -n kube-system -l 'app.kubernetes.io/instance=dacs' -o wide 2>&1 || true
  fi
  echo "::endgroup::"

  echo "::group::${ws} — inference pod logs (last ${DIAG_LOG_LINES} lines)"
  kubectl logs -n "$NAMESPACE" -l "kaito.sh/workspace=${ws}" \
    --all-containers --tail="$DIAG_LOG_LINES" 2>&1 || true
  echo "::endgroup::"

  echo "::group::${ws} — previous inference pod logs (last ${DIAG_LOG_LINES} lines)"
  local previous_containers pod_name container_name
  previous_containers="$(kubectl get pods -n "$NAMESPACE" -l "kaito.sh/workspace=${ws}" -o json 2>/dev/null |
    jq -r '
      .items[] | .metadata.name as $pod
      | ((.status.initContainerStatuses // []) + (.status.containerStatuses // []))[]
      | select(.lastState.terminated != null)
      | [$pod, .name] | @tsv')"
  if [[ -z "$previous_containers" ]]; then
    echo "no containers have a previous terminated instance"
  else
    while IFS=$'\t' read -r pod_name container_name; do
      echo "--- ${pod_name}/${container_name} ---"
      kubectl logs -n "$NAMESPACE" "$pod_name" -c "$container_name" \
        --tail="$DIAG_LOG_LINES" --previous 2>&1 || true
    done <<<"$previous_containers"
  fi
  echo "::endgroup::"
}

configure_storage() {
  local manifest="$1"
  storage_enabled=false
  if [[ "${STREAMING_ENABLED:-false}" == "true" &&
        "$(yq -r '.metadata.annotations."kaito.sh/model-streaming" // ""' "$manifest")" != "disabled" ]]; then
    yq -i '
      .metadata.annotations."kaito.sh/cache-config" = "preset-regression-cache" |
      .resource.labelSelector.matchLabels."dacs.azure.com/processing-unit" = "cpu"
    ' "$manifest"
    storage_enabled=true
  else
    yq -i 'del(.metadata.annotations."kaito.sh/cache-config") |
      del(.resource.labelSelector.matchLabels."dacs.azure.com/processing-unit")' "$manifest"
  fi
}

prepare_streaming_storage() {
  local workspace="$1" timeout="$2" node nodes start_epoch wait_timeout
  start_epoch="$(date +%s)"
  nodes="$(jq -c '.status.workerNodes // []' "$workspace")" || return 1
  [[ "$nodes" != "[]" ]] || { log "ERROR: no workspace nodes to prepare"; return 1; }
  while IFS= read -r node; do
    kubectl get node "$node" -o json --request-timeout=30s |
      jq -e '.metadata.labels["dacs.azure.com/processing-unit"] == "cpu"' >/dev/null ||
      { log "ERROR: ${node} lacks its DACS disk-ownership label"; return 1; }
  done < <(jq -r '.[]' <<<"$nodes")
  # The chart's rollout hook waits for disk initialization on all selected nodes.
  helm upgrade dacs "$DACS_CHART" -n kube-system --reuse-values \
    --set cacheServerPrereq.enabled=true \
    --set 'cacheServerPrereq.tolerations[0].operator=Exists' \
    --wait --timeout "${timeout}s" || return 1
  yq -o=json '.cache.providers.dacs.cache.spec' charts/kaito/workspace/values.yaml |
    jq --arg uid "$(jq -r '.metadata.uid' "$workspace")" '{
      apiVersion: "storage.azure.com/v1", kind: "Cache",
      metadata: {name: "cache-sample", namespace: "kube-system",
        labels: {"kaito.sh/preset-regression": $uid}},
      spec: (. + {serverSizeInGB: 64, serverThreads: 16, tolerations: [{operator: "Exists"}]})
    }' | kubectl create -f - --request-timeout=30s || return 1
  wait_timeout=$((timeout - ($(date +%s) - start_epoch)))
  [[ "$wait_timeout" -gt 0 ]] || { log "ERROR: DACS readiness budget exhausted"; return 1; }
  kubectl wait --for=condition=Ready cache/cache-sample -n kube-system --timeout="${wait_timeout}s"
}

teardown() {
  # teardown <workspace-name>
  local ws="$1"
  if [[ "${2:-false}" == "true" ]]; then
    local cache uid
    cache="$(kubectl get cache cache-sample -n kube-system --ignore-not-found -o json)"
    if [[ -n "$cache" ]]; then
      uid="$(kubectl get workspace "$ws" -n "$NAMESPACE" -o jsonpath='{.metadata.uid}')"
      if ! jq -e --arg uid "$uid" '.metadata.labels["kaito.sh/preset-regression"] == $uid' <<<"$cache" >/dev/null; then
        log "ERROR: refusing to delete another workspace's Cache"
        return 1
      fi
      kubectl delete cache cache-sample -n kube-system --wait=true --timeout=300s
    fi
  fi
  log "Tearing down workspace ${ws}..."
  kubectl delete workspace "$ws" -n "$NAMESPACE" --ignore-not-found --timeout=10m >/dev/null 2>&1 || true

  # Deleting the Workspace returns before its pods are gone, and the GPUs stay
  # allocated until the last one does. On BYO nodes nothing else frees them, so the
  # next model would be scheduled against a node this model still occupies.
  local pod_deadline=$(($(date +%s) + 600)) remaining_pods
  while :; do
    remaining_pods="$(kubectl get pods -n "$NAMESPACE" -l "kaito.sh/workspace=${ws}" \
      --no-headers 2>/dev/null | grep -c . || true)"
    [[ "${remaining_pods:-0}" -eq 0 ]] && break
    if [[ "$(date +%s)" -ge "$pod_deadline" ]]; then
      log "WARNING: ${remaining_pods} pod(s) for ${ws} still present after 10m; force deleting to release GPUs."
      kubectl delete pods -n "$NAMESPACE" -l "kaito.sh/workspace=${ws}" \
        --force --grace-period=0 >/dev/null 2>&1 || true
      break
    fi
    sleep 10
  done
  log "Workspace pods released."

  # GPU quota is the scarce resource: do not start the next model until the
  # provisioner has released every node claim from this one.
  local drain_deadline=$(($(date +%s) + 900))
  while [[ "$(date +%s)" -lt "$drain_deadline" ]]; do
    local remaining owned_nodes=0
    remaining="$(kubectl get nodeclaims -o json | jq '.items | length')"
    if [[ -z "$BYO_NODE_LABEL" ]]; then
      owned_nodes="$(kubectl get nodes -l "apps=${ws}" -o json | jq '.items | length')"
    fi
    if [[ "$remaining" -eq 0 && "$owned_nodes" -eq 0 ]]; then
      log "All node claims and provisioned workspace nodes released."
      return 0
    fi
    sleep 15
  done
  log "ERROR: workspace GPU resources still present after teardown; refusing another model."
  kubectl get nodeclaims -o wide || true
  return 1
}

# ---------------------------------------------------------------------------
# Run one target end to end. Always returns 0; the outcome is in the result file.
# ---------------------------------------------------------------------------
run_target() {
  local target="$1"
  local transient_failure_retry="${2:-0}"
  local overall_start_epoch="${3:-$(date +%s)}"
  local model gpus_per_node instance_type timeout_minutes skip_reason
  model="$(jq -r '.model' <<<"$target")"
  gpus_per_node="$(jq -r '.gpusPerNode' <<<"$target")"
  instance_type="$(jq -r '.instanceType' <<<"$target")"
  timeout_minutes="$(jq -r '.timeoutMinutes' <<<"$target")"
  skip_reason="$(jq -r '.skipReason' <<<"$target")"

  log "=============================================================="
  log "${model} -> ${gpus_per_node}x${GPU} per node (${BYO_NODE_LABEL:-${instance_type:-<unmapped>}}); node count determined by estimator (attempt $((transient_failure_retry + 1))/$((MAX_RETRIES_FOR_TRANSIENT_FAILURE + 1)))"

  if [[ -n "$skip_reason" ]]; then
    log "SKIPPED: ${skip_reason}"
    record "$target" skipped "$skip_reason" 0 "" "" ""
    return 0
  fi

  if [[ -z "$instance_type" && -z "$BYO_NODE_LABEL" ]]; then
    local reason="no instance type mapped for ${gpus_per_node} ${GPU} GPU(s) per node"
    log "SKIPPED: ${reason}"
    record "$target" skipped "$reason" 0 "" "" ""
    return 0
  fi

  if [[ "$GLOBAL_DEADLINE_EPOCH" -gt 0 && "$(date +%s)" -ge "$GLOBAL_DEADLINE_EPOCH" ]]; then
    log "SKIPPED: run budget exhausted"
    record "$target" skipped "run budget exhausted before this model started" 0 "" "" ""
    return 0
  fi

  local ws ws_yaml="${WORKDIR}/workspace.yaml"
  ws="$(slugify "$model")"

  cat >"$ws_yaml" <<'EOF'
apiVersion: kaito.sh/v1beta1
kind: Workspace
metadata:
  name: placeholder
resource:
  instanceType: placeholder
  labelSelector:
    matchLabels:
      apps: placeholder
inference:
  preset:
    name: placeholder
EOF

  # strenv keeps every value a literal scalar, so config data can never inject YAML.
  if [[ -n "$BYO_NODE_LABEL" ]]; then
    # BYO: the nodes already exist, so the selector is the reservation label and
    # instanceType must be absent or the webhook rejects the Workspace.
    WS_NAME="$ws" PRESET_NAME="$model" \
      BYO_KEY="${BYO_NODE_LABEL%%=*}" BYO_VALUE="${BYO_NODE_LABEL#*=}" \
      yq -i '
        .metadata.name = strenv(WS_NAME) |
        del(.resource.instanceType) |
        .resource.labelSelector.matchLabels = {} |
        .resource.labelSelector.matchLabels[strenv(BYO_KEY)] = strenv(BYO_VALUE) |
        .inference.preset.name = strenv(PRESET_NAME)
      ' "$ws_yaml"
  else
    WS_NAME="$ws" INSTANCE_TYPE="$instance_type" PRESET_NAME="$model" \
      yq -i '
        .metadata.name = strenv(WS_NAME) |
        .resource.instanceType = strenv(INSTANCE_TYPE) |
        .resource.labelSelector.matchLabels.apps = strenv(WS_NAME) |
        .inference.preset.name = strenv(PRESET_NAME)
      ' "$ws_yaml"
  fi

  local artifact_dir="${ARTIFACT_DIR}/${ws}"
  mkdir -p "$artifact_dir"
  local storage_enabled storage_prepared=false
  configure_storage "$ws_yaml"
  cp "$ws_yaml" "${artifact_dir}/workspace-applied.yaml"

  local start_epoch
  start_epoch="$(date +%s)"

  # The validating webhook can be momentarily unreachable (controller rollout or
  # restart), which is transient and unrelated to the model under test.
  local applied=false attempt
  for attempt in $(seq 1 "$MAX_WORKSPACE_CREATION_ATTEMPTS"); do
    if kubectl apply -n "$NAMESPACE" -f "$ws_yaml" >"${artifact_dir}/apply.txt" 2>&1; then
      applied=true
      break
    fi
    if ! grep -qiE 'failed calling webhook|no endpoints available|connection refused|i/o timeout|EOF' "${artifact_dir}/apply.txt"; then
      break
    fi
    log "  webhook unreachable (attempt ${attempt}/${MAX_WORKSPACE_CREATION_ATTEMPTS}); retrying in 15s"
    sleep 15
  done

  if [[ "$applied" != true ]]; then
    local reason
    reason="$(tr '\n' ' ' <"${artifact_dir}/apply.txt" | cut -c1-500)"
    log "FAILED to create workspace: ${reason}"
    record "$target" failed "workspace admission rejected: ${reason}" \
      "$(($(date +%s) - start_epoch))" "" "" "$artifact_dir"
    teardown "$ws"
    return 0
  fi

  local deadline=$((start_epoch + timeout_minutes * 60))
  if [[ "$GLOBAL_DEADLINE_EPOCH" -gt 0 && "$deadline" -gt "$GLOBAL_DEADLINE_EPOCH" ]]; then
    deadline="$GLOBAL_DEADLINE_EPOCH"
  fi
  local resource_deadline=$((start_epoch + RESOURCE_READY_TIMEOUT_MINUTES * 60))

  local status="failed" actual_nodes="" peak_tpm=""
  local correctness_result="null"
  local reason="timed out waiting for WorkspaceSucceeded and BenchmarkCompleted"
  local ws_json="${WORKDIR}/ws.json"
  local stuck_reason="" stuck_since=0

  while [[ "$(date +%s)" -lt "$deadline" ]]; do
    if ! kubectl get workspace "$ws" -n "$NAMESPACE" -o json >"$ws_json" 2>/dev/null; then
      sleep "$POLL_INTERVAL_SECONDS"
      continue
    fi

    actual_nodes="$(jq -r '.status.targetNodeCount // "" | tostring' "$ws_json")"
    peak_tpm="$(jq -r '.status.performance.metrics.peakTokensPerMinute.value // ""' "$ws_json")"

    if [[ "$storage_enabled" == "true" && "$storage_prepared" != "true" &&
          "$(jq '.status.workerNodes // [] | length' "$ws_json")" -gt 0 ]]; then
      local storage_timeout=$((deadline - $(date +%s)))
      [[ "$storage_timeout" -le 600 ]] || storage_timeout=600
      if [[ "$storage_timeout" -le 0 ]] || ! prepare_streaming_storage "$ws_json" "$storage_timeout"; then
        reason="DACS preparation failed; see storage setup and pod diagnostics"
        break
      fi
      storage_prepared=true
    fi

    local succeeded_reason
    succeeded_reason="$(condition_of "$ws_json" WorkspaceSucceeded reason)"
    if [[ "$succeeded_reason" == "BenchmarkFailed" || "$succeeded_reason" == "workspaceFailed" ]]; then
      status="failed"
      reason="${succeeded_reason}: $(condition_of "$ws_json" WorkspaceSucceeded message)"
      break
    fi

    if [[ "$(condition_of "$ws_json" WorkspaceSucceeded status)" == "True" &&
          "$(condition_of "$ws_json" BenchmarkCompleted status)" == "True" ]]; then
      if benchmark_metrics_valid "$ws_json"; then
        status="passed"
        reason=""
        break
      else
        log "  BenchmarkCompleted=True; waiting for peak TPM status metric to propagate..."
      fi
    fi

    local resource_status
    resource_status="$(condition_of "$ws_json" ResourceReady status)"
    if [[ "$resource_status" != "True" && "$(date +%s)" -ge "$resource_deadline" ]]; then
      status="failed"
      reason="GPU nodes not ready within ${RESOURCE_READY_TIMEOUT_MINUTES}m (ResourceReady=${resource_status:-<none>}: $(condition_of "$ws_json" ResourceReady message))"
      local nodeclaim_reason
      nodeclaim_reason="$(nodeclaim_failure_reason "$ws")"
      if [[ -n "$nodeclaim_reason" ]]; then
        reason="${reason}; ${nodeclaim_reason}"
      fi
      break
    fi

    if [[ "$resource_status" == "True" ]]; then
      local transient_failure
      transient_failure="$(transient_failure_reason "$ws_json")"
      if [[ -n "$transient_failure" ]]; then
        status="retryable-failure"
        reason="$transient_failure"
        break
      fi
    fi

    local crash
    crash="$(pod_crash_reason "$ws")"
    if [[ -n "$crash" ]]; then
      status="failed"
      reason="inference pod crashing: ${crash}"
      break
    fi

    # Every terminal reason below needs a node to be meaningful: the pod is legitimately
    # Unschedulable for the minutes Karpenter spends provisioning one.
    local inference_status inference_reason
    inference_status="$(condition_of "$ws_json" InferenceReady status)"
    inference_reason="$(condition_of "$ws_json" InferenceReady reason)"
    if [[ "$resource_status" == "True" && "$inference_status" != "True" ]] &&
      is_terminal_inference_reason "$inference_reason"; then
      if [[ "$inference_reason" != "$stuck_reason" ]]; then
        stuck_reason="$inference_reason"
        stuck_since="$(date +%s)"
        log "  InferenceReady=${inference_reason}; failing in ${INFERENCE_FAILURE_GRACE_MINUTES}m unless it clears"
      elif [[ $(($(date +%s) - stuck_since)) -ge $((INFERENCE_FAILURE_GRACE_MINUTES * 60)) ]]; then
        status="failed"
        reason="${inference_reason}: $(condition_of "$ws_json" InferenceReady message)"
        break
      fi
    else
      stuck_reason=""
      stuck_since=0
    fi

    log "  waiting... resource=${resource_status} inference=${inference_status} benchmark=$(condition_of "$ws_json" BenchmarkCompleted status) estimatedNodes=${actual_nodes:-?} ($(( (deadline - $(date +%s)) / 60 ))m left)"
    sleep "$POLL_INTERVAL_SECONDS"
  done

  if [[ "$status" == "retryable-failure" ]]; then
    if [[ "$transient_failure_retry" -lt "$MAX_RETRIES_FOR_TRANSIENT_FAILURE" ]]; then
      log "RETRYABLE: ${reason}"
      print_diagnostics "$ws" 2>&1 |
        tee "${artifact_dir}/diagnostics-attempt-$((transient_failure_retry + 1)).log"
      teardown "$ws" "$storage_enabled"
      log "Retrying ${model} in ${TRANSIENT_FAILURE_RETRY_INTERVAL_SEC}s ($((transient_failure_retry + 1))/${MAX_RETRIES_FOR_TRANSIENT_FAILURE} retries used)..."
      sleep "$TRANSIENT_FAILURE_RETRY_INTERVAL_SEC"
      run_target "$target" "$((transient_failure_retry + 1))" "$overall_start_epoch"
      return 0
    fi
    status="failed"
    reason="transient failure persisted after ${MAX_RETRIES_FOR_TRANSIENT_FAILURE} retries: ${reason}"
  fi

  if [[ "$status" == "passed" ]] && ! validate_endpoints "$ws" "$model"; then
    status="failed"
    reason="$ENDPOINT_FAILURE"
  fi

  if [[ "$status" == "passed" && ! "$actual_nodes" =~ ^[1-9][0-9]*$ ]]; then
    status="failed"
    reason="Workspace reported an invalid targetNodeCount: ${actual_nodes:-<empty>}"
  fi

  if [[ "$status" == "passed" && "$storage_enabled" == "true" ]] &&
    ! { kubectl logs -n "$NAMESPACE" -l "kaito.sh/workspace=${ws}" --all-containers=true --tail=-1 --request-timeout=60s |
        grep -E 'Remote(Client|Cache)=[1-9][0-9]*' >/dev/null; }; then
    status="failed"
    reason="No positive native DACS read counters observed"
  fi

  if [[ "$status" == "passed" ]]; then
    log "  running bounded GSM8K correctness profile..."
    if run_gsm8k "$ws" "$model" "$instance_type" "$actual_nodes" "$artifact_dir"; then
      correctness_result="$(jq -c . "${artifact_dir}/gsm8k-summary.json")"
    else
      correctness_result="$(jq -c . "${artifact_dir}/gsm8k-summary.json" 2>/dev/null || printf 'null')"
      status="failed"
      reason="GSM8K correctness check failed: $(jq -r '.error // .status // "evaluator failed"' "${artifact_dir}/gsm8k-summary.json" 2>/dev/null || printf 'evaluator failed')"
    fi
  fi

  if [[ "$status" == "passed" ]]; then
    log "PASSED in $((($(date +%s) - start_epoch) / 60))m (peak TPM ${peak_tpm:-n/a}, GSM8K $(jq -r '.accuracy // "baseline pending"' <<<"$correctness_result"))"
    if [[ "$KEEP_SUCCESS_ARTIFACTS" != "true" ]]; then
      rm -rf "$artifact_dir"
      artifact_dir=""
    fi
  else
    # Re-read the latest conditions so the report carries the real blocking message.
    if kubectl get workspace "$ws" -n "$NAMESPACE" -o json >"$ws_json" 2>/dev/null; then
      local resource_msg
      resource_msg="$(condition_of "$ws_json" ResourceReady message)"
      if [[ "$reason" == timed\ out* && -n "$resource_msg" ]]; then
        reason="${reason} (ResourceReady: ${resource_msg})"
      fi
    fi
    log "FAILED: ${reason}"
    print_diagnostics "$ws" 2>&1 | tee "${artifact_dir}/diagnostics.log"
  fi

  record "$target" "$status" "$reason" "$(($(date +%s) - overall_start_epoch))" \
    "$actual_nodes" "$peak_tpm" "$artifact_dir" "$correctness_result" \
    "$(collect_timings "$ws")" "$transient_failure_retry"
  teardown "$ws" "$storage_enabled"
  return 0
}

prepare_benchmark_environment
write_summary summary-header --gpu "$GPU"

for i in $(seq 0 "$((TARGET_COUNT - 1))"); do
  run_target "$(jq -c ".[${i}]" "$targets_file")"
done

jq -s '.' "$results_file" >"$RESULTS_FILE"
write_summary summary-footer --results "$RESULTS_FILE"
log "Wrote $(jq 'length' "$RESULTS_FILE") result(s) to ${RESULTS_FILE}"
jq -r '.[] | "  \(.status | ascii_upcase)\t\(.model)\testimatedNodes=\(if .actualNodes == "" then "n/a" else .actualNodes end)\t\(.gpusPerNode)x\(.gpu)/node"' "$RESULTS_FILE"

# Exit non-zero only after every model has run, so the pool job turns red on its
# own instead of relying on the aggregate report job (which a cancelled or
# declined run never reaches).
FAILED_COUNT="$(jq '[.[] | select(.status == "failed")] | length' "$RESULTS_FILE")"
if [[ "$FAILED_COUNT" -gt 0 ]]; then
  log "${FAILED_COUNT} of ${TARGET_COUNT} target(s) failed in the ${GPU} pool:"
  jq -r '.[] | select(.status == "failed")
    | "  - \(.model) on \(.gpusPerNode)x\(.gpu)/node, estimated nodes \(if .actualNodes == "" then "n/a" else .actualNodes end) (\(.instanceType)): \(.reason)"' "$RESULTS_FILE"
  exit 1
fi
