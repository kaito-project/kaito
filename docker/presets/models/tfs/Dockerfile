# syntax=docker/dockerfile:1
# Keep the host compiler/glibc baseline stable for CUDA runtime JIT compilation.
# The supported wheel target is Python 3.12, Debian bookworm, Linux amd64.
FROM python:3.12-slim-bookworm AS dependencies

ARG MODEL_TYPE

# https://docs.ray.io/en/latest/cluster/usage-stats.html
ENV RAY_USAGE_STATS_ENABLED="1"

RUN pip3 install --no-cache-dir --upgrade pip && \
    rm -f /usr/local/lib/python3.12/site-packages/pip/_vendor/bom.cdx.json

# Set the working directory
WORKDIR /workspace

# Required for torch.compile
RUN apt-get update -y && apt upgrade -y && \
    if dpkg -s libssl3t64 >/dev/null 2>&1; then \
        apt-get install --only-upgrade --no-install-recommends -y openssl libssl3t64 openssl-provider-legacy; \
    elif dpkg -s libssl3 >/dev/null 2>&1; then \
        apt-get install --only-upgrade --no-install-recommends -y openssl libssl3; \
    else \
        apt-get install --only-upgrade --no-install-recommends -y openssl; \
    fi && \
    apt-get install --no-install-recommends -y curl gcc g++ libc-dev perl libglib2.0-0 libgl1 libsm6 libxext6 libxrender1 && \
    apt-get install --only-upgrade --no-install-recommends -y libsasl2-2 libsasl2-modules-db && \
    apt-get clean && rm -rf /var/lib/apt/lists/*

FROM dependencies AS base

ARG UV_VERSION=0.13.4

COPY presets/workspace/dependencies/requirements.txt /workspace/requirements.txt

# vLLM 0.34 / torch 2.14 / LMCache 0.5.9 use CUDA 13.0 (NVIDIA driver 580+).
# Prepare hash-pinned, tested compatibility wheels; resolve ALL dependencies.
RUN --mount=type=cache,target=/root/.cache/pip \
    --mount=type=bind,source=docker/presets/models/tfs/prune_virtualenv_seed_wheels.py,target=/tmp/prune_virtualenv_seed_wheels.py \
    --mount=type=bind,source=docker/presets/models/tfs/prepare_cuda13_wheels.py,target=/tmp/prepare_cuda13_wheels.py \
    --mount=type=bind,source=docker/presets/models/tfs/check_cuda13_stack.py,target=/tmp/check_cuda13_stack.py \
    pip3 install --no-cache-dir "uv==${UV_VERSION}" && \
    python3 /tmp/prepare_cuda13_wheels.py /tmp/cuda13-wheels && \
    uv pip install --system -q -r /workspace/requirements.txt \
        --torch-backend=cu130 \
        --index-strategy unsafe-best-match \
        --extra-index-url https://download.pytorch.org/whl/cu130 \
        --find-links /tmp/cuda13-wheels && \
    pip3 check && \
    python3 /tmp/check_cuda13_stack.py && \
    rm -rf /tmp/cuda13-wheels && \
    pip3 uninstall -y uv && \
    : "Drop files that are unused at runtime: Ray's Java worker jars (KAITO only runs" \
      "Python Ray workers), virtualenv seed wheels for other Python versions, and" \
      "uv's download cache. Fail if the Ray layout changes so this is revisited." && \
    RAY_JARS="$(python3 -c 'import os, ray; print(os.path.join(os.path.dirname(ray.__file__), "jars"))')" && \
    test -d "${RAY_JARS}" && rm -rf "${RAY_JARS}" && \
    python3 /tmp/prune_virtualenv_seed_wheels.py && \
    if [ -d /root/.cache/uv ]; then rm -rf /root/.cache/uv; fi && \
    test ! -e /root/.cache/uv

# 1. Huggingface transformers
COPY presets/workspace/inference/${MODEL_TYPE}/inference_api.py \
    presets/workspace/tuning/${MODEL_TYPE}/cli.py \
    presets/workspace/tuning/${MODEL_TYPE}/fine_tuning.py \
    presets/workspace/tuning/${MODEL_TYPE}/parser.py \
    presets/workspace/tuning/${MODEL_TYPE}/dataset.py \
    presets/workspace/tuning/${MODEL_TYPE}/metrics/metrics_server.py \
    /workspace/tfs/

# 2. vLLM
COPY presets/workspace/inference/vllm/inference_api.py \
    presets/workspace/inference/vllm/kaito_inference_config.py \
    presets/workspace/inference/vllm/lmcache_server.py \
    presets/workspace/inference/vllm/vllm_kv_transfer.py \
    presets/workspace/inference/vllm/multi-node-health-check.py \
    presets/workspace/inference/vllm/list_supported_llm_archs.py \
    presets/workspace/inference/vllm/benchmark_entrypoint.py \
    presets/workspace/inference/vllm/benchmark_control.py \
    presets/workspace/inference/vllm/rate_limit.py \
    presets/workspace/inference/vllm/export_sas_token_for_streaming.sh \
    /workspace/vllm/
# Temporary upstream workarounds imported by inference_api.py (delete with the
# module once the referenced fixes land).
COPY presets/workspace/inference/vllm/_workarounds/ /workspace/vllm/_workarounds/

RUN chmod +x /workspace/vllm/export_sas_token_for_streaming.sh

# Runtime CUDA toolkit provisioner. Invoked by the cuda-toolkit-provisioner init
# container for models that require DeepGEMM (nvcc JIT), to install cuda-toolkit-13-0
# into a node hostPath for runtimes that JIT-compile with nvcc.
COPY docker/presets/models/tfs/cuda-provision.sh /workspace/cuda-provision.sh
RUN chmod +x /workspace/cuda-provision.sh

RUN VLLM_VERSION=$(grep 'vllm==' /workspace/requirements.txt | cut -d'=' -f3) && \
    curl --fail -o /workspace/vllm/multi-node-serving.sh \
    https://raw.githubusercontent.com/vllm-project/vllm/refs/tags/v${VLLM_VERSION}/examples/ray_serving/multi-node-serving.sh && \
    chmod +x /workspace/vllm/multi-node-serving.sh

# Chat template
ADD presets/workspace/inference/chat_templates /workspace/chat_templates

RUN ln -s /workspace/weights /workspace/tfs/weights && \
    ln -s /workspace/weights /workspace/vllm/weights

# Declared last: a build argument is part of the cache key of every later RUN,
# so declaring it earlier would rebuild the dependency layers for each version.
ARG VERSION
RUN echo $VERSION > /workspace/version.txt
