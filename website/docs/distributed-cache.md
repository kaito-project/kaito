---
title: Distributed Cache
---

This document explains how to enable distributed caching for model weights and KV cache in KAITO using a pluggable cache provider.

KAITO ships the cache **framework**, a DACS provider and a `noop` reference provider.
The DACS controller can be installed with the optional workspace Helm subchart
or managed separately. Additional providers implement the `cache.Provider` interface (see
[Implementing a provider](#implementing-a-provider)).

## Overview

The distributed cache integration accelerates model loading and enables KV cache sharing across inference pods. It supports two independent caching concerns:

- **Model Weights** — Caches model files in a distributed cache, avoiding repeated downloads from blob storage. Providers hook the model load path, so existing model loading code works unchanged.
- **KV Cache** — Shares attention KV cache between inference pods for prefill/decode disaggregation or prompt cache sharing.

Each concern is independently configurable with its own provider and mode.

## Prerequisites

1. **KAITO** built with a cache provider linked in and the `distributedCache` feature gate enabled
2. Any cluster-side infrastructure the provider requires (see the provider's own documentation)

## Installation

### 1. Install the cache backend

Enable bundled DACS with `dacs.enabled=true` and
`cache.providers.dacs.cache.namespace=""`; see the
[workspace chart README](https://github.com/kaito-project/kaito/blob/main/charts/kaito/workspace/README.md#dacs-cache-configuration)
for the pinned snapshot and disk-preparation requirements.

Alternatively, install the pinned released chart separately before KAITO,
leaving `dacs.enabled=false`:

```bash
helm show crds oci://mcr.microsoft.com/dacs/helmchart/dacs --version 0.1.0 |
  kubectl apply -f -
kubectl wait --for=condition=Established --timeout=120s crd/caches.storage.azure.com
helm upgrade --install dacs oci://mcr.microsoft.com/dacs/helmchart/dacs \
  --version 0.1.0 --namespace kube-system --create-namespace \
  --set cacheServerPrereq.enabled=true --wait --timeout 15m
```

Provision dedicated NVMe cache nodes labeled `dacs.azure.com/processing-unit=cpu`
first. Disk preparation can format unused NVMe devices. KAITO's local CSI
DaemonSet excludes these labeled nodes; do not relabel nodes with existing
storage. The DACS prerequisite and KAITO Cache selectors must stay aligned.
If DACS is already managed by the cluster, reuse that installation instead of
installing another controller. For prepared storage, disable
`cacheServerPrereq.enabled` in the separate DACS release, or
`dacs.cacheServerPrereq.enabled` when bundled.

The `cache.providers.dacs.enabled` workspace value controls provider configuration,
not backend installation. Other providers still need to be linked into KAITO.

### 2. Configure KAITO

Enable the distributed cache feature gate and add your provider's configuration in your Helm values:

```yaml
featureGates:
  distributedCache: true

cache:
  providers:
    dacs:
      enabled: true
      discoveryEndpoint: ""  # Auto-discovered from Cache CR status if empty
      clientImage: "mcr.microsoft.com/dacs/runai-dacs-client:v0.1.0"
```

Install or upgrade KAITO:

```bash
helm upgrade --install kaito charts/kaito/workspace -f values.yaml
```

### Implementing a provider

A cache provider implements the `cache.Provider` interface and registers itself with KAITO's provider registry. To add one:

1. Create a package (e.g. `pkg/cache/<name>/`) with a type that satisfies `cache.Provider` (see `pkg/cache/noop/provider.go` for a minimal reference).
2. Register it by calling `cache.Register(...)` in `cmd/workspace/main.go` (as is done for the `noop` provider), gating it on the `distributedCache` feature gate and any provider-specific configuration.
3. Optionally register conformance expectations via `init()` so the provider is exercised by the registry-driven conformance and e2e suites.
4. Optionally implement `cache.PodApplicabilityChecker` if the cache only engages under specific conditions (see [Provider-declared applicability](#provider-declared-applicability)).

Because registration happens at compile time, "installing" a provider means building KAITO with that provider package linked in — there is no runtime plugin mechanism.

## Workspace Configuration

### Cluster-Level Default Attachment

When `featureGates.distributedCache=true` and DACS is enabled, KAITO automatically attaches DACS in `Opportunistic` mode to streaming `Workspace` and `InferenceSet` workloads—no per-workload annotation or ConfigMap is required. Non-streaming workloads are skipped automatically.

To customize or disable the cluster default in Helm values:

```yaml
cache:
  defaultAttachment:
    modelWeights:
      provider: dacs          # Set to "" to disable cluster-wide default
      mode: Opportunistic
```

### Per-Workload Override (`kaito.sh/cache-config`)

To override the cluster default for a specific `Workspace` (or `InferenceSet` template)—for example, to opt out (`mode: Disabled`), enforce `mode: Required`, or select custom parameters/providers—create a same-namespace `ConfigMap` with `data["cache.yaml"]` and reference it with the `kaito.sh/cache-config` annotation:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: cache-override
data:
  cache.yaml: |
    modelWeights:
      provider: dacs
      mode: Disabled
---
apiVersion: kaito.sh/v1beta1
kind: Workspace
metadata:
  name: phi-4-no-cache
  annotations:
    kaito.sh/cache-config: cache-override
resource:
  instanceType: "Standard_NC24ads_A100_v4"
  labelSelector:
    matchLabels:
      apps: phi-4
inference:
  preset:
    name: "microsoft/phi-4"
```

Precedence: `kaito.sh/cache-config` annotation > `cache.defaultAttachment.modelWeights` > disabled (`provider: ""`).

### Cache Modes

Each concern supports three modes:

| Mode | Behavior |
|------|----------|
| `Required` | Block pod deployment until cache infrastructure is ready. |
| `Opportunistic` | Use cache if available; proceed without it otherwise (default). |
| `Disabled` | Opt out of caching for this concern. |

Concerns can be configured independently in `cache.yaml`:

```yaml
modelWeights:
  provider: dacs
  mode: Required
kvCache:
  provider: <kv-provider>
  mode: Opportunistic
```

## How It Works

### Model Weights Caching

When model weight caching is enabled, KAITO renders the inference workload, asks the selected provider whether it applies (see [Provider-declared applicability](#provider-declared-applicability)), and if so applies the provider's pod mutations (labels, env vars, volumes, volume mounts, init containers). Reads then go through the provider's cache layer — cache hits are served from the cache, misses fall through to blob storage and are cached for subsequent requests.

### Provider-declared applicability

The framework does **not** hardcode when a cache applies. A provider may implement the optional `cache.PodApplicabilityChecker` interface and inspect the fully-rendered workload (the `StatefulSet`) to decide whether its cache can actually engage. This avoids silent no-op injection — and, in `Required` mode, avoids blocking on a cache that could never take effect. Providers that don't implement it are always considered applicable.

Applicability is entirely provider-specific. For example, a streaming provider that hooks a model streamer's read path (e.g. `--load-format=runai_streamer` with an `az://` model path) would return `false` for a workload using the default download path, since nothing would consume its cache library; a mount-based provider (FUSE/PVC) might apply unconditionally.

### Cache Readiness Conditions

KAITO reports cache status through the `ModelCacheReady` and `KVCacheReady` workspace conditions:

```bash
kubectl get workspace <name> -o jsonpath='{.status.conditions[?(@.type=="ModelCacheReady")]}'
```

:::note What "ready" means
These conditions mean two things are both true: (1) the provider reports that its cache **backend** infrastructure is available and reachable, **and** (2) KAITO has actually **injected** the provider's cache mutations (labels/env/volumes) into the rendered inference pod. A condition is only reported `True` once both hold; if the backend is ready but the provider is not applicable to the workload (see [Provider-declared applicability](#provider-declared-applicability)) or nothing was injected into the pod, the condition is reported `False`.

They do **not** guarantee that this workspace's specific model weights have already been warmed into the cache. As a result, a workspace can show `ModelCacheReady=True` while the first model load is still a cache **miss**. This is expected and harmless: a miss transparently falls through to blob storage and populates the cache, so subsequent loads are served from the cache. In `Required` mode, deployment is unblocked once the cache backend is ready, not once the model is fully warmed.
:::

### KV Cache Sharing

When KV caching is enabled, KAITO applies the provider's KV-cache mutations to the pod (for example, a KV connector configuration and any labels/volumes the provider needs). The specifics are provider-defined and returned through the provider's `PodMutations` for the KV cache concern.

## Architecture

```
┌──────────────────────────────────────────────────────────┐
│  Inference Pod                                            │
│                                                           │
│  ┌─────────────────────────────────────────────────────┐ │
│  │ Main Container (vLLM)                                │ │
│  │ reads model weights via the provider's cache client  │ │
│  └──────────────────────────┬──────────────────────────┘ │
│                             │                             │
└─────────────────────────────┼─────────────────────────────┘
                              │ (reads via provider)
                              ▼
              ┌───────────────────────────────┐
              │  Cache Provider backend        │
              │  Fast path: cached blocks      │
              └───────────────┬───────────────┘
                              │ (cache miss)
                              ▼
              ┌───────────────────────────────┐
              │  Blob Storage                  │
              │  (source of truth)             │
              └───────────────────────────────┘
```

## AI Runway Interoperability

When used with [AI Runway](https://github.com/Azure/airunway), the cache configuration flows through the AI Runway controller:

1. AI Runway detects cache configuration in the InferencePool spec
2. AI Runway resolves provider-specific config and writes it to `status.cache.kvCache`
3. KAITO reads the resolved config and applies pod mutations

This allows AI Runway to manage fleet-level cache policies while KAITO handles per-pod injection.

## Troubleshooting

### Cache not ready

If your Workspace is stuck with condition `ModelCacheReady=False`:

1. Confirm the provider is installed and registered, and check the provider's own backend/readiness resources.
2. If using `Opportunistic` mode, the workspace will proceed without cache. Investigate why the cache infrastructure isn't ready.
3. Check the condition's `message`: the backend may be ready but the condition can still be `False` because the cache was not injected into the inference pod — e.g. the provider is not applicable to this workload (see [Provider-declared applicability](#provider-declared-applicability)) or the pod has not been rendered yet. Inspect the StatefulSet's pod template for the provider's expected labels/env.

### Model loading errors

If the inference pod fails to load the model:

1. Verify the provider injected its expected env vars/volumes into the pod.
2. Confirm the source (blob) storage endpoint is accessible with the pod's credentials.
3. Check the provider's own logs for injection or connection errors.

### Feature gate not active

If `cache` spec is ignored, ensure the feature gate is enabled:

```bash
kubectl get deploy -n kaito-workspace -o yaml | grep feature-gates
```

The output should include `distributedCache=true`.

## Configuration Reference

| Helm Value | Description | Default |
|---|---|---|
| `featureGates.distributedCache` | Enable the distributed cache feature | `false` |
| `cache.defaultAttachment.modelWeights.provider` | Cluster-level default model-weights cache provider for unannotated Workspaces (`""` disables) | `"dacs"` |
| `cache.defaultAttachment.modelWeights.mode` | Mode for the cluster-level default model-weights attachment (`Opportunistic` or `Required`) | `"Opportunistic"` |
| `cache.providers` | Per-provider configuration map (`cache.providers.<name>.*`). Provider-specific; see the provider's docs. | `{}` |
| `cache.providers.dacs.enabled` | Register the DACS provider | `true` |
| `cache.providers.dacs.discoveryEndpoint` | DACS cache server discovery URL (auto-discovered if empty) | `""` |
| `cache.providers.dacs.clientImage` | OCI image bundling the DACS client libraries (mounted into inference pods) | `"mcr.microsoft.com/dacs/runai-dacs-client:v0.1.0"` |
| `cache.providers.dacs.blobEndpoint` | Azure Blob Storage endpoint (for prewarm Jobs) | `""` |
| `cache.providers.dacs.blobContainer` | Blob container for model storage | `kaito-models` |
| `cache.providers.dacs.blobPrefix` | Path prefix within the container | `kaito-models` |
| `cache.providers.dacs.prewarmImage` | Image for prewarm Jobs | `""` |

:::warning glibc compatibility
The DACS client libraries (`libStorageDirect.so`) bundled in `cache.providers.dacs.clientImage`
are built against **glibc 2.35** (`manylinux_2_35`). Any inference/base image that consumes the
cache **must be glibc 2.35 or newer (Ubuntu 22.04+)**. On an older base the runai model streamer
will fail to load the library at runtime.
:::
