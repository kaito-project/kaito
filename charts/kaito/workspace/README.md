# KAITO Workspace Helm Chart

## Install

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
| localCSIDriver.useLocalCSIDriver               | bool   | `true`                                                   | Allowed values: `true`, `false`. Enables use of the bundled local CSI driver. |
| nvidiaDevicePlugin.enabled                     | bool   | `true`                                                   | Allowed values: `true`, `false`. Set to `false` if the cluster already has an NVIDIA device plugin (e.g., via GPU Operator). |
| nvidiaDevicePlugin.daemonsetName               | string | `"nvidia-device-plugin-daemonset"`                       | DNS-1123 name of the generated DaemonSet.                     |
| nvidiaDevicePlugin.image                       | string | `"mcr.microsoft.com/oss/v2/nvidia/k8s-device-plugin:v0.20.2-4"` | Full image reference for the device plugin container. |
| nvidiaDevicePlugin.imagePullPolicy             | string | `"IfNotPresent"`                                         | Allowed values: `Always`, `IfNotPresent`, `Never`.            |
| featureGates.disableNodeAutoProvisioning       | bool   | `false`                                                  | Allowed values: `true`, `false`. When `true`, disables Node Auto-Provisioning (NAP) and installs the `gpu-feature-discovery` subchart as a standalone replacement. |
| featureGates.gatewayAPIInferenceExtension      | bool   | `false`                                                  | Allowed values: `true`, `false`. Enables the Gateway API Inference Extension (also gates installation of the GAIE subchart). |
| gatewayAPIInferenceExtension.inferencePool.chart.url | string | `""`                                                     | `oci://` URL of the InferencePool chart that KAITO deploys through Flux. Empty uses `oci://ghcr.io/llm-d/charts/llm-d-router-gateway`. Must not include a tag or digest. Only used when `featureGates.gatewayAPIInferenceExtension=true`. |
| gatewayAPIInferenceExtension.inferencePool.chart.version | string | `""`                                                     | Tag of the InferencePool chart. Empty uses `v0.9.0`. Digests are not supported. Only used when `featureGates.gatewayAPIInferenceExtension=true`. |
| gatewayAPIInferenceExtension.inferencePool.chart.provider | string | `""`                                                     | Flux OCIRepository provider for authenticating to the chart registry with workload identity. Allowed values: `""` (treated as `generic`), `generic`, `aws`, `azure`, `gcp`. `generic` pulls anonymously. Only used when `featureGates.gatewayAPIInferenceExtension=true`. |
| gatewayAPIInferenceExtension.epp.image.registry | string | `""`                                                     | Registry (host and optional path) of the endpoint picker (EPP) image. Empty uses `mcr.microsoft.com/oss/v2/llm-d`. Only used when `featureGates.gatewayAPIInferenceExtension=true`. |
| gatewayAPIInferenceExtension.epp.image.repository | string | `""`                                                     | Repository of the EPP image. Empty uses `llm-d-router-endpoint-picker`. Only used when `featureGates.gatewayAPIInferenceExtension=true`. |
| gatewayAPIInferenceExtension.epp.image.tag     | string | `""`                                                     | Tag of the EPP image. Empty uses `v0.9.0`. Digests are not supported. Only used when `featureGates.gatewayAPIInferenceExtension=true`. |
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
