---
title: Role-aware autoscaling for prefill/decode disaggregation
authors:
  - "@andyzhangx"
reviewers: []
creation-date: 2026-11-03
last-updated: 2026-12-16
status: provisional
see-also:
  - 20250918-introduce_inferenceset_autoscaling.md
  - 20260424-multiroleinference-pd-disaggregation.md
---

# Role-Aware Autoscaling for Prefill/Decode Inference

## Goal and Scope

**Phasing:** the configuration alternatives, adapter behavior and implementation checklist below define **Phase 1**. If Option #3 is selected, the [Phase 2 follow-up](#phase-2-coordinated-scaling) proposes opt-in MRI-level coordinated scaling with a different replica decision path. It is not required for Phase 1 and does not change existing independent autoscaling.

Scale prefill and decode independently because their workloads and capacity requirements differ. Users configure each role on `MultiRoleInference` (MRI), while KAITO and KEDA manage the corresponding child resources.

One replica is one **Workspace**, which may span multiple GPUs/nodes. This design supports positive replica bounds and one metric per role, using the existing scaler-supported gauge or histogram type. Phase 1 excludes scale-to-zero, direct node provisioning/scaling, user-configurable multi-metric policies per role, and metric types beyond the existing Gauge/Histogram semantics. The initial Phase 2 coordinator may combine internally defined workload and readiness signal.

**Preserve existing InferenceSet autoscaling functionality.** All three options terminate in the existing child InferenceSet annotations. Option #3 adds a typed MRI-facing API and MRI-controller translation only: no new InferenceSet scaling fields, CRD changes, typed-policy reader, or changes to the existing scaler/ScaledObject/HPA policy semantics.

## Design Overview

```text
MultiRoleInference: per-role policy
  ├─ Prefill InferenceSet → ScaledObject → HPA → prefill replicas
  └─ Decode InferenceSet  → ScaledObject → HPA → decode replicas
```

| Component | Responsibility |
| --- | --- |
| MRI controller | Validate role policy and continuously project it to the existing child InferenceSet annotations for all three options. |
| `keda-kaito-scaler` | Consume the existing child annotations and reconcile one ScaledObject per opted-in role, using the existing autoscaling functionality. |
| KEDA / HPA | Configure autoscaling and write the child InferenceSet's `/scale`. |
| InferenceSet controller | Create/remove Workspaces and coordinate safe scale-down with the serving layer. |
| Router / Endpoint Picker | Route requests and stop new assignments to a draining Workspace; never write replica counts. |

**Only one component may write a role's replicas.** Fixed roles remain MRI-controlled; autoscaled roles omit `replicas` and give control to the HPA. Existing externally managed roles retain their existing explicit external intent (`scaledobject.kaito.sh/external-roles`), rather than treating a missing policy as permission for another writer. A typed scaling policy must not conflict with recognized external management. Changing ownership requires the old writer to release control first.

All three options retain the same child annotation → ScaledObject → HPA scaling architecture and differ only in the MRI-facing configuration format and its parsing/translation. Select **one** as the supported MRI input; do not combine them or rely on precedence rules. Option #3 is an additional design choice, not an implemented feature.

## Configuration Options

The three main examples use the same workload and effective gauge-based scaling policy; the Histogram variant below illustrates an alternative metric. Values are illustrative, not defaults. For roles with autoscaling enabled, leave replicas unset so the HPA—not the MRI controller—controls the replica count.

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

Add a typed `spec.roles[].scaling` object instead of exposing scaler annotation keys or serialized YAML to MRI users. The **MRI controller translates this object into the existing `scaledobject.kaito.sh/*` annotations on each child InferenceSet**. The existing annotation-based autoscaling path consumes those annotations exactly as before. There is no `InferenceSet.spec.scaling` addition and no typed-policy input for the scaler.

The following fields are **proposed MRI API additions, not currently supported configuration**. Implementing this option requires MRI API/CRD/admission changes and MRI-controller translation, not changes to the InferenceSet API or autoscaling functionality. Reuse the existing metric semantics and validation; the structured representation is not a new autoscaling algorithm.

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
      minReplicas: 2
      maxReplicas: 16
      metric:
        name: vllm:num_requests_running
        type: Gauge
        scaleUpThreshold: 24
        scaleDownThreshold: 4
```

Use one metric object per role, with `metric.type` set to **`Gauge` or `Histogram`**. MRI translates the type to the existing annotation value; it does not collect metrics, calculate window averages or implement a new scaling algorithm. Numeric bounds and thresholds are schema-validated values, not strings; enforce the same effective policy as the other options. **Presence of a valid `scaling` object enables autoscaling.** The existing role `replicas` field remains the fixed-count input, and the two fields are mutually exclusive.

For `Histogram`, optional **`metric.metricCacheWindow`** is a positive integer window duration in **seconds**, mapped to the existing metric's `metriccachewindow`. If omitted, omit the annotation field and let the existing scaler apply its default (**300 seconds** today). Reject this field for `Gauge`; do not silently ignore it. The existing scaler derives a windowed mean as **delta sum / delta count**, not a percentile such as P95/P99. Threshold units follow the metric: a histogram of seconds uses thresholds in seconds.

For example, replace the prefill role's `scaling.metric` in the main Option #3 example with this proposed Histogram variant, retaining its replica bounds and leaving decode unchanged:

```yaml
# Alternative spec.roles[prefill].scaling.metric; not a complete manifest.
name: vllm:request_queue_time_seconds
type: Histogram
scaleUpThreshold: 30
scaleDownThreshold: 1
metricCacheWindow: 300
```

The MRI controller serializes that metric into the existing child InferenceSet annotation (the opt-in and replica-bound annotations remain as in the main example):

```yaml
scaledobject.kaito.sh/metrics: |
  - name: vllm:request_queue_time_seconds
    type: histogram
    upthreshold: 30
    downthreshold: 1
    metriccachewindow: 300
```

Options #1/#2 can express the same alternative using the existing lowercase `histogram` type and `metriccachewindow` field in their serialized metric. The three main Gauge examples remain equivalent; this variant is a different policy, not an additional simultaneous metric.

| MRI role configuration | Behavior / replica writer |
| --- | --- |
| Valid `scaling`; no `replicas` | Enable managed autoscaling through the existing annotations; HPA writes child replicas |
| No `scaling`; explicit `replicas: N` | Existing fixed-count behavior; MRI writes replicas, subject to safe ownership handoff |
| Neither field present | Preserve existing default/ownership behavior; new fixed roles default to one, while recognized externally managed roles retain external ownership |
| Both `scaling` and explicit `replicas` present | Admission rejects the configuration; do not silently ignore `replicas` or treat it as an initial count |

Reject an empty `scaling: {}` or an incomplete/invalid policy; presence alone is not sufficient without valid bounds and a metric. When `scaling` is present, neither schema nor admission may inject `replicas: 1`. The persisted object must keep replicas unset, and the MRI reconciler must not write an HPA-owned desired count.

Deleting `scaling` is an ownership transition, not permission to immediately reset replicas to the default one. A transition from managed autoscaling back to MRI-controlled fixed replicas must specify the target `replicas` in the same update; do not let defaulting invent that target. Remove only MRI-owned managed policy, wait for the old autoscaler/HPA to release ownership, then apply the requested fixed count. If transferring to an existing external manager instead, preserve its explicit intent and coordinate the same single-writer handoff. Merely omitting `scaling` never opts into external management.

```text
MRI.spec.roles[].scaling                 user-owned typed role policy
  → MRI-controller translation
  → child InferenceSet annotations      existing scaledobject.kaito.sh/* keys
  → keda-kaito-scaler                    existing annotation-based handling
  → ScaledObject → HPA
  → child InferenceSet /scale → Workspaces
```

Users configure the MRI, not a second independent policy on its children. Reconcile the MRI-owned child annotations to the parent policy, preserve unrelated metadata and report conflicts; do not continually reset an autoscaled child's desired replicas to `minReplicas`. Establish initial capacity during activation while enforcing single-writer ownership. This design does not move autoscaling decisions or ScaledObject ownership into the MRI controller and does not require an MRI `/scale` endpoint.

**Annotation projection is the intended Option #3 implementation, not a temporary adapter.** The MRI controller serializes the typed policy into the same effective child annotations produced by Options #1/#2:

| MRI input (`scaling`) | Existing child annotation / serialized metric |
| --- | --- |
| Valid `scaling` object present | `scaledobject.kaito.sh/auto-provision: "true"` |
| `minReplicas` / `maxReplicas` | `scaledobject.kaito.sh/min-replicas` / `max-replicas`, encoded as strings |
| `metric.name` | `name` in the single-element list serialized in `scaledobject.kaito.sh/metrics` |
| `metric.type: Gauge` / `Histogram` | Existing metric `type: gauge` / `histogram`, respectively |
| `metric.scaleUpThreshold` / `scaleDownThreshold` | Existing numeric `upthreshold` / `downthreshold` |
| `metric.metricCacheWindow` (Histogram only) | Existing numeric `metriccachewindow`, in seconds; omit when unset to preserve the scaler default |

Without a managed scaling policy, do not emit managed-auto-provision annotations; coordinate removal of only MRI-owned managed policy during handoff, leaving external/manual resources alone. The scaler receives no new fields, annotation keys, enum values or threshold semantics.

### Common Effective Policy

The three main Gauge examples produce the same workload configuration and effective scaling policy:

| Child InferenceSet / ScaledObject target | Workspace bounds | Gauge | Up / down thresholds |
| --- | --- | --- | --- |
| `phi-4-mini-prefill` | 1–8 | `vllm:num_requests_waiting` | 8 / 1 |
| `phi-4-mini-decode` | 2–16 | `vllm:num_requests_running` | 24 / 4 |

For all three options, MRI normalizes the selected input into existing `scaledobject.kaito.sh/*` keys on **child InferenceSet metadata only**, not Workspace/pod annotations. Option #1 converts the role map into each child's own opt-in, bounds and serialized metrics; it never copies the raw map or broadcasts the parent gate. Option #3 converts its typed fields to those same annotations. The scaler continues to read only its existing annotation format; it does not parse the parent MRI or a new child spec field.

### Trade-offs and Recommendation

| MRI input | Advantages | Costs / limitations |
| --- | --- | --- |
| **#1: Top-level annotations** | No new policy spec field; lightweight experimental entry point. | Serialized YAML needs custom parsing/validation; policy is separate from roles. Annotation-only edits generally do not advance generation, so watches and policy-convergence reporting must cover them explicitly. |
| **#2: Role annotations** | Role-local; spec edits advance generation; reuses existing keys. | Still requires an MRI CRD/API addition, while retaining string-based bounds and serialized metrics. |
| **#3: Typed role scaling** | Discoverable schema, structured diffs and stronger validation; policy and `replicas` exclusivity are explicit. | Requires coordinated MRI CRD/admission/controller upgrades, deterministic annotation serialization and a versioned API contract. |

**Recommend Option #3 for the long-term user API, while retaining annotations as the existing child/scaler interface.** Option #1 suits an experimental API; Option #2 is useful if general role-level metadata is independently needed, but otherwise pays the CRD evolution cost without full typed-policy benefits. Annotations can be validated and become compatibility contracts once published; typed fields do not automatically provide fine-grained field ownership or runtime safety.

All options still need ownership-aware replica defaulting, single-writer handoff, MRI-child scaler integration and safe downscale. None changes scaling performance or requires a new InferenceSet policy API or KEDA behavior. Select one MRI policy source rather than introducing typed/annotation precedence rules.

## Key Behaviors

- **Policy updates and ownership:** continuously apply each role's policy changes, including annotation-only edits, without affecting other roles. Keep one replica writer; release the old writer before switching ownership, without taking over manually managed autoscalers.
- **Scaling decisions:** use fresh, complete per-Workspace metrics. Scale up above the upper threshold when existing desired capacity is ready, scale down below the lower threshold with stabilization, and otherwise hold, within configured bounds/rate limits. Missing or invalid metrics must not trigger scale-down.
- **Safe scale-down:** before deleting a Workspace, stop new assignments, confirm active requests and KV transfers have completed, and recheck that removal is still needed. If draining cannot be confirmed, keep it running. Enable downscale only after the serving integration is tested.

## API and Compatibility Requirements

- Validate the complete policy before projection: known unique roles, consistent opt-in, no competing replica writer, positive ordered replica bounds, and one supported metric with finite nonnegative lower threshold strictly below the upper threshold. For Options #1/#2 these are `1 <= min-replicas <= max-replicas` and `0 <= downthreshold < upthreshold`; Option #3 uses the equivalent typed `minReplicas`/`maxReplicas` and `scaleDownThreshold`/`scaleUpThreshold`. For Option #3, require complete bounds and a metric, reject empty `scaling`, and enforce mutual exclusion between `scaling` and explicit `replicas`. Reject policy that conflicts with recognized external ownership; do not silently select a replica writer. Invalid updates must not partially apply or implicitly disable autoscaling. Reuse scaler validation/defaults instead of introducing a second tuning model.
- **Metric types and windows:** accept only `gauge` / `histogram` in Options #1/#2 and `Gauge` / `Histogram` in Option #3. A supplied histogram window (`metriccachewindow` or typed `metricCacheWindow`) must be a positive integer number of seconds; omit it when unset to retain existing scaler defaulting. Reject a window on a gauge and unsupported types such as Counter/Summary. Use the existing gauge and histogram aggregation behavior; MRI only validates/translates policy, and does not add percentile, multi-metric or aggregation-override APIs.
- Align base and Helm CRDs with **policy- and ownership-aware mutating admission**: managed/external roles must keep omitted replicas nil after API-server persistence; new fixed roles retain the legacy default one. In Option #3, valid `scaling` prevents replica defaulting; an update removing it to return to fixed replicas requires an explicit target count rather than an injected default. Remove the unconditional role default and preserve existing ownership during migration. Option #1 needs this shared defaulting work too.
- Expose per-role ownership, policy convergence, scaling readiness and blocked-drain state through status. Detailed status fields and drain protocol belong in the implementation design, not this proposal's core API decision.
- Keep standalone InferenceSet behavior, existing fixed MRI behavior and the child `/scale` interface compatible. No new resource kind or MRI `/scale` is needed.
- Before a KAITO downgrade, release autoscaler/external ownership and persist explicit fixed counts while the compatible controller is still running. External ownership is not a safe legacy downgrade target because old schema defaults can turn nil into one. A scaler-only rollback must also release its HPA before another writer takes over.

## Phase 1 Implementation To-do

Select one MRI configuration option before implementation. The common work below applies to all three; the input-specific work must match the selected option rather than implementing multiple policy sources with precedence rules.

### Common Work

- [ ] **KAITO MRI API/admission, CRDs and Helm chart:** validate the complete policy and replica ownership; align policy- and ownership-aware defaulting across the MRI schema and admission so persisted autoscaled/external role replicas remain nil and fixed roles retain compatible defaults. Update MRI-generated code and status as needed; do not change the InferenceSet schema or `/scale` interface.
- [ ] **KAITO MRI controller:** continuously reconcile each role's existing child annotations, including updates/removals, without affecting other roles or overwriting HPA-owned replicas. Preserve unrelated metadata, coordinate single-writer handoffs and report role status.
- [ ] **Existing autoscaling integration:** verify that annotated MRI children can reach the existing scaler reconciliation path. The currently documented MRI-child exclusion is an integration prerequisite to resolve explicitly, not a reason to add a new policy reader or redesign autoscaling. Any required child opt-in/watch wiring must preserve standalone InferenceSet behavior and the existing annotation, metric, ScaledObject/HPA and replica semantics; report unsupported integration instead of claiming annotations alone enable an excluded child.
- [ ] **Existing runtime safety:** validate the readiness, metric coverage, ownership and drain prerequisites described above against the existing runtime. Do not introduce a new InferenceSet/scaler algorithm or drain implementation as part of the MRI API adapter; if a required safety capability is unavailable, hold downscale and track that work separately.
- [ ] **Tests:** cover MRI persisted defaults with base/Helm installs, role-isolated annotation updates, invalid-policy rejection, preservation of unrelated metadata, ownership handoffs and equivalence with existing InferenceSet annotation inputs for both gauge and histogram metrics, including window omission/defaults and invalid type/window combinations. Verify that standalone InferenceSet autoscaling remains unchanged.
- [ ] **Deployment and user documentation:** document compatible integration versions, the selected MRI configuration format, rollout order and safe downgrade.

### Option-Specific Work

| Selected option | Additional implementation and validation |
| --- | --- |
| **Option #1** | Parse top-level role-map annotations; watch annotation-only edits; normalize each role into child annotations. Test that the parent gate does not opt in unlisted roles. Do not add a role annotations/scaling field for this input. |
| **Option #2** | Add optional `spec.roles[].annotations` to the MRI API/CRDs and generated code; validate supported scaling keys and serialized metrics; project to child annotations. Test role-local updates/removals and preservation of unrelated metadata. |
| **Option #3** | Add typed MRI role `scaling` to the MRI API/CRDs, generated code and policy-aware admission. Enable autoscaling through the presence of a valid policy; reject `scaling` plus explicit `replicas` and empty/incomplete policies. Implement deterministic MRI-controller serialization into the existing child annotations. Test policy-presence/defaulting behavior, explicit target counts on return to fixed replicas, numeric/string and `Gauge`/`gauge` plus `Histogram`/`histogram` conversion, `metricCacheWindow`/`metriccachewindow` serialization and omission, invalid window/type rejection, updates/removals and ownership handoffs. Do not add InferenceSet fields or alter the existing autoscaling functionality. |

For Option #3, there is only one downstream format: the existing InferenceSet annotations. Standalone InferenceSets keep their current API and behavior without migration. Reject competing MRI policy inputs instead of defining precedence between typed MRI policy and the other MRI options. Upgrade the MRI CRD/admission/controller together before enabling the new MRI fields; the scaler does not need a typed-policy reader or an InferenceSet schema upgrade.

Reuse KEDA's existing ScaledObject/HPA integration; none of these options requires a new KEDA API or upstream KEDA controller changes.

## Phase 2: Coordinated Scaling

**Follow-up only, contingent on selecting and completing Option #3 in Phase 1.** Phase 1 remains the typed role-policy → existing child annotations → ScaledObject/HPA adapter described above. Phase 2 adds an opt-in, MRI-level decision path; it does not change Phase 1's implementation scope or default behavior. The API, coordinator, collector refactoring and execution protocol below are proposed work, not implemented functionality.

### Goal and Minimal API

Coordinate prefill/decode capacity within one MRI rather than letting two independent autoscalers make unrelated decisions. Select the behavior with **`spec.scaling.mode: Coordinated`**, while retaining **`spec.roles[].scaling` as the sole per-role policy source**. Do not duplicate bounds in another top-level policy object or add an `InferenceScalingPolicy` CRD for this one-MRI scope. "Coordinated" describes user-visible behavior. Its internal **coordinator** makes the joint scaling decision, and a separate executor applies it; neither component introduces another API mode or a scheduled-scaling feature. API placement does not require the algorithm to live inside the MRI workload reconciler.

Proposed Phase 2 enum: `Independent | Coordinated`. Omitted mode preserves Phase 1 behavior; explicit `Independent` selects that same behavior and does not by itself enable autoscaling on a role without `scaling`. A mode-only top-level object does not contain another metric policy, bounds map, interval or algorithm selector.

```yaml
apiVersion: kaito.sh/v1alpha1
kind: MultiRoleInference
metadata:
  name: phi-4-mini
spec:
  scaling:
    mode: Coordinated
  labelSelector:
    matchLabels:
      apps: phi-4-mini
  model:
    name: microsoft/Phi-4-mini-instruct
  roles:
  - type: prefill
    instanceType: Standard_NC24ads_A100_v4
    scaling:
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
      minReplicas: 2
      maxReplicas: 16
      metric:
        name: vllm:num_requests_running
        type: Gauge
        scaleUpThreshold: 24
        scaleDownThreshold: 4
```

This is the same role policy as the Phase 1 examples, with only the coordinated-mode selector added. Neither role sets `replicas`. Thresholds are illustrative, not recommended defaults. The model, selector and per-role instance types are retained from Option #3.

| Configuration | Policy consumer and replica writer |
| --- | --- |
| Mode omitted or `Independent`; role has valid `scaling` | Phase 1 projection to child annotations → ScaledObject/HPA; the role's HPA owns its child's `/scale` |
| Mode omitted or `Independent`; role has no `scaling` | Existing fixed/default/external-ownership behavior; setting the mode does not opt it into managed autoscaling |
| Mode `Coordinated`; both P/D roles have valid `scaling` and no `replicas` | Read-only metric collection → coordinator → dedicated scaling executor; the executor is the sole writer for both children |
| Mode `Coordinated`; incomplete P/D policy, explicit role `replicas`, or competing external writer | Reject admission when detectable; otherwise block activation and report a conflict without changing desired counts |

**Initial coordinated scope:** require exactly the supported `prefill` and `decode` pair, each with a complete typed `scaling` policy. Do not mix a coordinated role with a fixed or independently HPA-owned role in this first version. Reject unsupported modes, missing/empty role policies and competing annotation-based MRI inputs; do not silently infer another policy or downgrade to independent scaling.

**Reuse every accepted role field:**

| Existing role field | Independent mode | Coordinated mode |
| --- | --- | --- |
| `minReplicas` / `maxReplicas` | Existing ScaledObject/HPA bounds via annotations | Hard per-role bounds for plans and executor validation; the only bounds source |
| `metric.name` / `metric.type` | Existing scaler collection and aggregation | The same selected signal and supported Gauge/Histogram semantics feed that role's candidate decision |
| `metric.scaleUpThreshold` / `scaleDownThreshold` | Existing upper/lower threshold policy | The same upper/lower meanings generate role-local expand/hold/shrink candidates before coordination |
| `metric.metricCacheWindow` | Existing Histogram window/default | The same Histogram window/default; forbidden on Gauge |

Do not accept a role's metric configuration and then ignore it in favor of a hard-coded coordinator metric. Readiness, pending capacity and implementation-defined cross-role workload/backpressure signals may **constrain, defer or order** the candidates. They are not another user metric list or a replacement for the configured thresholds. A role-local candidate does not guarantee an immediate replica change; report why coordination held or limited it. Avoid adding user-facing raw-metric dictionaries, threshold maps, topology/resource-budget blocks or a generic autoscaling framework in this phase.

### Shared Metrics, Separate Decision and Actuation Paths

Reuse collection and aggregation, **not two active HPA control loops**:

```text
Independent (Phase 1):
  roles[].scaling → MRI-owned child annotations
    → existing scaler metrics + ScaledObject/KEDA/HPA
    → each child InferenceSet /scale → Workspaces

Coordinated (Phase 2):
  roles[].scaling + P/D child identity
    → shared read-only collection/cache/aggregation
    → validated P/D snapshot + readiness/pending/action state
    → coordinator: role-local candidates → one coordinated (targetP, targetD) plan
    → scaling executor: ownership, bounds, readiness and drain gates
    → both child InferenceSet /scale endpoints → Workspaces
```

The existing `keda-kaito-scaler` contains reusable building blocks in [`pkg/metricsource`](https://github.com/kaito-project/keda-kaito-scaler/tree/a85699d6a580f7a1af04ead790efa77a78cb1058/pkg/metricsource), [`MetricCache`](https://github.com/kaito-project/keda-kaito-scaler/blob/a85699d6a580f7a1af04ead790efa77a78cb1058/pkg/scaler/metric_cache.go) and [`pkg/aggregator`](https://github.com/kaito-project/keda-kaito-scaler/tree/a85699d6a580f7a1af04ead790efa77a78cb1058/pkg/aggregator). These are implementation references, not an already stable cross-controller API. Prefer extracting/versioning shared collection and aggregation code behind a read-only interface used by both paths. Preserve existing source discovery and role/child selectors, and regression-test standalone and independent-mode behavior. If a separate collector service is chosen instead, specify and version its read-only snapshot contract; do not retain active ScaledObjects merely to obtain metrics.

The KEDA `GetMetrics` response is not by itself a complete coordinated-scaling snapshot contract. The coordinator also needs source timestamps, successful/expected metric coverage, window validity, readiness and pending capacity. Refactor collector lifecycle/discovery where it currently depends on ScaledObject existence; coordinated collection must continue when the managed ScaledObjects and HPAs are absent. Do not create another InferenceSet policy schema or require a new upstream KEDA API.

**Snapshot contract:** bind both role observations to MRI UID/generation, child UID, metric policy revision and observation time. Record aggregation/window start and end, observed versus expected Workspace coverage, desired/Ready/Pending counts, and in-flight action identifiers. Bound freshness and P/D sampling skew; a missing or stale value is **unknown, not zero**. On a policy/source change, invalidate incompatible cached samples and warm the required window before making a decision. A restart must not reinterpret a partial window as valid low load.

Preserve the existing Gauge aggregation and Histogram window behavior. Histogram values use valid counter deltas **`Δsum / Δcount`**, not a percentile; handle resets, missing contributors, no observations and incomplete windows explicitly. `metricCacheWindow` omission keeps the existing scaler default. TTFT and queue time can include prefill service, routing, admission, KV-transfer or downstream decode pressure; latency alone does not identify which role to expand. Additional attribution/backpressure signals require a documented source and validity contract; unavailable signals must not be fabricated or treated as zero.

### Coordinated Decision and Scaling Executor

The coordinator is a decision component, not a second workload reconciler. It never writes replicas directly. Keep reconciliation, decision and execution separate even if deployed in one controller process.

1. **Build one eligible observation.** Validate identities, current generation/policy revision, metric coverage, freshness/skew and readiness. Start the initial version with an all-or-hold rule: if either role's required snapshot is invalid, issue no new scaling plan and report the missing prerequisite. Do not scale down from absent metrics. Finish or safely abort an already-started drain through its own execution state machine rather than forgetting it.
2. **Generate role-local candidates from the reused policy.** Above the upper threshold, propose expansion; below the lower threshold for the stabilization period, propose contraction; otherwise hold. Use the existing metric units/normalization and readiness gates. Extract or explicitly specify and test the role-local recommendation logic, including step limits, hysteresis and stabilization; importing a collector or threshold alone does not reproduce HPA behavior. Keep the final targets within each role's bounds. Equivalent observations must generate equivalent local candidates; the coordinator is the intentional source of differences in the final plan.
3. **Coordinate the pair.** Consider both candidates, downstream readiness/backpressure and actions already in flight. Do not append another expansion on every poll while previously requested capacity is still Pending. Do not expand Prefill solely because its queue is high when valid signals show Decode admission/backpressure is the constraint; hold or sequence Prefill behind a configured-signal-supported Decode expansion. A Prefill expansion does not require a fixed-ratio Decode expansion. Report the observations and reason supporting the chosen target pair or hold. Define behavior for mixed expand/shrink candidates and avoid simultaneous shrink of both roles in the initial executor.
4. **Emit a bounded, expiring plan.** Include MRI UID/generation, policy revision, both child UIDs, observed desired counts, target counts, decision reasons, plan ID and expiry. Reject a plan if those preconditions have changed. Store enough execution state in status (exact fields to be designed) for restart recovery and pending-action observability; never mutate spec to store runtime observations.
5. **Execute with one owner.** The scaling executor rechecks ownership, identities, freshness, bounds and action state before writing each child's `/scale`. Writes to two children are **not atomic**: record partial completion, reconcile idempotently and re-evaluate changed conditions before applying the remainder. Do not blindly replay a stale pair or roll back capacity already carrying traffic. Wait for requested capacity to become Ready before treating it as available, and surface unschedulable capacity instead of growing the desired count without bound.
6. **Drain before shrinking.** Remove a selected Workspace from new assignments, confirm requests and KV transfers are drained, then coordinate its removal. A lower `/scale` value alone does not guarantee that the drained Workspace is the one deleted. If the underlying runtime cannot enforce that target-selection/drain relationship, keep downscale blocked and report it until the integration exists. Unknown, stale or timed-out drain state is not successful completion.

For example, with current desired `(P=2,D=4)`, a valid Prefill expansion candidate, available Decode headroom and no pending Prefill action can produce `(3,4)`; the exact candidate step remains governed by the tested role-local rule. If desired P is already 3 but only 2 are Ready, do not request a fourth merely because the same queue signal persists. These illustrate coordinated state handling, not a new default ratio, threshold or unimplemented performance guarantee.

The design must specify maximum decision age, stabilization/rate limits, pending-action expiry and failure reporting before shipping. Keep them implementation-defined in the initial API rather than adding speculative user-facing knobs. The executor does not create/delete nodes, provision GPUs, change tensor/pipeline parallelism or directly manage an external autoscaler's resources. Separate infrastructure mechanisms remain responsible for satisfying scheduling demand.

### Replica Ownership, Validation and Compatibility

- **Role policies are valid in both modes.** Apply the existing complete-policy validation to each role: positive ordered bounds (`1 <= minReplicas <= maxReplicas`), one supported Gauge/Histogram metric, finite nonnegative lower threshold strictly below the upper threshold, and the same Histogram-only window rules. Bounds and metrics stay under `roles[].scaling`; do not introduce a second bounds source or mode-dependent precedence. Coordinated mode adds pair eligibility and ownership checks, not another policy format.
- **Preserve omitted replicas.** Both modes require autoscaled role `replicas` to remain nil after admission/persistence. A valid role policy suppresses the legacy default one. The MRI workload controller does not overwrite desired counts managed by HPA or the coordinated executor. A transition to fixed counts requires explicit targets, as in Phase 1; dropping mode alone does not disable role autoscaling.
- **Gate annotation projection by mode and handoff state.** In independent mode, preserve Phase 1 projection and ScaledObject behavior. In coordinated mode, do not emit or retain an active MRI-managed auto-provision gate. Prevent the MRI/scaler reconcilers from recreating managed ScaledObjects/HPAs during handoff; remove only MRI-owned managed policy/resources. Read-only collection uses the parent role policy and bound child identities rather than an active HPA as its opt-in. Preserve unrelated metadata and standalone behavior.
- **Exactly one writer.** One explicit executor owns both children in coordinated mode. Neither the coordinator nor the MRI workload reconciler writes their replicas, and the former independent HPAs must be inactive before executor activation. A controller leader election/lease alone does not fence an HPA; use a verifiable mode-transition protocol and report conflicts with manual/external writers instead of silently adopting or deleting them.
- **Independent → coordinated:** validate both policies and compatible controllers, stop managed auto-provision/recreation, then retire only the MRI-owned ScaledObjects/HPAs and confirm their replica-writing path is quiescent. Preserve the observed counts while acquiring executor ownership and collecting valid snapshots. Do not reset children to role minima. If quiescence/ownership cannot be confirmed, keep activation blocked; an API mode change is not proof of completed handoff.
- **Coordinated → independent:** stop new plans, quiesce in-flight writes and resolve or safely cancel drain actions; release executor ownership before projecting policies and enabling the managed HPAs. Use the same `roles[].scaling` values without moving them into another object. If a destination policy or controller is unavailable, report the blocked transition and retain safe capacity rather than enabling two writers or inventing a fixed replica count.
- **Changes and recovery:** invalidate plans when MRI generation, policy revision, child identity or ownership changes. Revalidate bounds before every write; a tightened maximum below current desired capacity still requires safe contraction, not immediate deletion. Reconcile partially executed actions and transitions after restart, and never rely on process memory alone for fencing. Keep target/scheduled/Ready distinctions observable in status.
- **Backward compatibility and downgrade:** existing fixed MRIs and Phase 1 role policies retain their behavior when mode is omitted. Before a downgrade that lacks coordinated mode, use a compatible controller to complete handoff to supported independent mode or explicit fixed counts. Unknown fields being pruned is not a safe handoff. Preserve the existing standalone InferenceSet API, annotation contract and `/scale` endpoint; no MRI `/scale` or new resource kind is needed.

### Phase 2 Implementation To-do

- [ ] **MRI API, CRDs, admission and examples:** add optional `spec.scaling.mode` (`Independent | Coordinated`) and document omission semantics. Reuse unchanged role `scaling`; require a complete supported P/D pair for coordinated mode, reject explicit role replicas and competing policies, and preserve ownership-aware defaults. Keep base and Helm schemas/generated code aligned. Do not add a top-level bounds map or duplicate role metric settings.
- [ ] **Shared read-only metric path:** extract/version collection, caching and Gauge/Histogram aggregation from the existing scaler or define a versioned read-only service. Decouple coordinated discovery/lifecycle from ScaledObject existence; bind data to the correct MRI/child/role. Add timestamps, coverage, window validity and reset handling without changing independent-mode metric semantics.
- [ ] **Snapshot and Coordinated Decision:** implement validation and all-or-hold behavior, per-role candidates that honor every accepted policy field, coordinated readiness/backpressure checks, bounded/expiring plans and explicit reasons. Specify/test role-local normalization, steps, stabilization and rate limits rather than assuming a KEDA metric response implements an HPA algorithm.
- [ ] **Single-writer executor and handoff:** implement ownership transitions, prevention of ScaledObject recreation, preconditioned `/scale` writes, partial-plan recovery, pending-capacity tracking and status. Recheck identities/generation/policy before actions. Integrate with tested targeted drain/removal semantics; block downscale when unavailable. Do not make the MRI workload reconciler a replica writer for managed roles.
- [ ] **API and policy-reuse tests:** cover omitted/Independent compatibility, coordinated pair validation, nil replica persistence, unsupported mode/input rejection and bounds/metric edits. Show that switching modes retains the same role policies, that every accepted threshold/window affects candidates, and that policy changes invalidate incompatible metric windows and stale plans. Test both Gauge and Histogram against independent collection/aggregation fixtures.
- [ ] **Decision and execution tests:** cover stale/missing/skewed snapshots, incomplete histogram windows and counter resets, Pending versus Ready, asymmetric bottlenecks, mixed candidates, deferred expansions, bounded actions, maximum shrink under drain constraints and no duplicate expansion while an action is pending. Exercise partial P/D writes, plan expiry, child recreation, controller restart, handoff failures and attempted ScaledObject recreation. Verify one writer throughout both transition directions and preserve standalone autoscaling behavior.
- [ ] **Runtime validation and user documentation:** document component placement, metric-source coverage, ownership/status/drain contracts and compatible versions. Demonstrate coordinated versus independent decisions under the same role policies and workload, with source-attributed bottlenecks and no claim that an API choice alone improves performance. Test rollout and downgrade before exposing the new mode.

## References

- [MultiRoleInference P/D proposal](20260424-multiroleinference-pd-disaggregation.md)
- [InferenceSet autoscaling proposal](20250918-introduce_inferenceset_autoscaling.md)
- [keda-kaito-scaler configuration](https://github.com/kaito-project/keda-kaito-scaler#multi-metric-example)
- [Existing gauge/histogram semantics and window default](https://github.com/kaito-project/keda-kaito-scaler/blob/a85699d6a580f7a1af04ead790efa77a78cb1058/README.md#L129-L152)
- [Existing metric type and aggregation validation](https://github.com/kaito-project/keda-kaito-scaler/blob/a85699d6a580f7a1af04ead790efa77a78cb1058/pkg/scaledobject/provisioner.go#L243-L290)
- [KAITO P/D deployment guide](https://github.com/kaito-project/kaito/blob/main/website/docs/prefill-decode-disaggregation.md)

## Appendix: OSS P/D Autoscaling Patterns

This condensed comparison reflects source review on **December 14–15, 2026**, not deployment or performance testing. Links identify the reviewed commits or release; examples are not universally applicable to older versions.

| Project | Policy and scaling target | Relevance to MRI | Official example(s) |
| --- | --- | --- | --- |
| **KServe** (`LLMInferenceService` v1alpha2) | Typed decode `spec.scaling` and prefill `spec.prefill.scaling`; the inspected path uses KEDA/HPA. | Role-specific policy need not use a `roles[]` array. The API makes fixed `replicas` and `scaling` mutually exclusive. | [Independent P/D scaling e2e](https://github.com/kserve/kserve/blob/3fe2d16592cd72a5f4db2905b5fbf1e95b821822/test/e2e/llmisvc/test_llm_autoscaling_prefill_scaling.py), [configuration fixtures](https://github.com/kserve/kserve/blob/3fe2d16592cd72a5f4db2905b5fbf1e95b821822/test/e2e/llmisvc/fixtures.py#L1717-L1754) |
| **llm-d** | Separate role-level KEDA ScaledObjects target `DisaggregatedSetRoleScaler`; controllers ultimately adjust LWS groups. Token-aware examples use prefill backlog and decode KV-cache pressure. | P/D can use different signals without embedding the complete policy in workload roles. KEDA owns the generated HPA. | [Token-aware guide](https://github.com/llm-d/llm-d/blob/b47cd4652ad74b44184abc66682cd346ee5fffcf/guides/workload-autoscaling/keda-epp-token-aware/README.md), [prefill manifest](https://github.com/llm-d/llm-d/blob/b47cd4652ad74b44184abc66682cd346ee5fffcf/guides/workload-autoscaling/keda-epp-token-aware/pd-disaggregation/base/prefill-scaledobject.yaml), [decode manifest](https://github.com/llm-d/llm-d/blob/b47cd4652ad74b44184abc66682cd346ee5fffcf/guides/workload-autoscaling/keda-epp-token-aware/pd-disaggregation/base/decode-scaledobject.yaml) |
| **LWS / DisaggregatedSet** | External HPA can scale standalone LWS groups. Parent-managed roles use a stable role `/scale` adapter rather than writing child LWS replicas directly. | Define the scaling unit and respect parent ownership. A leader/worker group is not a prefill/decode pair. | [Standalone LWS + HPA](https://github.com/kubernetes-sigs/lws/blob/1765cbdad4d7a4ee11e1ec72d473c2833c7ee625/docs/examples/leaderworkerset/autoscaling/vllm.yaml), [DisaggregatedSet prefill-role HPA](https://github.com/kubernetes-sigs/lws/blob/1765cbdad4d7a4ee11e1ec72d473c2833c7ee625/docs/examples/disaggregatedset/autoscaling/vllm.yaml) |
| **NVIDIA Dynamo v1.7.1** | Separate P/D components expose scaling adapters; a Planner can coordinate capacity under a shared GPU budget and latency goals. | Independent scaling targets do not require independent decision makers. A coordinated Planner is broader than two threshold-based policies. | [P/D + Planner manifest](https://github.com/ai-dynamo/dynamo/blob/v1.7.1/examples/backends/vllm/deploy/disagg_planner.yaml) |
| **AIBrix** | Separate PodAutoscalers select StormService roles. KPA/APA update per-role replicas for **Pooled**; **Replica** scaling changes the whole StormService replica count. | A typed policy can live in a separate resource and still use behavior annotations. The inspected controller rejects role selectors with HPA. | [Pooled P/D policy example](https://github.com/vllm-project/aibrix/blob/da73ea088257c295ac994ebdd8d9699e7ee5b7e6/samples/autoscaling/stormservice-pool.yaml), [controller validation](https://github.com/vllm-project/aibrix/blob/da73ea088257c295ac994ebdd8d9699e7ee5b7e6/pkg/controller/podautoscaler/podautoscaler_controller.go) |

**Example boundaries:** KServe links are tests/fixtures, not a standalone installation recipe. llm-d requires its metrics, KEDA and role-scaler prerequisites. The linked DisaggregatedSet example configures prefill HPA only and requires `slices: 1`. AIBrix's Pooled example is schematic and includes a `spec.behavior` field absent from the inspected PodAutoscaler API; it must not be presented as a verified, directly deployable P/D configuration. None of these links establishes scale-to-zero or lossless draining for this proposal.

**Implications for KAITO:**

1. **Keep role targets and replica ownership explicit.** Reject competing fixed replicas and autoscaling policy; do not let the parent controller, GitOps and an autoscaler continuously rewrite the same field.
2. **Separate public policy from the execution mechanism.** These projects use embedded typed fields, separate policy resources and planners—not one universal API layout. They support role-aware scaling, but do not require KAITO to remove existing InferenceSet annotations. Option #3 can remain a typed MRI-to-annotation adapter.
3. **Keep this proposal bounded.** Reuse the current scaler's Gauge/Histogram semantics and define per-role limits and metrics. Multi-metric policies, shared-budget optimization and new drain algorithms are separate work, not implied by adopting a typed API.
