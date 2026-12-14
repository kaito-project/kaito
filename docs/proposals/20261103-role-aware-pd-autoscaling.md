---
title: Role-aware autoscaling for prefill/decode disaggregation
authors:
  - "@andyzhangx"
reviewers: []
creation-date: 2026-11-03
last-updated: 2026-12-14
status: provisional
see-also:
  - 20250918-introduce_inferenceset_autoscaling.md
  - 20260424-multiroleinference-pd-disaggregation.md
---

# Role-Aware Autoscaling for Prefill/Decode Inference

## Goal and Scope

Scale prefill and decode independently because their workloads and capacity requirements differ. Users configure each role on `MultiRoleInference` (MRI), while KAITO and KEDA manage the corresponding child resources.

One replica is one **Workspace**, which may span multiple GPUs/nodes. This design supports positive replica bounds and one native gauge per role. Scale-to-zero, node scaling and additional scaling signals are out of scope.

## Design Overview

```text
MultiRoleInference: per-role policy
  ├─ Prefill InferenceSet → ScaledObject → HPA → prefill replicas
  └─ Decode InferenceSet  → ScaledObject → HPA → decode replicas
```

| Component | Responsibility |
| --- | --- |
| MRI controller | Validate role policy and continuously project it to child InferenceSets: annotations for Options #1/#2, typed `spec.scaling` for Option #3. |
| `keda-kaito-scaler` | Read the selected child policy format and reconcile one ScaledObject per opted-in role; Option #3 requires a typed-policy reader. |
| KEDA / HPA | Configure autoscaling and write the child InferenceSet's `/scale`. |
| InferenceSet controller | Create/remove Workspaces and coordinate safe scale-down with the serving layer. |
| Router / Endpoint Picker | Route requests and stop new assignments to a draining Workspace; never write replica counts. |

**Only one component may write a role's replicas.** Fixed roles remain MRI-controlled; autoscaled roles omit `replicas` and give control to the HPA. Existing externally managed roles retain explicit external intent (`scaledobject.kaito.sh/external-roles` for Options #1/#2, typed `scaling.mode: External` for Option #3), rather than treating a missing policy as permission for another writer. Changing ownership requires the old writer to release control first.

All three options retain the child InferenceSet → ScaledObject → HPA scaling architecture, but differ in API surface and policy transport. Options #1/#2 use child annotations; Option #3 uses a typed child policy. Select **one** as the supported MRI input; do not combine them or rely on precedence rules. Option #3 is an additional design choice, not an implemented feature.

## Configuration Options

The examples use the same workload and effective scaling policy. Values are illustrative, not defaults. For roles with autoscaling enabled, leave replicas unset so the HPA—not the MRI controller—controls the replica count.

### Option #1: Top-Level Role Policy

Store a role-keyed policy in MRI annotations. The top-level gate enables only roles listed in the map, not all roles implicitly. This needs no new role annotations field, but requires a dedicated parser.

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

Add optional `spec.roles[].annotations` and reuse the scaler's existing keys. This keeps policy next to each role, but requires an API/CRD schema addition.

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

### Option #3: Typed Role-Level Scaling API

Add a typed `spec.roles[].scaling` object instead of exposing scaler annotation keys or serialized YAML. MRI projects each role's policy to a new typed **child `InferenceSet.spec.scaling`** field; `keda-kaito-scaler` consumes that field and retains the existing ScaledObject/HPA integration. This option removes scaling-policy annotations from the new MRI path end to end, rather than merely renaming an annotation map.

The following fields and enum values are **proposed API additions, not currently supported configuration**. Implementing this option requires MRI and InferenceSet API/CRD changes plus scaler changes. Reuse the existing metric semantics and validation; the structured representation is not a new autoscaling algorithm.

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
    scaling:
      mode: Auto
      minReplicas: 1
      maxReplicas: 8
      metric:
        name: vllm:num_requests_waiting
        type: Gauge
        scaleUpThreshold: 8
        scaleDownThreshold: 1
  - type: decode
    instanceType: Standard_NC24ads_A100_v4
    scaling:
      mode: Auto
      minReplicas: 2
      maxReplicas: 16
      metric:
        name: vllm:num_requests_running
        type: Gauge
        scaleUpThreshold: 24
        scaleDownThreshold: 4
```

Use one metric object because this proposal supports one gauge per role. Numeric bounds and thresholds are schema-validated values, not strings; enforce the same effective policy as the other options. A proposed `scaling.mode` makes replica ownership explicit while retaining the existing role `replicas` field:

| Mode | MRI role configuration | Replica writer |
| --- | --- | --- |
| `Fixed` | `replicas: N`; no Auto policy fields | MRI controller |
| `Auto` | Omit `replicas`; require `minReplicas`, `maxReplicas` and `metric` | HPA created through the managed ScaledObject |
| `External` | Omit `replicas` and Auto policy fields; explicit external-management intent | External autoscaler/controller |

For new fixed roles, preserve the existing default of one when no count is supplied. During migration, absence of `scaling` must preserve recognized existing ownership rather than silently convert an externally managed role to fixed replicas. Option #3 uses typed `External` intent, not the `scaledobject.kaito.sh/external-roles` input used by the annotation options. Do not silently accept both as competing ownership declarations.

```text
MRI.spec.roles[].scaling                 user-owned role policy
  → child InferenceSet.spec.scaling      MRI-controlled typed projection
  → keda-kaito-scaler                    policy and metric handling
  → ScaledObject → HPA
  → child InferenceSet /scale → Workspaces
```

Users configure the MRI, not a second independent policy on its children. Reconcile child policy changes back to the parent-owned desired state and report conflicts; do not continually reset an Auto child's desired replicas to `minReplicas`. Establish initial capacity during activation while enforcing single-writer ownership. This design does not move autoscaling decisions or ScaledObject ownership into the MRI controller and does not require an MRI `/scale` endpoint.

A typed MRI API that still generates child annotations is a possible transitional adapter, but it is **not** the end-to-end typed Option #3 described here. Ordinary bookkeeping annotations and KEDA trigger metadata are not prohibited; the distinction concerns scaling-policy and ownership configuration on the new MRI path.

### Common Effective Policy

All three examples produce the same workload configuration and effective scaling policy:

| Child InferenceSet / ScaledObject target | Workspace bounds | Gauge | Up / down thresholds |
| --- | --- | --- | --- |
| `phi-4-mini-prefill` | 1–8 | `vllm:num_requests_waiting` | 8 / 1 |
| `phi-4-mini-decode` | 2–16 | `vllm:num_requests_running` | 24 / 4 |

For Options #1/#2, MRI normalizes the selected input into existing `scaledobject.kaito.sh/*` keys on **child InferenceSet metadata only**, not Workspace/pod annotations. Option #1 converts the role map into each child's own opt-in, bounds and serialized metrics; it never copies the raw map or broadcasts the parent gate. For Option #3, MRI projects `scaling` into the child's typed policy instead; no scaling-policy annotation adapter is emitted. The scaler reads the selected child representation and normalizes it to the same effective policy, rather than parsing the parent MRI.

## Key Behaviors

- **Policy updates and ownership:** continuously apply each role's policy changes, including annotation-only edits, without affecting other roles. Keep one replica writer; release the old writer before switching ownership, without taking over manually managed autoscalers.
- **Scaling decisions:** use fresh, complete per-Workspace metrics. Scale up above the upper threshold when existing desired capacity is ready, scale down below the lower threshold with stabilization, and otherwise hold, within configured bounds/rate limits. Missing or invalid metrics must not trigger scale-down.
- **Safe scale-down:** before deleting a Workspace, stop new assignments, confirm active requests and KV transfers have completed, and recheck that removal is still needed. If draining cannot be confirmed, keep it running. Enable downscale only after the serving integration is tested.

## API and Compatibility Requirements

- Validate the complete policy before projection: known unique roles, consistent opt-in, no competing replica writer, positive ordered replica bounds, and one gauge with finite nonnegative lower threshold strictly below the upper threshold. For Options #1/#2 these are `1 <= min-replicas <= max-replicas` and `0 <= downthreshold < upthreshold`; Option #3 uses the equivalent typed `minReplicas`/`maxReplicas` and `scaleDownThreshold`/`scaleUpThreshold`. Enforce its mode-specific required/forbidden fields and reject Auto/External roles with explicit replicas. Invalid updates must not partially apply or implicitly disable autoscaling. Reuse scaler validation/defaults instead of introducing a second tuning model.
- Align base and Helm CRDs with **mode-aware mutating admission**: managed/external roles must keep omitted replicas nil after API-server persistence; new fixed roles retain the legacy default one. Remove the unconditional role default and preserve existing ownership during migration. Option #1 needs this shared defaulting work too.
- Expose per-role ownership, policy convergence, scaling readiness and blocked-drain state through status. Detailed status fields and drain protocol belong in the implementation design, not this proposal's core API decision.
- Keep standalone InferenceSet behavior, existing fixed MRI behavior and the child `/scale` interface compatible. No new resource kind or MRI `/scale` is needed.
- Before a KAITO downgrade, release autoscaler/external ownership and persist explicit fixed counts while the compatible controller is still running. External mode is not a safe legacy downgrade target because old schema defaults can turn nil into one. A scaler-only rollback must also release its HPA before another writer takes over.

## Implementation To-do

Select one MRI configuration option before implementation. The common work below applies to all three; the input-specific work must match the selected option rather than implementing multiple policy sources with precedence rules.

### Common Work

- [ ] **KAITO admission, APIs/CRDs and Helm chart:** validate the complete policy and replica ownership; align mode-aware defaulting across base/Helm schema and admission so persisted Auto/external replicas remain nil and fixed roles retain compatible defaults. Update generated code and status support without changing the child `/scale` interface.
- [ ] **KAITO MRI controller:** continuously reconcile each role's policy, including updates/removals, without affecting other roles or overwriting HPA-owned replicas. Preserve unrelated metadata, coordinate single-writer handoffs and report role status.
- [ ] **`keda-kaito-scaler` controller:** enable opted-in MRI children, reconcile their ScaledObjects in place, and clean up only owned resources on disablement. Watch changes to the selected policy input; preserve standalone InferenceSet behavior and reject conflicting manual autoscalers.
- [ ] **`keda-kaito-scaler` metrics path:** discover role-specific engine endpoints, aggregate by Workspace, and enforce fresh/complete coverage and capacity-readiness checks before scaling decisions.
- [ ] **KAITO InferenceSet controller:** drain a selected Workspace before deletion, retain progress across reconciliation/restarts, and recheck the desired replica count before completing removal.
- [ ] **Serving integration — router/EPP and engine/KV-transfer layer:** stop new assignments to the selected Workspace and expose confirmation that accepted requests and KV transfers have completed. Keep downscale disabled until this integration is validated.
- [ ] **Tests across KAITO and the scaler:** cover persisted defaults with base/Helm installs, role-isolated updates, invalid-policy rejection, ownership handoffs, missing metrics, restart recovery, safe draining and rollback.
- [ ] **Deployment and user documentation:** document compatible component versions, the selected configuration format, rollout order and safe downgrade; verify fixed MRI and standalone InferenceSet compatibility.

### Option-Specific Work

| Selected option | Additional implementation and validation |
| --- | --- |
| **Option #1** | Parse top-level role-map annotations; watch annotation-only edits; normalize each role into child annotations. Test that the parent gate does not opt in unlisted roles. Do not add a role annotations/scaling field for this input. |
| **Option #2** | Add optional `spec.roles[].annotations` to the MRI API/CRDs and generated code; validate supported scaling keys and serialized metrics; project to child annotations. Test role-local updates/removals and preservation of unrelated metadata. |
| **Option #3** | Add typed MRI role `scaling` and child InferenceSet `spec.scaling`, including served-version conversion, generated schemas/code, mode-aware validation/defaulting and status. Project typed policy only; teach the scaler to read/watch it and opt in managed MRI children. Test `Fixed`/`Auto`/`External` exclusivity, typed projection, ownership migration and legacy-input conflicts. Do not emit scaling-policy annotations for this path. |

For Option #3, keep the existing annotation input for standalone InferenceSets during migration, with explicit conflict handling if typed and legacy policy coexist. Reject ambiguous combinations rather than silently prioritizing one source. Share normalized policy validation/metric semantics between typed and legacy readers. Coordinate installation/upgrade order so every controller and served CRD version understands the new fields before enabling typed MRI policies.

Reuse KEDA's existing ScaledObject/HPA integration; none of these options requires a new KEDA API or upstream KEDA controller changes.

## References

- [MultiRoleInference P/D proposal](20260424-multiroleinference-pd-disaggregation.md)
- [InferenceSet autoscaling proposal](20250918-introduce_inferenceset_autoscaling.md)
- [keda-kaito-scaler configuration](https://github.com/kaito-project/keda-kaito-scaler#multi-metric-example)
- [KAITO P/D deployment guide](https://github.com/kaito-project/kaito/blob/main/website/docs/prefill-decode-disaggregation.md)
