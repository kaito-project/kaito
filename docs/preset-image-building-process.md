# KAITO Base Image Building Process

This document describes how KAITO builds, tests, and publishes its shared inference runtime images, `kaito-base` (GPU) and `kaito-base-cpu`.

> **Status:** all steps listed under [Rollout](#rollout) are in place. [Previous process](#previous-process) describes what they replaced.

## Principles

- A base image has two identities. Between releases it is identified by a **content hash** of its build inputs. At a release it is published under the **KAITO release version**.
- The Workspace controller is told which base images to deploy when it is installed, not when it is built.
- Nobody edits an image tag by hand. A runtime change is a change to the build inputs, and nothing else.
- Pull requests build a base image only when its inputs differ from `main`, and reuse the build from `main` otherwise.

## Build inputs and the content hash

`hack/base-image-hash.sh` prints two hashes per image. Each one covers whole directories, so a file added to them is picked up without a change to the script. Tests and documentation are left out.

| Hash | Inputs | Used for |
| --- | --- | --- |
| Dependency hash | The image's Dockerfile directory and [`presets/workspace/dependencies/`](../presets/workspace/dependencies/) | Choosing between the full and the FastCheck E2E suite |
| Full hash | The image's Dockerfile directory and [`presets/workspace/`](../presets/workspace/) | The development image tag |

The Dockerfile directories are [`docker/presets/models/tfs/`](../docker/presets/models/tfs/) for `kaito-base` and [`docker/presets/models/cpu/`](../docker/presets/models/cpu/) for `kaito-base-cpu`. A Dockerfile that copies a file from outside these directories needs that directory added to the script.

## Image tags and registries

| Image | Written by | Read by |
| --- | --- | --- |
| `ghcr.io/kaito-project/kaito/kaito-base:<full-hash>` | Builds on `main` only | E2E, development installs |
| `ghcr.io/kaito-project/kaito/kaito-base:latest` | The nightly build | Installs of a nightly controller |
| `<test registry of the run>/kaito-base:<version of the run>` | An E2E run whose build inputs differ from `main` | The cluster of that run |
| `mcr.microsoft.com/aks/kaito/kaito-base:X.Y.Z` | The release pipeline | Released charts |

`kaito-base-cpu` follows the same forms. The release tag has no `v` prefix, matching the controller image.

Only builds from `main` write to GHCR. A pull request reads from it and builds into the test registry of its run. Old hash-tagged images are not pruned yet.

Tags published before this process, such as `kaito-base:0.7.1`, stay in MCR for the controllers that reference them.

## How the controller picks its base image

[`pkg/catalog/base_images.yaml`](../pkg/catalog/base_images.yaml) no longer records a tag, and the controller image does not contain one. The controller reads the registry and the tags from its environment, which the Workspace Helm chart sets from these values:

| Chart value | Environment variable | Default |
| --- | --- | --- |
| `baseImageRegistry` | `BASE_IMAGE_REGISTRY` | `presetRegistryName`, which defaults to `mcr.microsoft.com/aks/kaito` |
| `baseImageTag`, for `kaito-base` | `BASE_IMAGE_TAG` | The chart `appVersion` |
| `baseCPUImageTag`, for `kaito-base-cpu` | `BASE_CPU_IMAGE_TAG` | The chart `appVersion` |

`baseImageRegistry` is separate from `presetRegistryName` because other preset images, such as the tuning model images, are not copied to a test registry. Who sets the values:

| Install | Registry | Tags |
| --- | --- | --- |
| Release chart `X.Y.Z` | The chart default, MCR | The chart default, `X.Y.Z` for both |
| Workspace, MIG, and upgrade E2E | GHCR, or the registry of the run when an image is built | The `<full-hash>` of each image, or the version of the run |
| Nightly controller image | GHCR, set by the user | `latest` for both, set by the user |
| `make az-patch-install-helm`, `make aws-patch-install-helm`, `make run-workspace`, and Tilt | GHCR | The `<full-hash>` of each image in the checkout |

- The `make` targets read `BASE_IMAGE_REGISTRY`, `BASE_IMAGE_TAG`, and `BASE_CPU_IMAGE_TAG` from the [`Makefile`](../Makefile). Tilt reads `base_image_registry`, `base_image_tag`, and `base_cpu_image_tag` from `tilt-settings.yaml`.
- A checkout with runtime changes has a hash that `main` has not published. Build the image and set the values to it.
- The chart on `main` defaults to a release tag that does not exist until the release, so install it with the three values set.
- The nightly controller build points `latest` at the base images of its commit. It adds no tag per night. The name is `latest` because Kubernetes pulls such an image on every pod start.
- A controller without a registry or a tag in its environment exits at startup.
- The preset regression workflows pin an entry of `base_images.yaml` by adding `tag` and `registry` before they build the controller. A pinned entry is used as written.

`base_images.yaml` and the `kaito-base-images` Helm ConfigMap are generated by `make generate-base-image-metadata`. The `runtimeVersion` fields come from `requirements.txt` and, for `kaito-base-cpu`, from the upstream image in its Dockerfile. Do not edit them by hand.

Model metadata is maintained separately in [`pkg/catalog/model_catalog.yaml`](../pkg/catalog/model_catalog.yaml).

## Pull request validation

```mermaid
graph TD
  A[Compute full hash] --> B{kaito-base:hash in GHCR?}
  B -->|Yes| C[Use it from GHCR]
  B -->|No| D[Build into the test registry with the cache from main]
  C --> G[Install the Workspace chart with that registry and tag]
  D --> G
  G --> H{Dependency hash changed vs main?}
  H -->|Yes| I[Full E2E]
  H -->|No| J[FastCheck E2E]
```

- A change to runtime Python files rebuilds only the final copy layers, because the dependency layer comes from the registry cache.
- A change that does not touch any build input builds nothing.
- A pull request that changes a build input rebuilds the image on every push, and reinstalls the dependencies each time when it changes them, because only `main` writes the cache.
- Pull requests need no write access to GHCR, so pull requests from forks behave the same.
- When the image is built, E2E also checks that [`pkg/catalog/vllm_model_arch_list.txt`](../pkg/catalog/vllm_model_arch_list.txt) matches the new image.

## Builds on `main`

On every merge to `main`, `.github/workflows/publish-runtime-ghcr-image.yaml` computes the full hash and builds and pushes `kaito-base:<full-hash>` and `kaito-base-cpu:<full-hash>` to GHCR when they are missing. Development installs from `main` reference these tags.

## Release publishing

Every KAITO release, including patch releases and release candidates, publishes both base images under the release version, even when the runtime is unchanged from the previous release.

- `.github/workflows/release.yaml` calls `.github/workflows/publish-runtime-mcr-image.yaml`, which builds both images from the release tag and pushes them. The controller and chart are published in parallel and do not wait for the images. A failed build fails the release run; MCR serves a pushed image some minutes later.
- A published tag is never replaced. A rerun skips an image that is already in the release registry. To retry a failed build, start `publish-runtime-mcr-image.yaml` from the release tag; it refuses any other ref.
- Release images are rebuilt, not promoted from GHCR, so they can pick up newer OS packages than the build on `main`. No E2E run tests them automatically: test a release candidate before the final release.
- A fix that only affects the base image, such as a CVE fix, ships in a KAITO patch release.

MCR does not serve the `kaito-base-cpu` repository yet. The image is built and pushed, but a release chart points at a `kaito-base-cpu` tag that cannot be pulled. Until MCR serves it, a CPU Workspace needs `baseImageRegistry` and `baseCPUImageTag` set to an image that exists.

### Effect on running workloads

Auto-upgrade compares the image tag. Because the chart sets a new tag on every release, upgrading the chart rolls every Workspace that opted in to auto-upgrade, including when the runtime did not change. Maintenance windows still apply.

## Changing the runtime

1. Edit the build inputs: `requirements.txt` for a dependency bump, the upstream image in the `FROM` line of the CPU Dockerfile for `kaito-base-cpu`, or the runtime files under [`presets/workspace/`](../presets/workspace/).
2. Regenerate the derived metadata and run the checks:

   ```bash
   make generate-base-image-metadata
   make verify-base-image-metadata
   make unit-test
   ```

3. For a vLLM upgrade, regenerate the architecture allowlist from an image built from the change. The default image does not exist before the merge:

   ```bash
   BASE_IMAGE=<image built from the change> make generate-vllm-arch-list
   ```

4. Describe the runtime change in the pull request so it reaches the release notes. There is no tag or tag history to update.

## Rollout

| Step | Change | Replaces |
| --- | --- | --- |
| 1 | Hash script, GHCR reuse, and registry cache in E2E | Building both images from scratch whenever the tag is missing from MCR |
| 2 | Tags set at install time through the `baseImageTag` and `baseCPUImageTag` chart values, generated `runtimeVersion` and ConfigMap, `tag` removed from `base_images.yaml` | Hand-edited tag and tag history |
| 3 | Release pipeline publishes `X.Y.Z` | Publishing by hand with `publish-runtime-mcr-image.yaml` |

Steps 2 and 3 ship in the same KAITO release, so that the release chart points at a tag that the release publishes.

## Previous process

- `base_images.yaml` records a hand-maintained tag for each image. The tag is bumped for every runtime change.
- E2E checks whether that tag exists in MCR. When it is missing, `.github/actions/e2e-base-setup/action.yaml` builds both images in the per-run test registry, overrides the embedded registry and tag, and runs the full E2E suite.
- A change to `base_images.yaml` on `main` triggers `.github/workflows/publish-runtime-mcr-image.yaml`, which publishes the image when its tag is absent from MCR.
