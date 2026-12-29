# KAITO Workspace Helm Chart

## Install

Enable the optional DACS subchart as described below, reuse a separately managed
DACS installation, or disable integration with
`--set cache.providers.dacs.enabled=false` when it is not needed.

```bash
export REGISTRY=mcr.microsoft.com/aks/kaito
export IMG_NAME=workspace
export IMG_TAG=0.13.0
helm install workspace ./charts/kaito/workspace  \
--set image.repository=${REGISTRY}/${IMG_NAME} --set image.tag=${IMG_TAG} \
--namespace kaito-workspace --create-namespace
```

Between releases the default base image tags do not exist yet. Set
`baseImageRegistry`, `baseImageTag` and `baseCPUImageTag` as described in
[the base image process](../../../docs/preset-image-building-process.md).

## Values

| Key                                            | Type   | Default                                                  | Description                                                   |
|------------------------------------------------|--------|----------------------------------------------------------|---------------------------------------------------------------|
| affinity                                       | object | `{}`                                                     | Pod affinity rules.                                           |
| commonLabels                                   | object | `{}`                                                     | Override generated resource metadata labels; does not configure subcharts. |
| image.pullPolicy                               | string | `"IfNotPresent"`                                         | Allowed values: `Always`, `IfNotPresent`, `Never`.            |
| image.repository                               | string | `mcr.microsoft.com/aks/kaito/workspace`                  | Controller image repository.                                  |
| image.tag                                      | string | `"0.13.0"`                                               | Controller image tag.                                         |
| imagePullSecrets                               | list   | `[]`                                                     | List of image pull secret references (`[{name: <secret>}]`).  |
| nodeSelector                                   | object | `{"kubernetes.io/os": "linux"}`                          | Controller pod node selector.                                 |
| podAnnotations                                 | object | `{}`                                                     | Extra annotations added to the controller pod.                |
| podTemplateLabels                              | object | `{}`                                                     | Extra labels added to workspace controller and NVIDIA device-plugin pods, without changing selectors. The device plugin's fixed `name` label takes precedence. |
| podSecurityContext.runAsUser                   | int    | `1000`                                                   | UID the controller runs as. Must be non-zero (runAsNonRoot).  |
| podSecurityContext.runAsGroup                  | int    | `1000`                                                   | GID the controller runs as.                                   |
| podSecurityContext.runAsNonRoot                | bool   | `true`                                                   | Allowed values: `true`, `false`. Must stay `true` on restricted PSS clusters. |
| podSecurityContext.seccompProfile.type         | string | `"RuntimeDefault"`                                       | Allowed values: `RuntimeDefault`, `Localhost`, `Unconfined`.  |
| presetRegistryName                             | string | `"mcr.microsoft.com/aks/kaito"`                          | Registry used to pull preset inference/tuning images.         |
| baseImageRegistry                              | string | `""`                                                     | Registry of the `kaito-base` and `kaito-base-cpu` images. Defaults to `presetRegistryName`. |
| baseImageTag                                   | string | `""`                                                     | Tag of the `kaito-base` image. Defaults to the chart `appVersion`. |
| baseCPUImageTag                                | string | `""`                                                     | Tag of the `kaito-base-cpu` image. Defaults to the chart `appVersion`. |
| replicaCount                                   | int    | `1`                                                      | Controller replicas. Non-negative integer; leader election enables HA when >1. |
| deploymentStrategy.rollingUpdate.maxUnavailable| int / string | `1`                                                | Integer or percentage string (e.g. `"50%"`) per Kubernetes rolling update semantics. |
| resources.limits.cpu                           | string | `"500m"`                                                 | Kubernetes CPU quantity.                                      |
| resources.limits.memory                        | string | `"128Mi"`                                                | Kubernetes memory quantity.                                   |
| resources.requests.cpu                         | string | `"10m"`                                                  | Kubernetes CPU quantity.                                      |
| resources.requests.memory                      | string | `"64Mi"`                                                 | Kubernetes memory quantity.                                   |
| securityContext.allowPrivilegeEscalation       | bool   | `false`                                                  | Allowed values: `true`, `false`.                              |
| securityContext.readOnlyRootFilesystem         | bool   | `true`                                                   | Allowed values: `true`, `false`.                              |
| securityContext.capabilities.drop[0]           | string | `"ALL"`                                                  | Linux capability name, or the special value `ALL`.            |
| defaultNodeImageFamily                         | string | `""`                                                     | Default NodeClaim image-family annotation. Only used by the GPU provisioner path (not karpenter). Allowed values: `""` (treated as `ubuntu`), `ubuntu`, `azurelinux`. Any other value causes controller startup failure. |
| nodeProvisioner                                | string | `"azure-gpu-provisioner"`                                | Node provisioner type. Allowed values: `azure-gpu-provisioner`, `karpenter`, `byo`. |
| karpenterProvider                              | string | `"azure"`                                                | Selects which provider block under `karpenterProviders` to use. Only used when `nodeProvisioner=karpenter`. |
| karpenterProviders.azure.group                 | string | `"karpenter.azure.com"`                                  | Karpenter NodeClass API group. |
| karpenterProviders.azure.kind                  | string | `"AKSNodeClass"`                                         | Karpenter NodeClass API kind. |
| karpenterProviders.azure.version               | string | `"v1beta1"`                                              | Karpenter NodeClass API version. |
| karpenterProviders.azure.resourceName          | string | `"aksnodeclasses"`                                       | Plural resource name for the NodeClass CRD. Combined with `group` to form the full CRD name. |
| karpenterProviders.azure.nodeClasses           | list   | (see values.yaml)                                        | NodeClass definitions to reconcile at startup, and the allowlist for the `kaito.sh/node-class-name` annotation. Exactly one entry must have `default: true`. Each entry has `name`, `spec`, and optionally `default: true`. Passed to the controller as `--karpenter-node-classes`, so changing it rolls the Deployment. |
| tolerations                                    | list   | `[]`                                                     | Controller pod tolerations.                                   |
| webhook.port                                   | int    | `9443`                                                   | Webhook HTTPS port. Valid TCP port (1–65535); must not conflict with other container ports. |
| logging.level                                  | string | `"error"`                                                | Knative zap logging level. Allowed values: `debug`, `info`, `warn`, `error`, `dpanic`, `panic`, `fatal`. |
| cloudProviderName                              | string | `"azure"`                                                | Cloud provider identifier propagated as the `CLOUD_PROVIDER` env var. Allowed values: `azure`, `aws`, `arc`. |
| clusterName                                    | string | `"kaito"`                                                | Logical Kubernetes cluster name used in controller labels/metrics. |
| spotInstance.enabled                           | bool   | `false`                                                  | Allowed values: `true`, `false`. When `true`, adds the Azure Spot toleration so workloads can be scheduled on Spot GPU node pools. |
| localCSIDriver.useLocalCSIDriver               | bool   | `true`                                                   | Enables local CSI for downloaded model weights. Its node affinity excludes DACS cache nodes, so both providers can be installed. |
| local-csi-driver.daemonset.nodeAffinity        | object | (see values.yaml)                                        | Required affinity excludes nodes labeled `dacs.azure.com/processing-unit=cpu`. The subchart also requires Linux amd64/arm64. |
| nvidiaDevicePlugin.enabled                     | bool   | `true`                                                   | Allowed values: `true`, `false`. Set to `false` if the cluster already has an NVIDIA device plugin (e.g., via GPU Operator). |
| nvidiaDevicePlugin.daemonsetName               | string | `"nvidia-device-plugin-daemonset"`                       | DNS-1123 name of the generated DaemonSet.                     |
| nvidiaDevicePlugin.image                       | string | `"mcr.microsoft.com/oss/v2/nvidia/k8s-device-plugin:v0.20.2-4"` | Full image reference for the device plugin container. |
| nvidiaDevicePlugin.imagePullPolicy             | string | `"IfNotPresent"`                                         | Allowed values: `Always`, `IfNotPresent`, `Never`.            |
| criticalPodsQuota.enabled                      | bool   | `false`                                                  | Allowed values: `true`, `false`. When `true`, creates a ResourceQuota that allows pods with a system-critical priority class in the release namespace. Set to `true` on GKE, which rejects those pods without it. |
| criticalPodsQuota.pods                         | int    | `10000`                                                  | Number of pods with a system-critical priority class that the ResourceQuota allows in the release namespace. Used only when `criticalPodsQuota.enabled` is `true`. |
| featureGates.disableNodeAutoProvisioning       | bool   | `false`                                                  | Allowed values: `true`, `false`. When `true`, disables Node Auto-Provisioning (NAP) and installs the `gpu-feature-discovery` subchart as a standalone replacement. |
| featureGates.gatewayAPIInferenceExtension      | bool   | `false`                                                  | Allowed values: `true`, `false`. Enables the Gateway API Inference Extension (also gates installation of the GAIE subchart). |
| featureGates.enableInferenceSetController      | bool   | `true`                                                  | Allowed values: `true`, `false`. Enables the InferenceSet controller and its RBAC. |
| featureGates.enableMIG                         | bool   | `false`                                                  | Allowed values: `true`, `false`. Allows Workspaces with `resource.partition.mode: mig` (NVIDIA MIG slices). Requires `nodeProvisioner=byo`. |
| featureGates.enableAccelerator                 | bool   | `false`                                                  | Allowed values: `true`, `false`. Allows Workspaces with `resource.partition.mode: accelerator`, which use `partition.count` whole GPUs of a node. Requires `nodeProvisioner=byo`. |
| featureGates.enableMultiRoleInferenceController| bool   | `false`                                                  | Allowed values: `true`, `false`. Installs the MultiRoleInference CRD, RBAC and webhook, and enables its controller. |
| featureGates.ModelMirror                       | bool   | `false`                                                  | Allowed values: `true`, `false`. Enables the ModelMirror controller, its RBAC and webhook. |
| featureGates.ModelStreaming                    | bool   | `false`                                                  | Allowed values: `true`, `false`. Streams vLLM model weights from a ModelMirror instead of downloading them in the inference pod. Requires `featureGates.ModelMirror=true` and `cloudProviderName=azure`, otherwise the controller exits at startup. Opt a Workspace out with the annotation `kaito.sh/model-streaming: disabled`, set at creation (the annotation is immutable afterwards). |
| featureGates.enableBaseImageAutoUpgrade        | bool   | `false`                                                  | Allowed values: `true`, `false`. Upgrades the base image of Workspaces owned by InferenceSets with `spec.autoUpgrade.enabled: true`, checking every 5 minutes and honoring `spec.autoUpgrade.maintenanceWindow` when set. Requires `featureGates.enableInferenceSetController=true`. |
| featureGates.enableEPPFlowControl              | bool   | `false`                                                  | Allowed values: `true`, `false`. Enables the flowControl feature in the endpoint picker (EPP) of InferenceSet InferencePools. Only applies when `featureGates.gatewayAPIInferenceExtension=true`. |
| defaultModelMirrorStorageClass                 | string | `""`                                                     | Default StorageClass for the PVC of the ModelMirror a streaming Workspace creates, when `featureGates.ModelStreaming=true`. Standalone ModelMirror resources use their own `spec.storage.storageClassName`. A Workspace can override it with the annotation `kaito.sh/model-mirror-storage-class`; Workspaces that share a ModelMirror must resolve to the same StorageClass, otherwise reconcile fails. If neither is set, streaming Workspaces that use a managed (non-static) ModelMirror fail to reconcile. |
| defaultStreamingServiceAccount                 | string | `""`                                                     | Default ServiceAccount for streaming inference pods when `featureGates.ModelStreaming=true`. A Workspace can override it with the annotation `kaito.sh/streaming-service-account`. If neither is set, streaming Workspaces fail to reconcile. |
| modelMirrorDownloadCPU                         | string | `""`                                                     | CPU request for the ModelMirror download Job. Empty uses `2`. Also sets the CPU limit unless `modelMirrorDownloadCPULimit` is set. |
| modelMirrorDownloadMemory                      | string | `""`                                                     | Memory request for the ModelMirror download Job. Empty uses `6Gi`. Also sets the memory limit unless `modelMirrorDownloadMemoryLimit` is set. |
| modelMirrorDownloadCPULimit                    | string | `""`                                                     | CPU limit for the ModelMirror download Job. Empty uses `4`, or `modelMirrorDownloadCPU` when that is set. Must be at least the request, otherwise the controller exits at startup. |
| modelMirrorDownloadMemoryLimit                 | string | `""`                                                     | Memory limit for the ModelMirror download Job. Empty uses `10Gi`, or `modelMirrorDownloadMemory` when that is set. Must be at least the request, otherwise the controller exits at startup. |
| featureGates.distributedCache                  | bool   | `false`                                                  | Allowed values: `true`, `false`. Enables the distributed cache feature (model weights and KV cache injection). |
| dacs.enabled                                   | bool   | `false`                                                  | Installs the bundled, unreleased DACS controller-chart snapshot. Leave disabled for separately managed DACS. |
| dacs.cacheServerPrereq.enabled                  | bool   | `false`                                                  | Enables NVMe initialization on explicitly selected, unused DACS nodes. Never target local-CSI disks. |
| cache.defaultAttachment.modelWeights.provider  | string | `"dacs"`                                                 | Cluster-level default model-weights cache provider applied to Workspaces without a `kaito.sh/cache-config` annotation when `featureGates.distributedCache=true`. Set to `""` to disable the default. |
| cache.defaultAttachment.modelWeights.mode      | string | `"Opportunistic"`                                        | Cache mode for the cluster-level default model-weights attachment (`Opportunistic` or `Required`). Per-workload `kaito.sh/cache-config` annotations always take precedence (including `mode: Disabled` to opt out). |
| cache.providers.dacs.enabled                   | bool   | `true`                                                   | Configures the DACS runtime provider; does not install DACS. Injection additionally requires `featureGates.distributedCache=true` and an applicable workspace cache attachment. |
| cache.providers.dacs.discoveryEndpoint         | string | `""`                                                     | DACS cache server discovery URL. Auto-discovered from the Cache CR status when empty. |
| cache.providers.dacs.clientImage               | string | `"mcr.microsoft.com/dacs/runai-dacs-client:v0.1.0"` | OCI image bundling the DACS client libraries, mounted into inference pods as an ImageVolume. Requires glibc >= 2.35 (Ubuntu 22.04+). |
| cache.providers.dacs.cache.enabled             | bool   | `true` | Creates the KAITO-owned Cache resource when the DACS provider is enabled. Set to `false` to use an existing externally managed Cache. |
| cache.providers.dacs.cache.name                | string | `"cache-sample"` | Name of the Cache resource. |
| cache.providers.dacs.cache.namespace           | string | `"kube-system"` | Namespace of the Cache resource; empty uses the Helm release namespace. |
| cache.providers.dacs.cache.spec                | object | (see values.yaml) | Cache CR spec, including node selection, dynamic/static scaling, capacity, and storage. |
| gpu-feature-discovery.nfd.enabled              | bool   | `true`                                                   | Allowed values: `true`, `false`. Set to `false` if NFD is already installed (e.g., via the NVIDIA GPU Operator) to avoid CRD conflicts. Only applies when the GFD subchart is active (`featureGates.disableNodeAutoProvisioning=true`). |
| gpu-feature-discovery.gfd.enabled              | bool   | `true`                                                   | Allowed values: `true`, `false`. Set to `false` if GFD is already installed (e.g., via the NVIDIA GPU Operator). Only applies when the GFD subchart is active (`featureGates.disableNodeAutoProvisioning=true`). |

## Label Configuration

Use `commonLabels` for resource metadata and `podTemplateLabels` for pod metadata.
These values do not propagate to subcharts. For example, the local CSI driver's
manager pod labels are configured separately through
`local-csi-driver.manager.deployment.podLabels`.

Run the focused rendered-manifest label checks from the repository root with Helm
and Python's PyYAML installed:

```bash
python3 hack/test_workspace_chart.py
```

## DACS Cache configuration

DACS can be installed with `dacs.enabled=true`, or supplied by an existing
managed installation with `dacs.enabled=false`. Do not install a second
controller over managed DACS. Backend installation, runtime provider selection
and workspace streaming remain independent.

The bundled chart is the **unreleased** Azure/dacs#189 snapshot
`0.1.0-pr189.71faac8` from commit `71faac8377292e790a2291c6f9e0543d584a920c`;
runtime images are pinned to `v0.1.0`. It has no registry release: use the
vendored archive, or extract it into `charts/dacs` before rebuilding dependencies.

For bundled DACS, set `cache.providers.dacs.cache.namespace=""` to keep the Cache
with its controller. Leave `dacs.cacheServerPrereq.enabled=false` when storage is
already prepared.

KAITO renders the Cache resource from
`cache.providers.dacs.cache`, keeping node selection and scaling configurable
through this chart. Alternatively, install a separately managed release first:

```bash
# Install/upgrade the CRD before installing KAITO or upgrading DACS.
helm show crds oci://mcr.microsoft.com/dacs/helmchart/dacs --version 0.1.0 |
  kubectl apply -f -
kubectl wait --for=condition=Established --timeout=120s crd/caches.storage.azure.com

# Requires dedicated, unused NVMe nodes labeled dacs.azure.com/processing-unit=cpu.
helm upgrade --install dacs oci://mcr.microsoft.com/dacs/helmchart/dacs \
  --version 0.1.0 --namespace kube-system --create-namespace \
  --set cacheServerPrereq.enabled=true --wait --timeout 15m
```

These are separate DACS release values. For the subchart, prefix them with
`dacs.` (for example, `dacs.cacheServerPrereq.enabled`). The prerequisite's
default selector is `dacs.azure.com/processing-unit=cpu`; the workspace chart
uses the same label for its Cache and excludes these nodes from local CSI.

```yaml
cache:
  providers:
    dacs:
      cache:
        enabled: true
        name: cache-sample
        namespace: kube-system
        spec:
          nodeSelectorKey: dacs.azure.com/processing-unit
          nodeSelectorValue: cpu
          scaling:
            dynamic:
              percentageOfNodesToUse: 100
              minServers: 1
              maxServers: 100
```

Local CSI and DACS can coexist on **separate storage nodes**:

- Inference nodes without `dacs.azure.com/processing-unit=cpu` can run local CSI
  and store non-streamed weights in local NVMe PVCs.
- Dedicated NVMe cache nodes labeled `dacs.azure.com/processing-unit=cpu` run
  DACS disk preparation and cache servers; required node affinity excludes local CSI.
- Streaming workspaces with a DACS model-weight cache attachment read through
  Run:ai and DACS; enabling DACS does not force all workspaces to stream.

Use node-pool labels so placement survives node replacement. The label is a
storage-ownership designation, not automatic CPU/GPU detection. If changing it,
update the Cache selector, prerequisite selector and local-CSI exclusion together.
Do not relabel nodes with existing local-CSI volumes or DACS data: both components
manage local disks, and `requiredDuringSchedulingIgnoredDuringExecution` does not
evict an already-running driver. Prepare separate unused nodes instead.

Provision the labeled cache nodes before installing the DACS prerequisite:
its rollout hook requires a targeted node. Disk preparation can format unused NVMe
devices, so review node ownership before enabling it. An alternative is to disable
`cacheServerPrereq.enabled` in the **DACS release** and supply already-prepared
cache storage. Azure CI installs the controller separately with this prerequisite
disabled; that provides the API, not a functioning cache data plane.
Installing local CSI requires chart deployment; changing these values alone does
not repair an existing cluster with a stale StorageClass.

For static scaling, set `spec.scaling.dynamic: null` and
`spec.scaling.static.numServers` to the desired count. To use an externally
managed Cache, set `cache.providers.dacs.cache.enabled=false`. The former
`dacs.cache.*` and `dacs.cacheServer.*` values do not configure Cache resources
in this version; `dacs.cache.enabled=true` is rejected upstream.

When upgrading an older release that owns a Cache, preserve its name, namespace,
and spec in `cache.providers.dacs.cache` so Helm retains the same resource.
Simply disabling the old Cache template without a replacement can cause Helm to
delete it. An existing Cache owned by a different Helm release must be migrated
before enabling KAITO management. Apply the target DACS CRD before upgrading an
existing installation, since Helm does not upgrade CRDs automatically.

Switching between bundled and separately managed DACS needs an ownership
migration: removing a subchart can delete its old controller, webhook and RBAC
resources. Do not switch ownership in place without arranging that migration
first. Fresh-install tests do not validate such a migration.

## Karpenter NodeClass Updates

When `nodeProvisioner=karpenter`, KAITO reconciles the configured NodeClasses at
controller startup. Missing resources are created. Existing resources must have
`karpenter.kaito.sh/managed-by: kaito`; otherwise startup fails without adopting
them.

The configured `spec` is authoritative: omitted fields are removed, subject to
defaults applied by the provider API. KAITO also synchronizes its default label,
while preserving unrelated metadata and status. Changing the chart values rolls
the controller Deployment and applies the new configuration. Manual edits are
not continuously reconciled, but may be overwritten on the next restart.

Removing an entry does not delete its NodeClass; it only removes the name from
the Workspace selection allowlist. Spec updates may trigger Karpenter drift and
node replacement according to the NodePool disruption policies.

## NVIDIA GPU Operator Coexistence

If your cluster already has the [NVIDIA GPU Operator](https://docs.nvidia.com/datacenter/cloud-native/gpu-operator/latest/index.html) installed, it provides its own Node Feature Discovery (NFD) and GPU Feature Discovery (GFD) components. Installing KAITO's bundled copies will cause **CRD and resource conflicts**.

### How the GFD subchart is controlled

The `gpu-feature-discovery` subchart is **only installed** when `featureGates.disableNodeAutoProvisioning=true`. By default, this value is `false`, so the GFD subchart is not deployed and no NFD/GFD conflicts will occur.

If you have disabled Node Auto-Provisioning (NAP) and the GFD subchart is being installed, you can selectively disable its NFD and GFD components to avoid conflicts with the GPU Operator:

```bash
helm install workspace ./charts/kaito/workspace \
  --namespace kaito-workspace --create-namespace \
  --set featureGates.disableNodeAutoProvisioning=true \
  --set gpu-feature-discovery.nfd.enabled=false \
  --set gpu-feature-discovery.gfd.enabled=false
```

If you also want to skip the bundled NVIDIA device plugin (because the GPU Operator already provides one):

```bash
helm install workspace ./charts/kaito/workspace \
  --namespace kaito-workspace --create-namespace \
  --set featureGates.disableNodeAutoProvisioning=true \
  --set gpu-feature-discovery.nfd.enabled=false \
  --set gpu-feature-discovery.gfd.enabled=false \
  --set nvidiaDevicePlugin.enabled=false
```

> **Note:** If you are using the default configuration (`featureGates.disableNodeAutoProvisioning=false`), the `gpu-feature-discovery` subchart is not installed at all, and no NFD/GFD overrides are needed.
