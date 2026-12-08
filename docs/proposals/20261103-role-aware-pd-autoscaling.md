---
title: Role-aware autoscaling for prefill/decode disaggregation
authors:
  - "@andyzhangx"
reviewers: []
creation-date: 2026-11-03
last-updated: 2026-12-06
status: provisional
see-also:
  - 20250918-introduce_inferenceset_autoscaling.md
  - 20260424-multiroleinference-pd-disaggregation.md
---

# Role-Aware Autoscaling for Prefill/Decode Inference

## Summary

Compare two mutually exclusive `MultiRoleInference` (MRI) input designs: **Option #1**, a top-level `scaledobject.kaito.sh/auto-provision: "true"` gate plus an `scaledobject.kaito.sh/roles` annotation, and **Option #2**, an optional `spec.roles[].annotations` field reusing `scaledobject.kaito.sh/*`. Either normalizes into the same role-scoped scaler annotations on the child `InferenceSet` metadata. The optional `keda-kaito-scaler` creates one `ScaledObject` per role; KEDA creates its HPA, which owns the child's steady-state replicas. One replica is one **Workspace**, potentially spanning GPUs/nodes—not a worker or GPU.

The two options are presented together for API review, not as concurrently supported configuration paths. **Proposal only:** neither input design nor the MRI-to-child synchronization is implemented by this PR. Option #2 additionally requires the new role annotations field. Existing standalone scaler update support must be extended and verified for MRI children; this PR changes only the design document.

## Motivation

MultiRoleInference separates prefill and decode into independently sized InferenceSets. Fixed replica counts cannot adapt to changing prompt and generation demand. Users need a single MRI-level configuration for role-specific autoscaling without managing child resource names or creating competing replica writers.

This proposal develops the autoscaling integration outlined in the [MRI proposal](20260424-multiroleinference-pd-disaggregation.md), using the separately installed scaler and existing InferenceSet `/scale` API.

### Goals

- Configure each role's metric, thresholds, and positive replica bounds on the MRI.
- Reuse the scaler and KEDA while preserving one replica writer per child.
- Require valid metric coverage and candidate-specific draining before removing capacity.
- Preserve fixed MRI and standalone InferenceSet behavior, with explicit writer handoffs.

### Non-Goals/Future Work

- Whole-MRI or node scaling, scale-to-zero, and a built-in MRI autoscaler.
- Router/EPP-derived scaling triggers, predictive role ratios, and typed autoscaling policy fields.
- KV-cache and latency-based role scaling in the initial scope; these remain monitoring signals.
- Multi-metric role scaling; the initial integration supports one native gauge per role.

## Proposal

### Scaling Flow

1. The user configures managed roles through the selected MRI input: the top-level `auto-provision: "true"` gate and role policies in Option #1 or role-level scaling annotations with `auto-provision: "true"` in Option #2, leaving those roles' replicas nil.
2. KAITO validates role configuration and projects annotations only onto the matching child InferenceSet metadata, never onto Workspaces or pods.
3. The optional scaler reconciles one ScaledObject per opted-in role and supplies validated role metrics to KEDA.
4. KEDA's HPA updates the child InferenceSet through `/scale` within its configured bounds.
5. KAITO reconciles Workspaces, applying the candidate-specific drain gate before managed-role scale-down.

## Architecture

```text
MultiRoleInference: Option #1 or Option #2 role policy
                 |
          KAITO MRI controller
                 |
       +---------+---------+
       |                   |
Prefill InferenceSet  Decode InferenceSet
   child policy         child policy
       |                   |
       +-- keda-kaito-scaler --+
       |                   |
   ScaledObject        ScaledObject
       |                   |
    KEDA HPA            KEDA HPA
       | /scale            | /scale
Prefill InferenceSet  Decode InferenceSet
       |                   |
       +-- KAITO InferenceSet controller --+
                 |
    Create Workspaces / drain before deletion
```

The diagram shows reconciliation and control flow. Resource ownership remains **MRI → InferenceSet → ScaledObject → HPA**; MRI neither creates a second autoscaler nor copies HPA decisions into user-owned role counts. The shared router/Endpoint Picker handles request placement and participates in draining, not replica control.

## MultiRoleInference Configuration

The following complete examples are alternative inputs for the **same intended child resources**. They use the same MRI name, model, selector, role topology, SKU and effective scaling policies. Both managed roles omit `replicas`; the proposed mode-aware admission must preserve nil. Metrics, thresholds, bounds and model/SKU are illustrative, not defaults; omitted tuning settings use the same scaler defaults.

**Proposal only:** these examples are adjacent for comparison, not two simultaneously supported inputs. This documentation-only PR does not implement either input design or generate/verify resources in a cluster.

### Option #1: Top-Level Role Policy

Put the global opt-in gate and per-role policies in MRI `metadata.annotations`; no new role annotations field is required.

```yaml
apiVersion: kaito.sh/v1alpha1
kind: MultiRoleInference
metadata:
  name: phi-4-mini
  annotations:
    scaledobject.kaito.sh/auto-provision: "true"
    scaledobject.kaito.sh/roles: |
      prefill:
        min-replicas: "1"
        max-replicas: "8"
        metrics:
        - name: vllm:num_requests_waiting
          type: gauge
          upthreshold: 8
          downthreshold: 1
      decode:
        min-replicas: "2"
        max-replicas: "16"
        metrics:
        - name: vllm:num_requests_running
          type: gauge
          upthreshold: 24
          downthreshold: 4
spec:
  labelSelector:
    matchLabels:
      apps: phi-4-mini
  model:
    name: microsoft/Phi-4-mini-instruct
  roles:
  - type: prefill
    instanceType: Standard_NC24ads_A100_v4
  - type: decode
    instanceType: Standard_NC24ads_A100_v4
```

### Option #2: Role-Level Annotations

Put each role's scaler annotations directly in the proposed `spec.roles[].annotations` field.

```yaml
apiVersion: kaito.sh/v1alpha1
kind: MultiRoleInference
metadata:
  name: phi-4-mini
spec:
  labelSelector:
    matchLabels:
      apps: phi-4-mini
  model:
    name: microsoft/Phi-4-mini-instruct
  roles:
  - type: prefill
    instanceType: Standard_NC24ads_A100_v4
    annotations:
      scaledobject.kaito.sh/auto-provision: "true"
      scaledobject.kaito.sh/min-replicas: "1"
      scaledobject.kaito.sh/max-replicas: "8"
      scaledobject.kaito.sh/metrics: |
        - name: vllm:num_requests_waiting
          type: gauge
          upthreshold: 8
          downthreshold: 1
  - type: decode
    instanceType: Standard_NC24ads_A100_v4
    annotations:
      scaledobject.kaito.sh/auto-provision: "true"
      scaledobject.kaito.sh/min-replicas: "2"
      scaledobject.kaito.sh/max-replicas: "16"
      scaledobject.kaito.sh/metrics: |
        - name: vllm:num_requests_running
          type: gauge
          upthreshold: 24
          downthreshold: 4
```

### Differences and the Common InferenceSet Contract

| Aspect | Option #1: top-level role policy | Option #2: role-level annotations |
| --- | --- | --- |
| User input | `metadata.annotations["scaledobject.kaito.sh/auto-provision"]: "true"` plus an `scaledobject.kaito.sh/roles` YAML/JSON document keyed by role | `spec.roles[].annotations` map alongside each role |
| API/schema cost | No new role annotations field, but requires a strict embedded-policy parser, validation and mode-aware defaulting | Requires role-map API/deepcopy/schema additions; reuses scaler annotation names and string encodings |
| Projection | With the gate true, prefix validated settings with `scaledobject.kaito.sh/`, serialize the nested `metrics` list, and add `auto-provision: "true"` only for listed roles; never broadcast the gate | Validate and project the role's existing scaler keys and serialized `metrics` string |
| Editing and change detection | Watch both top-level annotations; gate/policy edits need not increment MRI `metadata.generation`. Submit coupled gate/policy/handoff changes in one MRI update | Role-map edits change the spec and increment MRI generation; each metrics value is still a serialized string |
| Additional role metadata | Autoscaling policy only | May also carry ordinary role-scoped child annotations subject to reserved-key/ownership rules |
| Downstream autoscaling | Normalized child metadata → ScaledObject → KEDA/HPA | The same normalized child metadata → ScaledObject → KEDA/HPA |

**For the fields shown in these two examples, the generated InferenceSets and ScaledObjects are intended to have identical main configuration fields—not merely similar autoscaling behavior.** With the same controller/scaler versions, namespace and default settings, either input must normalize into the same child workload configuration and scaler policy:

| Downstream field / policy | Prefill: Option #1 = Option #2 | Decode: Option #1 = Option #2 |
| --- | --- | --- |
| InferenceSet `metadata.name` | `phi-4-mini-prefill` | `phi-4-mini-decode` |
| InferenceSet model in `spec.template.inference` | `microsoft/Phi-4-mini-instruct` | `microsoft/Phi-4-mini-instruct` |
| InferenceSet `spec.template.resource.instanceType` | `Standard_NC24ads_A100_v4` | `Standard_NC24ads_A100_v4` |
| InferenceSet selector / template labels | `apps: phi-4-mini` plus the same MRI-parent and prefill-role labels | `apps: phi-4-mini` plus the same MRI-parent and decode-role labels |
| Child `scaledobject.kaito.sh/auto-provision` | `"true"` | `"true"` |
| Child `scaledobject.kaito.sh/min-replicas` / `max-replicas` | `"1"` / `"8"` | `"2"` / `"16"` |
| Child normalized `scaledobject.kaito.sh/metrics` | `vllm:num_requests_waiting`, `gauge`, up/down **8/1** | `vllm:num_requests_running`, `gauge`, up/down **24/4** |
| ScaledObject `spec.scaleTargetRef` | `kaito.sh/v1beta1`, `InferenceSet`, `phi-4-mini-prefill` | `kaito.sh/v1beta1`, `InferenceSet`, `phi-4-mini-decode` |
| ScaledObject `spec.minReplicaCount` / `maxReplicaCount` | **1 / 8** | **2 / 16** |
| ScaledObject generated triggers / scaling behavior | Same normalized prefill policy and scaler defaults | Same normalized decode policy and scaler defaults |

There is one ScaledObject per child InferenceSet, not one targeting the parent MRI. The metric names and `upthreshold`/`downthreshold` above are **scaler policy inputs**, not native top-level ScaledObject spec fields. The scaler determines the concrete trigger encoding and HPA behavior; this table does not invent a separate generated manifest or new KEDA fields.

Both options project scaler keys onto **child InferenceSet `metadata.annotations` only**. Option #1's `scaledobject.kaito.sh/roles` document is parsed and split by role; it is **not copied verbatim to the child** or forwarded into Workspace/pod templates. Its gate becomes the same child `auto-provision: "true"` annotation as Option #2. Normalize metric serialization/defaults before comparing desired state so equivalent policies do not produce formatting-only patch loops.

The scaler consumes only the child's normalized `metadata.annotations`; it does not parse the parent MRI or branch on the chosen option. Thus the examples have the same ScaledObject target, bounds, effective trigger policy and scaling behavior. Managed MRI role replicas remain nil, while KEDA/HPA owns the child's steady-state `/scale` value; both options use the same child initialization/defaulting rules. This is not a promise that independently running instances will have the same instantaneous replica count under different workloads.

This equivalence covers the main configuration fields illustrated above, not byte-identical complete API objects: UID, resourceVersion, timestamps, status, controller bookkeeping and Option #2's optional unrelated role metadata are outside its scope. The latter is not present in either example. **The equivalence is a proposed implementation contract, not an observed output or a runtime test result from this documentation-only PR.** Input parsing/schema, admission and MRI event detection remain different upstream; downstream metric collection, HPA replica ownership and drain behavior must not depend on the input option.

The implementation must select one input design and reject the other managed input, not merge them or define precedence. Moving between designs requires explicit migration, not a live fallback. **Option #1 avoids only the new role annotations field; it does not avoid the shared replica-defaulting, status/drain CRD, admission or controller changes below.**

### Input Details and Backward Compatibility

The examples above are kept adjacent; their input-specific validation and compatibility requirements follow here.

#### Option #1 Input Rules

Keep configuration in MRI metadata with `scaledobject.kaito.sh/auto-provision: "true"` as the global opt-in gate and `scaledobject.kaito.sh/roles` as the per-role policies, without adding a role annotations spec field. This design is mutually exclusive with Option #2, not a fallback or override. The role-policy annotation value is a strict YAML/JSON map directly keyed by existing role types; there is no redundant inner `roles` envelope. The gate must be `"true"` with a nonempty, valid role map to select managed intent, and only listed roles are managed. The gate alone never enables all roles; unlisted roles retain their explicitly selected fixed/external mode or legacy fixed default. The MRI controller reads the gate; it does not make MRI a ScaledObject target.

Validate duplicate/unknown roles and fields strictly. Allow `min-replicas`, `max-replicas`, `metrics`, and the same optional tuning keys as Option #2; `metrics` is a nested list here, while other values are strings. Reuse the same positive bounds, single-gauge scope, thresholds, and replica-mode conflicts. Serialize the validated list into the child's `scaledobject.kaito.sh/metrics` annotation and prefix the other settings. The top-level gate plus a valid role entry, rather than a role-level `auto-provision` key, selects managed intent for admission/defaulting. Reject a missing/false gate with nonempty policies as dangling scaler settings, and reject a true gate with a missing/empty role map. Removing one entry while retaining others requires an explicit fixed/external handoff for that role. To disable the gate, remove the role-policy annotation (or leave an empty map), remove the gate or set it to `"false"`, and explicitly select fixed/external mode for every previously managed role in the same MRI update; ordered cleanup must complete before a replacement writer starts. Invalid configuration is never treated as disablement.

#### Backward Compatibility

Reusing the existing gate name does not change its meaning on a standalone InferenceSet or require existing users to adopt a role map:

- **Existing standalone InferenceSets:** retain the existing `scaledobject.kaito.sh/auto-provision`, `min-replicas`, `max-replicas`, `metrics` and optional tuning annotations on InferenceSet metadata. They do not require `scaledobject.kaito.sh/roles`, an MRI parent, or a new configuration format. Scope the gate-plus-role-map validation to the new MRI input; do not impose its stricter policy rules on legacy standalone configurations.
- **Existing MRI fixed configurations:** with no role policy and no true gate, preserve explicit role replica counts and the legacy default of one for newly created roles with omitted replicas. Adding this proposal must not silently enable autoscaling or reinterpret omission as external management. Preserve already-persisted nil/external ownership through the baseline-aware migration described below rather than overwriting it with one.
- **New MRI managed configurations:** require both the true gate and a valid, nonempty role map. Only listed roles are managed; an omitted role retains its selected fixed/external mode or legacy default. A bare true gate is not a request to broadcast one shared policy to all roles. This MRI-only validation does not invalidate the same gate on an existing standalone InferenceSet.
- **Unchanged child contract:** translate each listed role's policy into the existing `scaledobject.kaito.sh/*` annotations on that child's InferenceSet metadata, including `auto-provision: "true"`. Do not forward the top-level role map or its global gate to Workspaces/pods. The scaler continues consuming its existing annotation format; it does not need a second MRI-policy parser.
- **Explicit migration:** to opt an existing fixed role into management, add the gate and role entry and remove that role's explicit `replicas` in the same MRI update. Do not silently discard user counts. Reversing this change must follow the ordered fixed/external writer handoff above. Deploy the required schema/defaulting, validation, projection and MRI-child scaler support before enabling policies; this documentation-only PR does not itself provide that compatibility implementation.

#### Option #2 Input Rules

Add an optional `annotations map[string]string` to each `spec.roles[]` entry. It configures the child InferenceSet identified by role `type`, never array position. Reuse the [scaler annotation and metric schema](https://github.com/kaito-project/keda-kaito-scaler#multi-metric-example) rather than introducing a second autoscaling policy format. This reuses the configuration vocabulary, not a claim that the scaler already supports MRI children: current auto-provisioning skips them.

### Configuration Validation

Admission validates the entire proposed role configuration before projection; malformed input must not partially update children. Option #1 validates the top-level gate and strictly parses the embedded policy into each selected role's canonical scaler map; only a true gate with a nonempty, valid role map selects managed roles. Reject nonempty policies with a false/missing gate and a true gate with a missing/empty map. Gate values must be exactly `"true"` or `"false"`; omission permits only absent/empty policies. Option #2 validates the role annotation map directly. The scaler rules below apply to the normalized configuration in both designs; general annotation-map rules also cover Option #2's ordinary metadata.

- **Role map:** reject duplicate/unknown role types, non-string annotation values, invalid Kubernetes annotation keys, oversized metadata, and controller-reserved keys. Non-scaler annotations may be projected as ordinary child metadata, but cannot override KAITO ownership/control keys or opt into another replica writer. Validate the resulting child metadata size as well as the input map.
- **Scaler keys:** under the exact `scaledobject.kaito.sh/` prefix, allow only `auto-provision`, `metrics`, `min-replicas`, `max-replicas`, `combinePolicy`, `scaleUpStabilizationWindow`, `scaleUpCooldown`, `scaleDownStabilizationWindow`, `scaleDownCooldown`, `scaleUpTolerance`, and `scaleDownTolerance`. Use these canonical spellings in examples and projection. Reuse scaler case-insensitive name normalization and require byte-identical values for aliases; reject conflicting aliases and unknown keys rather than silently ignoring them. Values and metric field names remain case-sensitive. Reject scale-to-zero keys (`cooldownPeriod`, `initialCooldownPeriod`) in this positive-replica scope.
- **Intent and bounds:** `auto-provision` accepts only `"true"` or `"false"`; only `"true"` selects managed mode and requires `metrics`, explicit integer bounds `1 <= min-replicas <= max-replicas` within the replica field's int32 range, and nil role replicas. Do not inherit the standalone scaler's fallback for malformed minimums. Other scaler settings require `auto-provision: "true"`; disabling management removes those settings and either removes `auto-provision` or sets it to `"false"`. Ordinary annotations alone never select managed mode.
- **Metric schema:** parse `metrics` strictly as a YAML/JSON list with one native gauge, rejecting duplicate/unknown fields and malformed values. Require a valid metric `name`, `type: gauge`, and finite thresholds `0 <= downthreshold < upthreshold`. Optional `source` may only be `modelpod` and optional `aggregation` only `service-avg`, their existing defaults for this gauge scope. Reject histogram/cache-window, activation/deactivation, arbitrary endpoint, and extra metric settings. Reusing the scaler's list schema does not enable its full standalone multi-metric feature set for MRI roles.
- **Optional tuning:** reuse scaler defaults and validate only `combinePolicy: AND`, stabilization windows of 0–3600 seconds, and finite non-negative tolerances. Require cooldowns to satisfy the generated HPA policy-period range of 1–1800 seconds, stricter than the standalone scaler's generic seconds parser. Reject empty/malformed explicit values; omission uses defaults. Tolerances require a compatible HPA feature gate; document that high tolerances can suppress a scaling direction.
- **Conflicts:** reject managed configuration with explicit replicas or the external-role marker, and reject the unselected design's managed input rather than accepting two sources of truth. Runtime discovery must also detect competing autoscalers before activation.

Size Workspace bounds for model parallelism, startup time, quota, and latency objectives. Native metric support also requires the role-specific endpoint and complete-coverage checks below; syntactically valid annotations are not proof that scaling is safe.

### Replica Ownership and Defaulting

Replica ownership has three modes: **fixed** roles specify replicas and MRI enforces them; **managed** roles have nil replicas plus a true top-level gate and a valid role entry in Option #1 or `scaledobject.kaito.sh/auto-provision: "true"` in Option #2, and HPA controls the child; **external** roles have nil replicas with explicit external intent and no managed configuration, leaving control to an external writer. Explicit replicas and managed intent are mutually exclusive. Missing or false `auto-provision` does not itself mean external mode.

Align API markers and base/Helm CRDs, removing unconditional replica defaults from installed schemas. Register **mode-aware mutating admission**: persist the legacy create default of one without autoscaling intent, but preserve nil for managed/external roles. Omission and null may both become absence; neither may become one for these modes. Derive managed intent from the selected input before defaulting: a true top-level gate and a valid role entry for Option #1 or the role annotation map for Option #2. Validate Option #1 gate/policy consistency before defaulting; neither an invalid gate/policy pair nor an unlisted role may acquire managed intent. Reject explicit-count/managed-intent conflicts instead of silently clearing counts. Enable policies only after schema and admission upgrades are ready.

Use `scaledobject.kaito.sh/external-roles`, a strict JSON list such as `["decode"]`, to distinguish external intent from legacy omission. Entries must be unique existing roles with nil replicas and no managed configuration. This separate marker makes external intent explicit because nil/omitted replicas alone must still support legacy defaulting. Preserve previously persisted nil roles through baseline-aware updates or migration. Switching managed → external must add this marker when removing managed configuration; switching to fixed must set explicit replicas. Keep control annotations out of workload templates.

### CRD Changes

Option #2 adds a generic role annotations **spec** field, not a typed autoscaling policy; Option #1 omits that field. Both designs still require the shared replica-defaulting and status/drain changes to `MultiRoleInference` and `InferenceSet`. This documentation-only PR does not implement these changes.

| Resource / field | Current schema | Proposed change |
| --- | --- | --- |
| `MultiRoleInference.spec.roles[].annotations` (`v1alpha1`, **Option #2 only**) | Does not exist. | Add optional Go `Annotations map[string]string` with `json:"annotations,omitempty"`; OpenAPI `type: object` with `additionalProperties: {type: string}` and no default. Document child-metadata-only projection. Generate deep-copy logic for the map and synchronize the base and Helm schemas. |
| `MultiRoleInference.spec.roles[].replicas` (`v1alpha1`) | Optional integer, minimum 1. The Go type and base CRD have no unconditional default, but the Helm CRD sets `default: 1`. | Remove the Helm default and keep both schemas aligned: optional, minimum 1, **no schema default**. Persist the legacy fixed-mode default through mode-aware mutating admission; preserve nil for managed/external roles. No field type change is needed. |
| `MultiRoleInference.status.roles[]` (`v1alpha1`) | Does not exist; status currently contains only `conditions` and `observedGeneration`. | Add optional per-role status, keyed by `type`, for replica ownership, accepted policy, resource identity, metric coverage, and handoff/drain conditions. Keep the existing top-level fields. |
| `InferenceSet.status.drain` (`v1alpha1` and `v1beta1`) | Does not exist; current replica/condition status cannot identify a persisted drain attempt. | Add an optional controller-owned drain record for the single active candidate in each managed role. Persist this before changing routing, and clear it after completed deletion or canceled-drain routing recovery. |

**New status fields:**

- `MultiRoleInference.status.roles[]`: `type` (`prefill` or `decode`), `mode` (`fixed`, `managed`, or `external`), `appliedPolicyDigest`, `inferenceSetRef`, `scaledObjectRef`, `hpaRef`, `desiredReplicas`, `readyReplicas`, `metrics`, and `conditions`. Resource references retain name/UID for cleanup across recreation or policy removal; retain handoff state until the previous writer releases control. `metrics` contains `lastSampleTime`, `expectedWorkspaces`, and `sampledWorkspaces`; unknown observations remain unset, not synthetic zero load. Use a list-map keyed by `type` and standard `metav1.Condition` entries keyed by condition type.
- `InferenceSet.status.drain`: `drainID`, `workspaceRef` (name/UID), `targetReplicas`, `policyDigest`, `phase`, `startedAt`, `acknowledgedAt`, and `conditions`. The candidate/attempt identity must match the serving acknowledgment; revalidate freshness and routing exclusion before deletion rather than trusting a stored timestamp alone. Only the InferenceSet controller writes this record; it observes the serving components' drain acknowledgment through their integration contract. MRI summarizes this state rather than maintaining a second drain state machine.

The Option #2 role annotations map and all new status containers are optional for existing objects. Add the drain schema to **both served InferenceSet versions** so version round-trips do not prune it. The changes require updates to:

- API types and generated deepcopy code under `api/v1alpha1/` and `api/v1beta1/`.
- `config/crd/bases/kaito.sh_multiroleinferences.yaml` and `charts/kaito/workspace/templates/kaito.sh_multiroleinferences.yaml`.
- `config/crd/bases/kaito.sh_inferencesets.yaml` and `charts/kaito/workspace/templates/kaito.sh_inferencesets.yaml`.

**Unchanged schema:** retain `InferenceSet.spec.replicas` (including its default of 1 and minimum of 0), `status.replicas`, `status.readyReplicas`, `status.selector`, and the existing `/scale` paths. Managed policies impose positive bounds without changing standalone InferenceSet semantics. No new resource kind, API version, MRI `/scale`, Workspace CRD field, or KEDA CRD modification is required. Scaler settings live in the top-level role policy, enabled by the MRI metadata gate, for Option #1 or the new role annotations map for Option #2; the external-role intent marker remains on MRI metadata in either case. Neither the gate, scaler policies nor the intent marker belong in a Workspace or pod template.

**Non-CRD work:** role annotation/metric parsing and validation, persisted mode-aware mutation and webhook registration/configuration, child annotation projection, scaler predicates/cleanup, and router/engine drain integration remain controller/webhook changes. Update CRDs and admission together before enabling managed policies; test status round-trips through both served InferenceSet versions as well as persisted MRI defaults.

## Controller-Generated Resources

### 1. Child InferenceSet Annotations

Normalize each role's selected input: validate the top-level gate and translate only listed role policies in Option #1, or validate the role annotation map in Option #2. Project only onto the matching, MRI-owned child InferenceSet **metadata**, including `auto-provision: "true"` only for managed roles. Do not copy the raw MRI policy annotation to children, blindly copy the MRI gate to unlisted roles, fan one role's configuration out to siblings, or forward these annotations to Workspace metadata, workload templates, or pods. Preserve the existing path for ordinary MRI workload annotations, but filter scaler/control keys, including `scaledobject.kaito.sh/auto-provision` and `scaledobject.kaito.sh/roles`, out of that path.

Track the last successfully projected key set per child in controller-owned bookkeeping that survives restarts. On update, remove only previously projected keys absent from the desired map, including stale scaler aliases/settings, while preserving unrelated child annotations. Reject collisions with independently owned metadata rather than taking ownership silently; drift of MRI-owned keys is reconciled from the selected MRI policy. Exclude every role-projected key, as well as scaler/control keys, from all downstream annotation-copy paths. Gate enable/disable projection on writer handoff: disabling removes activation first but retains cleanup identity until the ScaledObject/HPA releases control. Ordinary annotation updates must not reset replicas or recreate autoscalers.

### 2. ScaledObject and HPA

For each opted-in child, the scaler reconciles a ScaledObject targeting that child's `/scale` subresource; KEDA manages its HPA. Reuse existing scaler provisioning and behavior defaults rather than generating another autoscaler in KAITO. Manual autoscalers targeting the same child are conflicts, not resources to adopt.

### 3. Keeping MRI, InferenceSet annotations and ScaledObject in sync

This is **continuous desired-state reconciliation**, not a one-time copy when the child is created. A change to a role's autoscaling configuration in MRI must update that child's managed annotations and every affected field of its managed ScaledObject. Unrelated MRI/workload changes or equivalent normalized policies need not rewrite either autoscaling resource.

```text
MRI policy update (Option #1 metadata or Option #2 spec)
  → MRI controller: validate + normalize the selected role policy
  → patch that role's InferenceSet.metadata.annotations
  → scaler controller observes the annotation change
  → reconcile the existing owned ScaledObject's desired spec
  → KEDA reconciles HPA configuration; HPA writes InferenceSet /scale
```

**Controller responsibilities and update events:**

1. **MRI controller owns projection.** Watch MRI policy/ownership changes and owned-child drift. Option #1 gate and role-policy edits are metadata-only: watch changes to both `scaledobject.kaito.sh/auto-provision` and `scaledobject.kaito.sh/roles`; a `GenerationChangedPredicate` alone can miss them. Option #2 spec changes increment generation, but child annotation drift and the external-role marker still require metadata-aware handling. Compare relevant metadata/spec inputs rather than enqueueing indefinitely on status-only writes. Validate and normalize the desired role policies before projection, then patch only owned keys; remove keys dropped from the desired policy using persisted projection bookkeeping. A failed validation must not partially install the invalid policy or be interpreted as opting out.
2. **Scaler controller owns the managed ScaledObject.** Watch the InferenceSet's relevant annotations, including metadata-only changes that do not increment its generation; watch owned ScaledObject deletion/drift and retry failures. Re-read current child intent on each reconcile. If the object exists, update its controller-managed spec fields in place; do not return early because it was already provisioned. Recompute the desired defaults and remove/reset managed fields no longer requested, while preserving unrelated metadata and detecting ownership conflicts. Do not adopt a manually created autoscaler, change the target UID/name, or delete/recreate the object for an ordinary threshold/bounds/tuning edit.
3. **KEDA owns HPA configuration.** A ScaledObject spec update is the input to KEDA's reconciliation of HPA bounds, metric targets and behavior. KAITO/MRI must not patch the HPA directly or assign a new child replica count to implement an autoscaling-policy edit. The existing HPA remains the replica writer during an in-place managed-policy change; a new minimum/maximum can subsequently change the count through that writer. Updating bounds does not guarantee immediate capacity or bypass drain safety.

| MRI policy edit | Child InferenceSet update | Scaler/KEDA consequence |
|---|---|---|
| Option #1 prefill `max-replicas: "8" → "12"`, or Option #2 prefill `scaledobject.kaito.sh/max-replicas: "8" → "12"` | Only prefill's managed `max-replicas` changes to `"12"` | Patch existing prefill ScaledObject `spec.maxReplicaCount` to 12; KEDA reconciles HPA `maxReplicas`; decode is unchanged |
| Metric name or up/down thresholds change | Replace the managed serialized `metrics` value after normalization | Update the generated scaler trigger metadata; KEDA/external-scaler reconciliation uses the new metric configuration rather than retaining creation-time values |
| Allowed stabilization, cooldown or tolerance changes | Update the corresponding managed tuning keys | Recompute generated ScaledObject HPA behavior/trigger settings and let KEDA reconcile them; defaults must not pin the old settings |
| A setting is removed while managed mode remains enabled | Delete the previously projected key | Recompute the desired ScaledObject using documented defaults, removing/resetting the old managed value; removal must propagate, not preserve stale configuration |
| Managed policy is removed or disabled (Option #1: remove a role entry, or remove all policies and remove/set the gate false, with explicit fixed/external intent) | Disable activation for affected previously managed roles, but retain cleanup identity until handoff completes | Delete only the owned ScaledObject, wait for its HPA/control release, then enter explicitly selected fixed/external mode; do not leave an orphaned writer |
| A role is deleted or its child is recreated with a new UID | Reconcile ownership and projection against the new desired role/UID | Clean up old owned scaler resources and complete handoff before authorizing a new writer; do not treat a reused name as the same target |

Removing a managed policy is not an implicit request to reset replicas to one. Admission still requires explicit fixed replicas or the external-role marker for a deliberate managed-mode exit; malformed input does not trigger cleanup. The detailed ordered handoff is specified below.

**Convergence, retries and observability:** MRI, InferenceSet, ScaledObject and HPA cannot be updated in one atomic API transaction. A valid edit can temporarily leave the child on the new annotation map while its ScaledObject/HPA still uses the last applied configuration. Preserve the single-writer invariant, report reconciliation as pending, and retry from current desired state on API conflicts, restart, resource deletion or missing scaler/KEDA components. Do not declare the policy fully applied merely because the InferenceSet patch succeeded.

Track a controller-owned desired/applied **normalized policy revision** per role, scoped to the MRI/child UID, so progress across projection and scaler reconciliation is observable. This is a proposed reconciliation/status requirement, not an existing public annotation API. Include the selected normalized policy and ownership/mode in revision comparison; do not use changing status or an entire resourceVersion as the desired policy. MRI `status.observedGeneration` alone cannot acknowledge Option #1 metadata-only edits. Publish role-scoped status/events distinguishing policy acceptance, child projection, ScaledObject application and KEDA/HPA readiness; report pending/error until the required downstream state agrees with the current desired revision. On partial failures or intervening edits, converge to the latest desired configuration without resetting replicas or creating a second autoscaler.

**Implementation gap:** the current MRI controller watches MRI and owned InferenceSets and updates children, but its annotation copy is into the child **workload template**, not this proposed role-scoped metadata projection. The new input normalization (including Option #1 gate validation and metadata-only change detection), workload-copy filtering, stale-key bookkeeping and update/status chain must be implemented and tested. The scaler already has annotation-change handling and update/disable cleanup for standalone InferenceSets, but its current MRI-child exclusion prevents using that path unchanged here. Reuse and extend it for opted-in MRI children, owned-object drift/restart recovery and ordered handoff, and test the complete chain. Admission-time defaults alone cannot propagate a later MRI edit.

### 4. MRI Status

MRI writes the new `status.roles[]` fields defined under [CRD Changes](#crd-changes), including per-role mode, applied digest, resource references, desired/ready replicas, metric freshness/coverage, and policy/scaler/metric/control-release/drain conditions. Keep these separate from serving readiness. Use owner-scoped access and avoid unconditional KEDA watches when the optional integration is absent. Operators must stop external writers that cannot be discovered as Kubernetes autoscalers.

## KEDA Autoscaling Integration

### Role Metrics and Scaling Decisions

The [example vLLM gauges](https://github.com/vllm-project/vllm/blob/8407bc0bb6b0061dacb731ae3cc54b6035f112b3/vllm/v1/metrics/loggers.py) do not capture router-only backlog; replica floors mitigate cold starts but cannot guarantee client SLOs.

For each role's validated per-Workspace average, scale up above its up-threshold only when desired replicas are ready; request downscale below its down-threshold subject to stabilization and drain; otherwise hold. Reuse the [scaler's existing control](https://github.com/kaito-project/keda-kaito-scaler/blob/main/pkg/scaledobject/provisioner.go) and one-replica rate limits within positive bounds. Report stalled initialization rather than repeatedly allocating capacity; scale-to-zero behavior is out of scope.

### Metric Collection

- Discover by namespace and child owner UID, with MRI/role labels as additional boundaries. Sum request series within each Workspace, deduplicate parallel-engine views, then average across eligible Workspaces—not workers. Reject unsupported topologies rather than silently changing units.
- Verify role-specific engine endpoints. In [P/D topology](https://github.com/kaito-project/kaito/blob/main/website/docs/prefill-decode-disaggregation.md), prefill vLLM uses 5000; decode's sidecar uses 5000 and vLLM uses **5001**. Confirm Service `/metrics` forwarding or configure internal engine endpoints. Validate metric names, types, units, and labels against the deployed engine/connector versions.
- Require fresh, complete eligible-Workspace coverage (maximum age: two scrape intervals); readiness includes coverage before adding replicas to the denominator. Missing, stale, non-finite, negative, or partially covered gauges are errors, never zero load.
- Propagate errors through KEDA/HPA without synthetic low values or downscaling fallbacks: new policies stay pending; active policies hold and report degradation. Verify caching, composite formulas, and bounds preserve this behavior. Restrict discovery/network access and do not accept arbitrary policy URLs.

Apply these coverage/error semantics to managed role policies without silently changing standalone [service-average behavior](https://github.com/kaito-project/keda-kaito-scaler/blob/main/pkg/aggregator/service_avg_aggregator.go). KV-cache utilization and latency remain monitoring-only in the initial scope; future trigger support must retain per-Workspace draining.

### Replica-Writer Handoffs

1. Match children by role and owner UID; track an applied policy digest for selected-policy updates and drift, and retain the accepted child configuration for recovery. Detect competing autoscalers by target, not name; report `AutoscalerConflict` without adopting or deleting manual resources.
2. **Enter managed mode:** stop MRI enforcement or confirm external-writer release before activating the scaler. New children may bootstrap at the InferenceSet default one; HPA converges to the minimum. Report activation pending until minimum capacity is ready, without making MRI another replica writer.
3. **Update policy:** reconcile in place. Admission rejects invalid updates without replacing the last accepted configuration. If reconciliation finds an invalid stored configuration, retain the accepted child configuration for recovery, suspend unsafe scaling decisions, and report degradation.
4. **Leave managed mode:** disable scaling, remove its ScaledObject/HPA without restoring replicas, and confirm control release **before** fixed enforcement or another writer starts. External mode retains the last count and installs no autoscaler. Keep cleanup identity/watches across removal, feature disablement, retries, restarts, and UID changes; missing components leave handoff pending.

### Scale-Down Barrier

A lower HPA replica target is a request to remove capacity, not permission to terminate active inference. The example role averages cannot prove that a particular Workspace has finished generation or KV transfers. For managed roles, add the following deletion gate to **KAITO's InferenceSet controller**; the scaler continues to provide scaling signals and does not select or delete Workspaces.

1. **Select and record a candidate.** When actual replicas exceed the child target, the InferenceSet controller selects one Workspace using its readiness/upgrade-aware selection. Persist the candidate UID, target count, and attempt identity in `InferenceSet.status.drain` before changing routing, and retain enough ready survivors for the requested count and configured floor.
2. **Stop new assignments.** KAITO requests the role's router/Endpoint Picker to make that candidate ineligible for new requests. Wait for routing membership to converge, while preserving the endpoint and connections needed to finish accepted requests and KV transfers. Do not delete the Workspace or its pods at this point.
3. **Wait for completion.** The serving integration must report a fresh acknowledgment for that candidate and drain attempt: no queued/accepted requests, active generation, or outstanding KV transfers remain, and no new assignments can arrive. This requires a drain request/status contract with the router and inference/connector components; scraping a role-average gauge is not sufficient.
4. **Recheck and delete.** KAITO verifies the same candidate UID, valid acknowledgment, current target, and surviving ready capacity, then deletes that Workspace. Missing/stale status or timeout leaves it running and reports drain pending/failed; timeout must not force deletion. On restart, resume from recorded state. Coordinate with rolling upgrades, and cancel the drain and restore routing if scale-up retains the candidate.

Until this serving integration and failure tests are available, keep managed-role downscale disabled and offer only observation or scale-up preview. Cooldowns, PDBs, and termination grace are not substitutes for this gate.

## User Experience

### Configure and Monitor

After this design is implemented, install compatible CRDs/admission and the optional scaler before applying the MRI configuration above. The proposed MRI policy integration is not implemented today: current CRDs do not support the Option #2 role annotations field, Option #1 policy normalization/projection is not implemented, and current scaler auto-provisioning skips MRI children. Select workload-appropriate bounds and thresholds; begin with observation or scale-up-only operation until the drain integration is available and tested.

Inspect MRI role status and the child resources to distinguish policy rejection, metric loss, pending initialization, writer handoff, and draining from serving readiness:

```bash
kubectl get multiroleinference phi-4-mini -n default -o yaml
kubectl get inferencesets -n default
kubectl get scaledobjects,hpa -n default
```

Change the selected input on MRI (the top-level `scaledobject.kaito.sh/auto-provision` gate and `scaledobject.kaito.sh/roles` for Option #1 or `spec.roles[].annotations` for Option #2) to update policy; do not edit generated children or HPA-owned replica counts. Follow the [continuous update chain](#3-keeping-mri-inferenceset-annotations-and-scaledobject-in-sync) and verify both child annotations and the existing ScaledObject converge. When disabling management, explicitly select fixed replicas or the external-role marker and wait for writer release.

### Upgrade and Rollback

- **Enable in stages:** install aligned CRDs and mode-aware admission before accepting policies; then enable child-policy/scaler integration and validated metrics. Enable downscale only after drain failure tests pass, and publish the tested component versions.
- **KAITO downgrade:** while compatible KAITO still runs, release managed/external writers and switch roles to explicit, capacity-appropriate fixed counts. Confirm ScaledObject/HPA cleanup or external-writer release **before** MRI enforces counts; verify persisted non-nil counts and remove the selected managed policy (both top-level gate and role-policy annotations for Option #1 or role settings for Option #2) and the external-role marker before downgrading chart/CRDs/controller. Do not rely on an older schema pruning the new annotations field to stop an existing HPA. External mode is not a safe legacy downgrade target because Helm can default nil to one.
- **Scaler-only rollback:** retain compatible KAITO/schema/admission, finish managed cleanup, then start an external writer or enforce fixed counts. Do not remove the scaler while its HPA still controls replicas.

## Implementation Checklist

KAITO already creates role-specific InferenceSets with `/scale` and skips replica enforcement for nil role counts. The scaler already supports structured metrics, readiness-gated scale-up, HPA rate limits, standalone annotation updates/disable cleanup, and MRI-owner-aware shared-EPP lookup. The checklist covers the remaining integration work, not reimplementation of these capabilities.

| Phase | Repository | Task | Status |
| --- | --- | --- | --- |
| **1. Configuration** | **kaito** | Select one API design: implement top-level gate validation and strict role-policy parsing/normalization for Option #1, or add optional `spec.roles[].annotations` with map deepcopy/schema changes for Option #2. Synchronize all shared base/Helm schema changes. Align [Helm defaults](https://github.com/kaito-project/kaito/blob/main/charts/kaito/workspace/templates/kaito.sh_multiroleinferences.yaml) and the [base CRD](https://github.com/kaito-project/kaito/blob/main/config/crd/bases/kaito.sh_multiroleinferences.yaml); add mode-aware mutation to the currently [validating-only MRI admission](https://github.com/kaito-project/kaito/blob/main/internal/webhook/workspace/webhooks.go). Helm currently defaults omitted/null role counts to one; the base CRD does not. Add MRI `status.roles[]` and regenerate both CRD manifests; strictly validate the selected role policy/metrics, watch metadata-only MRI edits and child drift, project only to each child's metadata with restart-safe stale-key cleanup, filter all Workspace/pod copy paths, and record revision-aware status/handoffs. | TODO |
| **2. Scaling integration** | **keda-kaito-scaler** | Admit opted-in MRI children through controller predicates; reuse/extend annotation-change, in-place ScaledObject update and removal reconciliation with owned-object drift/restart recovery; extend cleanup for ordered writer release and require fresh, complete metric coverage. Current averaging skips failed Services, treats partially missing metrics as zero, and clamps negative averages. | TODO |
| | **kaito + keda-kaito-scaler** | Wire and verify role-specific engine endpoints, metric identity, and Workspace-level aggregation. | TODO |
| **3. Safe scale-down** | **kaito**, plus router/engine/connector integration | Add `InferenceSet.status.drain` to both served versions and regenerate both CRD manifests; implement persisted candidate selection, routing exclusion, drain acknowledgment, and deletion rechecks. Keep managed-role downscale disabled until this contract is available. | TODO |
| **4. Validation** | **kaito + keda-kaito-scaler** | Use the adjacent examples as equivalence fixtures for the documented normalized child workload fields, canonical scaler annotations and ScaledObject spec under the same versions/defaults; exclude runtime identity/status and unrelated bookkeeping. This does not require supporting both inputs in production. Test the selected input parser (and role-map round-trips/deepcopy for Option #2); for Option #1, cover true plus valid/nonempty policies, missing/false gate with nonempty policies, true gate alone/empty map, invalid gate values, unlisted-role isolation, and metadata-only gate disablement with explicit fixed/external handoff and owned scaler cleanup. Test key normalization/conflicts, strict metric parsing, projection isolation/stale removal, metadata-only MRI/child updates, in-place bounds/threshold/tuning changes, field removal/default normalization, partial failures/restarts and current-policy status, and persisted replica modes through base/Helm schemas; test new status round-trips through served API versions, single-writer handoffs, restart cleanup, and no downscale on missing/partial/stale metrics. Exercise drain timeout/restart, scale-up cancellation, and rolling upgrades under active requests/KV transfers. Preserve fixed/standalone behavior; compare client latency/errors and GPU cost with fixed capacity. | TODO |

## References

- [MultiRoleInference for P/D Disaggregated Inference](20260424-multiroleinference-pd-disaggregation.md)
- [InferenceSet Autoscaling Proposal](20250918-introduce_inferenceset_autoscaling.md)
- [Role-Aware Autoscaling Design Note](https://github.com/andyzhangx/demo/blob/fecf817fb2f2776d9409f45964add9b6c13bf484/llm/kaito-llm-d/kaito-role-aware-autoscaling-for-pd.md)
- [keda-kaito-scaler](https://github.com/kaito-project/keda-kaito-scaler)
- [KAITO P/D Deployment Guide](https://github.com/kaito-project/kaito/blob/main/website/docs/prefill-decode-disaggregation.md)
