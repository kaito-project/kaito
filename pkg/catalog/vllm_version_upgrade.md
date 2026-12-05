# Upgrading the vLLM Version

This is the maintainer runbook for bumping the vLLM engine version baked into the
KAITO preset base image. A vLLM bump touches more than one file: the pinned
dependency, the generated base image metadata, the supported-architecture allowlist, the
parser mappings, and several engine-argument overrides. Work through every step
below — skipping one usually surfaces later as a pod that crash-loops at engine
init or a model that silently gets the wrong parser.

---

## 1. Bump the pinned dependencies

- [`presets/workspace/dependencies/requirements.txt`](../../presets/workspace/dependencies/requirements.txt) — change `vllm==<old>` to `vllm==<new>`. This is the source of truth; the GPU Dockerfile installs the CUDA 13.0 stack from PyPI and the PyTorch cu130 index, plus the hash-pinned local compatibility wheels described below.
- Re-pin the dependent stack in the same file when the new vLLM requires it: `torch`, `transformers`, `lmcache`, etc.
- For the CPU image, move `FROM vllm/vllm-openai-cpu:v<new>-x86_64` in [`docker/presets/models/cpu/Dockerfile`](../../docker/presets/models/cpu/Dockerfile) to the same version.

## 2. Regenerate the base image metadata

There is no image tag to bump; see
[`docs/preset-image-building-process.md`](../../docs/preset-image-building-process.md).
Regenerate the recorded engine versions:

```bash
make generate-base-image-metadata   # writes the two files below
make verify-base-image-metadata     # must pass (checks that they are up to date)
```

- [`pkg/catalog/base_images.yaml`](base_images.yaml)
- [`charts/kaito/workspace/templates/base-images-configmap.yaml`](../../charts/kaito/workspace/templates/base-images-configmap.yaml)

Describe the runtime change in the pull request so it reaches the release notes.

## 3. Regenerate the supported-architecture allowlist

[`pkg/catalog/vllm_model_arch_list.txt`](vllm_model_arch_list.txt)
is the set of architectures KAITO will register (embedded via `go:embed` in
`vllm_model_arch_list.go`). vLLM adds/removes architectures every release, so
regenerate it against the **new** base image:

```bash
BASE_IMAGE=<image built from this change> ./hack/generate_vllm_arch_list.sh
```

The script runs `list_supported_llm_archs.py` inside that image. The default
image does not exist before the change merges. Commit the diff.

> Architectures dropped by the new vLLM (moved to `_PREVIOUSLY_SUPPORTED_MODELS`)
> will disappear from the list. If any onboarded catalog model uses such an
> architecture, that model must be removed or its arch pinned to an older image.

## 4. Sync the parser mappings

vLLM's reasoning and tool-call parser registries change across releases (parsers
added, renamed, or removed). Reconcile the four maps in
[`pkg/catalog/hfgen/generator.go`](hfgen/generator.go)
against the authoritative registries for the **new** version:

- Reasoning: `vllm/reasoning/__init__.py` → `_REASONING_PARSERS_TO_REGISTER`
- Tool call: `vllm/tool_parsers/__init__.py` → `_TOOL_PARSERS_TO_REGISTER`

Fetch them pinned to the tag, e.g.
`https://raw.githubusercontent.com/vllm-project/vllm/v<new>/vllm/reasoning/__init__.py`.

Maps to reconcile:

| Map | Keyed by | Value must be… |
| --- | --- | --- |
| `reasoningParserModeNamePrefixMap` | lowercased, org-stripped model-name prefix | a registered reasoning parser name |
| `reasoningParserArchMap` | architecture name | a registered reasoning parser name |
| `toolCallParserModeNamePrefixMap` | lowercased, org-stripped model-name prefix | a registered tool parser name |
| `toolCallParserArchMap` | architecture name | a registered tool parser name |

Checklist:

1. **Every non-empty VALUE** in all four maps must still be a registered parser
  name. An empty name-prefix value intentionally falls through to the architecture
  map. A value that vLLM removed/renamed → the pod fails at engine init with an
  invalid `--reasoning-parser` / `--tool-call-parser`.
2. **Name-prefix takes precedence over the arch map** (name is matched first,
   then arch as a fallback). A too-broad prefix key can shadow an onboarded
   model and give it the wrong parser — prefer specific prefixes.
3. Add mappings for newly-supported architectures you intend to onboard. Use the
   vLLM model registry (`vllm/model_executor/models/registry.py`) for the exact
   architecture names, and the model's vLLM recipe (`https://recipes.vllm.ai/`)
   for the correct `--reasoning-parser` / `--tool-call-parser` values.
4. Map keys in the `…ModeNamePrefixMap`s must be lowercase
   (`TestReasoningParserMap` / `TestToolCallParserMap` enforce this).

## 5. Re-validate the fragile integrations

These have historically broken across vLLM bumps — smoke-test the code path, not
just the import:

- **DeepGEMM** (FP8 block-quant models: DeepSeek-V4/V3.2, GLM MoE DSA): requires a
  runtime CUDA toolkit + `VLLM_USE_DEEP_GEMM=1`. The default JIT backend and the
  set of kernels it needs (nvcc vs NVRTC) can change.
- **FlashInfer** (JIT kernels for sampling, RoPE, allreduce fusion): needs nvcc at
  runtime; KAITO disables the sampler + the allreduce-RMS fusion to avoid it.
- **LMCache** (CPU KV offload): API and the abort-path bug both shift between
  versions; KAITO disables it for hybrid-KV / MIG models.
- **guidellm** (startup benchmark): its `BenchmarkGenerativeTextArgs` API changed
  across releases — verify `benchmark_entrypoint.py` still constructs it.

## 6. Test and validate

```bash
make fmt vet lint unit-test          # Go: includes generator + model tests
make verify-base-image-metadata      # generated base image metadata is up to date
ruff check --output-format=github .  # Python
ruff format --check .
make inference-api-e2e               # Python inference wrapper tests
```

Then deploy at least one small preset model on the new base image and confirm it
reaches `Ready` and answers a chat completion.

---

## File reference

| Concern | File |
| --- | --- |
| Pinned vLLM version + deps | [`presets/workspace/dependencies/requirements.txt`](../../presets/workspace/dependencies/requirements.txt) |
| Base image build | [`docker/presets/models/tfs/Dockerfile`](../../docker/presets/models/tfs/Dockerfile) |
| Generated `runtimeVersion` | [`pkg/catalog/base_images.yaml`](base_images.yaml) |
| Generated `runtimeVersion` for cluster users | [`charts/kaito/workspace/templates/base-images-configmap.yaml`](../../charts/kaito/workspace/templates/base-images-configmap.yaml) |
| Supported-arch allowlist | [`pkg/catalog/vllm_model_arch_list.txt`](vllm_model_arch_list.txt) |
| Arch-list generator | [`hack/generate_vllm_arch_list.sh`](../../hack/generate_vllm_arch_list.sh) |
| Parser maps + engine-arg overrides | [`pkg/catalog/hfgen/generator.go`](hfgen/generator.go) |
| Controller-side engine args | [`pkg/model/interface.go`](../../pkg/model/interface.go) |
| Runtime wrapper / defaults | [`presets/workspace/inference/vllm/inference_api.py`](../../presets/workspace/inference/vllm/inference_api.py) |
| Image build details | [`docs/preset-image-building-process.md`](../../docs/preset-image-building-process.md) |
| Model onboarding | [`pkg/catalog/model_catalog.md`](model_catalog.md) |

## GPU vLLM 0.34.0 / CUDA 13.0

The GPU image uses Python 3.12 on Debian bookworm (Linux amd64), vLLM 0.34.0,
PyTorch 2.14.0 (cu130), and LMCache 0.5.9. **NVIDIA driver 580 or newer is
required on every GPU node.** Check node drivers before rolling out this image;
the operator does not upgrade drivers. CUDA 13 no longer supports Volta (SM70).
The independently versioned CPU image remains on vLLM 0.32.0.
The GPU base-image catalog version is 0.8.0. Build that tag locally, without
publishing it, using:

```sh
make docker-build-kaito-base REGISTRY=andyzhangx KAITO_BASE_IMG_TAG=0.8.0 OUTPUT_TYPE=type=docker
```

The runtime DeepGEMM toolkit provisioner now installs CUDA 13.0 into
`/opt/kaito/cuda/130`. The old `/opt/kaito/cuda/129` cache is not reused or removed.
A user-specified CUDA home must also contain a CUDA 13.0 toolkit.

### Compatibility wheels

`docker/presets/models/tfs/prepare_cuda13_wheels.py` downloads immutable,
SHA256-verified upstream wheels and creates three locally versioned wheels:

- `lmcache==0.5.9+kaito.1`: replaces the stale OTel API/Prometheus version caps
  with the tested exact 1.45.1 / 0.66b1 family required by vLLM 0.34.0. The
  upstream 0.5.9 wheel already targets torch 2.14.0 / CUDA 13.0; its native
  payload is preserved byte-for-byte. Upstream build definition:
  <https://github.com/LMCache/LMCache/blob/1f3b3a4732d912fb91d93828f83f2e374a234671/pyproject.toml>.
- `nixl==1.5.2+kaito.1`: removes only the dispatcher's unconditional CUDA-12
  dependency. The matching `nixl-cu13==1.5.2` dependency remains and is resolved
  normally. No CUDA-12 NIXL or runtime wheel is installed.

- `decord==0.6.0+kaito.1`: corrects its internal WHEEL tag from CPython 3.6
  to the published filename's `py3-none-manylinux2010_x86_64`. Its library is
  loaded via ctypes, not a CPython extension. Without this correction, pip 26's
  platform validation rejects the otherwise importable wheel on Python 3.12.
  Native and Python payloads are unchanged; the image check imports decord.

All patches fail on unexpected upstream hashes/metadata and regenerate wheel
RECORD hashes. They do not use resolver overrides or `--no-deps`. Installed
metadata identifies the local versions and `pip check` is mandatory. Remove
these patches when upstream publishes equivalent compatible metadata.

The Docker build runs `check_cuda13_stack.py`: verifies package versions/CUDA
major, bitsandbytes' CUDA-13 library, and LMCache's actual OTel logging,
Prometheus counter/histogram/gauge, external/native metric-reader hook, and
tracing adapters. This is a no-GPU compatibility check, **not** an inference or
KV-transfer test. Run GPU CI for LMCacheMPConnector/server, NIXL prefill/decode,
DeepGEMM JIT, quantized inference, and multi-node operation before release.

NVIDIA's CUTLASS DSL package intentionally declares both cu12 and cu13 compiler
payloads (cu13 is an extra); those are not CUDA runtime/NIXL libraries. Do not
strip declared compiler dependencies with `--no-deps`. The transitive
`pynvvideocodec` wheel also bundles a CUDA 12.3 runtime and a renamed driver
library; these were not loaded by the no-GPU native-import checks. Do not infer
that every file in the image belongs to CUDA 13 from the selected stack versions.

The architecture allowlist is regenerated from the installed vLLM 0.34.0
registry (426 entries); all existing reasoning/tool parser mapping values remain
registered. These checks do not replace GPU model validation. Before release,
build the actual `python:3.12-slim-bookworm` image and run the GPU checks above:
the development-host package installation and no-GPU checks are not proof of a
successful Docker build or inference run.

Reproduce wheel tests and the complete resolver check from the repository root:

```bash
python docker/presets/models/tfs/prepare_cuda13_wheels.py /tmp/kaito-cu130-wheels
python -m unittest discover -s docker/presets/models/tfs -p 'test_prepare_cuda13_wheels.py'
uv pip compile presets/workspace/dependencies/requirements.txt \
  --python-version 3.12 --python-platform x86_64-manylinux_2_36 \
  --torch-backend cu130 --index-strategy unsafe-best-match \
  --extra-index-url https://download.pytorch.org/whl/cu130 \
  --find-links /tmp/kaito-cu130-wheels -o /tmp/kaito-cu130-resolved.txt
```
