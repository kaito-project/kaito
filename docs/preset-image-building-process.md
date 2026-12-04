# KAITO Base Image Building Process

This document describes how KAITO builds, tests, and publishes its shared inference runtime images, `kaito-base` (GPU) and `kaito-base-cpu`.

> **Status:** this is the target process. It is being rolled out in the steps listed under [Rollout](#rollout). Until a step lands, the behavior it replaces is described under [Previous process](#previous-process).

## Principles

- A base image has two identities. Between releases it is identified by a **content hash** of its build inputs. At a release it is published under the **KAITO release version**.
- Nobody edits an image tag by hand. A runtime change is a change to the build inputs, and nothing else.
- Pull requests build a base image only when its inputs changed, and reuse earlier builds otherwise.

## Build inputs and the content hash

`hack/base-image-hash.sh` owns the list of files that go into each image and prints two hashes per image:

| Hash | Inputs | Used for |
| --- | --- | --- |
| Dependency hash | The Dockerfile and [`presets/workspace/dependencies/requirements.txt`](../presets/workspace/dependencies/requirements.txt) | Choosing between the full and the FastCheck E2E suite |
| Full hash | The dependency inputs plus every file the Dockerfile copies into the image | The development image tag |

The Dockerfiles are [`docker/presets/models/tfs/Dockerfile`](../docker/presets/models/tfs/Dockerfile) for `kaito-base` and [`docker/presets/models/cpu/Dockerfile`](../docker/presets/models/cpu/Dockerfile) for `kaito-base-cpu`.

When a Dockerfile starts copying a new path, add that path to the input list in the script. CI fails if a Dockerfile copies a path that is not on the list.

## Image tags and registries

| Image | Written by | Read by |
| --- | --- | --- |
| `ghcr.io/kaito-project/kaito/kaito-base:<full-hash>` | Builds on `main` only | E2E, nightly controller images |
| `ghcr.io/kaito-project/kaito/kaito-base-ci:pr-<full-hash>` | Pull request builds | E2E only |
| `mcr.microsoft.com/aks/kaito/kaito-base:X.Y.Z` | The release pipeline | Released controllers |

`kaito-base-cpu` follows the same three forms. The release tag has no `v` prefix, matching the controller image.

Pull requests never write the canonical hash tag, so a pull request cannot replace an image that nightly controllers pull. Hash-tagged images older than about 90 days are pruned.

Tags published before this process, such as `kaito-base:0.7.1`, stay in MCR for the controllers that reference them.

## How the controller picks its base image

[`pkg/catalog/base_images.yaml`](../pkg/catalog/base_images.yaml) no longer records a tag. The registry and tag are injected when the Workspace controller is built:

| Controller build | Registry | Tag |
| --- | --- | --- |
| Pull request E2E | GHCR | `<full-hash>` or `pr-<full-hash>` |
| `main` and nightly | GHCR | `<full-hash>` |
| Release `vX.Y.Z` | MCR | `X.Y.Z` |

The `runtimeVersion` fields and the `kaito-base-images` Helm ConfigMap are generated from `requirements.txt`. Do not edit them by hand.

Model metadata is maintained separately in [`pkg/catalog/model_catalog.yaml`](../pkg/catalog/model_catalog.yaml).

## Pull request validation

```mermaid
graph TD
  A[Compute full hash] --> B{kaito-base:hash in GHCR?}
  B -->|Yes| F[Reuse image]
  B -->|No| C{kaito-base-ci:pr-hash in GHCR?}
  C -->|Yes| F
  C -->|No| D[Build with registry cache]
  D --> E[Push kaito-base-ci:pr-hash]
  E --> F
  F --> G[Build Workspace controller with injected tag]
  G --> H{Dependency hash changed vs main?}
  H -->|Yes| I[Full E2E]
  H -->|No| J[FastCheck E2E]
```

- A change to runtime Python files rebuilds only the final copy layers, because the dependency layer comes from the registry cache.
- A change that does not touch any build input builds nothing.
- Pull requests from forks cannot push to GHCR. They build locally with a read-only cache.
- When the image is built, E2E also checks that [`pkg/catalog/vllm_model_arch_list.txt`](../pkg/catalog/vllm_model_arch_list.txt) matches the new image.

## Builds on `main`

On every merge to `main`, `.github/workflows/publish-runtime-mcr-image.yaml` computes the full hash and builds and pushes `kaito-base:<full-hash>` and `kaito-base-cpu:<full-hash>` to GHCR when they are missing. Nightly controller images reference these tags.

## Release publishing

Every KAITO release, including patch releases and release candidates, publishes both base images under the release version, even when the runtime is unchanged from the previous release.

```mermaid
graph TD
  A[Release tag vX.Y.Z] --> B[Build kaito-base and kaito-base-cpu in the 1ES pool]
  B --> C[Publish X.Y.Z to MCR]
  C --> D{Both tags exist in MCR?}
  D -->|Yes| E[Publish Workspace controller and chart]
  D -->|No| F[Stop the release]
```

- Release images are rebuilt from the tagged source, not promoted from GHCR. A rebuild can pick up newer OS packages than the pull request build, so each release candidate runs the full E2E suite against its own images.
- The controller and chart are not published until both base image tags exist in MCR.
- A fix that only affects the base image, such as a CVE fix, ships in a KAITO patch release.

### Effect on running workloads

Auto-upgrade compares the image tag. Because the tag changes on every release, upgrading the controller rolls every Workspace that opted in to auto-upgrade, including when the runtime did not change. Maintenance windows still apply.

## Changing the runtime

1. Edit the build inputs: `requirements.txt` for a dependency bump, or the runtime files under [`presets/workspace/`](../presets/workspace/).
2. Regenerate the derived metadata and run the checks:

   ```bash
   make generate
   make compare-base-image-configs
   make unit-test
   ```

3. For a vLLM upgrade, regenerate the architecture allowlist once the pull request image is pullable:

   ```bash
   make generate-vllm-arch-list
   ```

4. Describe the runtime change in the pull request so it reaches the release notes. There is no tag or tag history to update.

## Rollout

| Step | Change | Replaces |
| --- | --- | --- |
| 1 | Hash script, GHCR reuse, and registry cache in E2E | Building both images from scratch whenever the tag is missing from MCR |
| 2 | Build-time tag injection, generated `runtimeVersion` and ConfigMap, `tag` removed from `base_images.yaml` | Hand-edited tag and tag history |
| 3 | Release pipeline publishes `X.Y.Z` and gates the controller publish | Publishing when `base_images.yaml` changes on `main` |

Steps 2 and 3 ship in the same KAITO release, so that no released controller references a hash tag.

## Previous process

- `base_images.yaml` records a hand-maintained tag for each image. The tag is bumped for every runtime change.
- E2E uses `.github/determine_missing_base_images.py` to check whether that tag exists in MCR. When it is missing, `.github/actions/e2e-base-setup/action.yaml` builds both images in the per-run test registry, overrides the embedded registry and tag, and runs the full E2E suite.
- A change to `base_images.yaml` on `main` triggers `.github/workflows/publish-runtime-mcr-image.yaml`, which publishes the image when its tag is absent from MCR.
