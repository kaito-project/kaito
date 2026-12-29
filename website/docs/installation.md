---
title: Installation
---

KAITO (Kubernetes AI Toolchain Operator) can be installed on any Kubernetes cluster using Helm. This guide covers the basic installation of the KAITO workspace controller.

## Prerequisites

Before you begin, ensure you have the following tools installed:

- [Helm](https://helm.sh) to install the operator
- [kubectl](https://kubernetes.io/docs/tasks/tools/) to interact with your Kubernetes cluster

## Install KAITO Workspace Controller

Install the KAITO workspace controller using Helm:

```bash
export CLUSTER_NAME=kaito

helm repo add kaito https://kaito-project.github.io/kaito/charts/kaito
helm repo update
helm upgrade --install kaito-workspace kaito/workspace \
  --namespace kaito-workspace \
  --create-namespace \
  --set clusterName="$CLUSTER_NAME" \
  --wait \
  --take-ownership
```

#### Using Nightly Builds (for testing purpose)
<details>
KAITO publishes nightly controller images to the GitHub Container Registry (GHCR). These images are built daily from the `main` branch and can be used for testing the latest features before a release.

:::caution
Nightly builds are **not recommended for production use**. They are built from the latest `main` branch and may contain untested or incomplete features.
:::

Each nightly image is tagged with:

- **`nightly-latest`** — always points to the most recent successful nightly build
- **`<base_version>-<YYYYMMDD>`** — pinned to a specific build, e.g. `0.10.0-20260609`. The base version comes from the `main` branch's `Makefile` (`VERSION`) and the date is the UTC build date.

The nightly build also points the `latest` tag of the `kaito-base` and `kaito-base-cpu` images in GHCR at the images of the same commit.

To install the workspace controller using the latest nightly image:

```bash
export CLUSTER_NAME=kaito

helm repo add kaito https://kaito-project.github.io/kaito/charts/kaito
helm repo update
helm upgrade --install kaito-workspace kaito/workspace \
  --namespace kaito-workspace \
  --create-namespace \
  --set clusterName="$CLUSTER_NAME" \
  --set image.repository=ghcr.io/kaito-project/kaito/workspace \
  --set image.tag=nightly-latest \
  --set image.pullPolicy=Always \
  --set baseImageRegistry=ghcr.io/kaito-project/kaito \
  --set baseImageTag=latest \
  --set baseCPUImageTag=latest \
  --wait \
  --take-ownership
```

- Charts up to `0.13.0` lack the three `base*` values. Until the next release, install `./charts/kaito/workspace` from a checkout of `main` in place of `kaito/workspace`.
- Running Workspaces keep their base image until their pods restart.
</details>

:::note
On GKE, add `--set criticalPodsQuota.enabled=true`. GKE does not start the KAITO controller without this quota.
:::

### Verify KAITO Installation

Check that the KAITO workspace controller is running:

```bash
kubectl get pods -n kaito-workspace
kubectl describe deploy kaito-workspace -n kaito-workspace
```

You should see the workspace controller pod in a `Running` state.

## Setup GPU Nodes

The inference workload created by KAITO needs to run on GPU nodes. There are two **mutually exclusive** options to set up GPU nodes. You must choose one approach or the other:

- **Auto-provisioning**: Set up automatic GPU node provisioning. This is recommended for GPU nodes provisioned by cloud providers. 
- **Bring your own GPU (BYO) nodes**: Create and configure your own GPU nodes. This is recommended for GPUs installed in local or on-prem clusters.

### Option 1: Auto-provision GPU nodes

The following cloud providers support auto-provisioning GPU nodes.

- Azure (AKS) - [Set up GPU auto-provisioning with Azure GPU Provisioner or Azure Karpenter](azure.md#setup-auto-provisioning).
- AWS (EKS) - [Set up GPU auto-provisioning with AWS Karpenter](aws.md#setup-auto-provisioning).

KAITO controller will create new GPU nodes in the cluster when there are insufficient GPUs to run the workspace.

:::tip
You can still use this option when you plan to use existing GPU nodes in the cluster as long as:
- The instance type of the node is known by KAITO (i.e., listed in [here](https://github.com/kaito-project/kaito/blob/main/pkg/sku/azure_sku_handler.go) or [here](https://github.com/kaito-project/kaito/blob/main/pkg/sku/aws_sku_handler.go)). 
- Follow the [instruction](faq#how-do-i-use-existing-gpus-in-the-cluster-for-my-inference-workload) to add proper labels and make sure the instance type is consistent between the node and the workspace.

When KAITO controller ensures existing GPUs are sufficient to run the workspace, no extra GPU nodes will be created.
:::

### Option 2: Bring your own GPU nodes

When using this option, you must install/update KAITO with Node Auto Provisioning feature disabled:

```bash
export CLUSTER_NAME=kaito

helm repo add kaito https://kaito-project.github.io/kaito/charts/kaito
helm repo update
helm upgrade --install kaito-workspace kaito/workspace \
  --namespace kaito-workspace \
  --create-namespace \
  --set clusterName="$CLUSTER_NAME" \
  --set featureGates.disableNodeAutoProvisioning=true \
  --wait \
  --take-ownership
```
Follow this [instruction](faq#how-do-i-use-existing-gpus-in-the-cluster-for-my-inference-workload) to make sure the
BYO nodes are correctly labeled manually. 

:::note
For BYO nodes, KAITO first reads GPU count, model, and memory from the node's `node.kubernetes.io/instance-type` label when that instance type is in KAITO's SKU table. If the instance type is unknown, KAITO falls back to Node Feature Discovery and GPU Feature Discovery labels. Nodes with MIG configured always use the GPU Feature Discovery labels. The NVIDIA device plugin is still required to advertise `nvidia.com/gpu` resources. If KAITO does not know the instance type, even though the node is provisioned by the cloud provider, the BYO option has to be chosen.

On GKE, add `--set cloudProviderName=gcp` so that KAITO uses the [GCP SKU table](https://github.com/kaito-project/kaito/blob/main/pkg/sku/gcp_sku_handler.go). Only the BYO option is supported on GKE.
:::


## Next Steps

Once KAITO is installed, you can:

- Follow the [Quick Start](quick-start) guide to deploy your first model
