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

### Option #3: Typed Role-Level Autoscaling API

Add a typed `spec.roles[].autoscaling` object instead of exposing scaler annotation keys or serialized YAML to MRI users. The **MRI controller translates this object into the existing `scaledobject.kaito.sh/*` annotations on each child InferenceSet**. The existing annotation-based autoscaling path consumes those annotations exactly as before. There is no `InferenceSet.spec.autoscaling` addition and no typed-policy input for the scaler.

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
    autoscaling:
      minReplicas: 1
      maxReplicas: 8
      metric:
        name: vllm:num_requests_waiting
        type: Gauge
        scaleUpThreshold: 8
        scaleDownThreshold: 1
  - type: decode
    instanceType: Standard_NC24ads_A100_v4
    autoscaling:
      minReplicas: 2
      maxReplicas: 16
      metric:
        name: vllm:num_requests_running
        type: Gauge
        scaleUpThreshold: 24
        scaleDownThreshold: 4
```

Use one metric object per role, with `metric.type` set to **`Gauge` or `Histogram`**. MRI translates the type to the existing annotation value; it does not collect metrics, calculate window averages or implement a new scaling algorithm. Numeric bounds and thresholds are schema-validated values, not strings; enforce the same effective policy as the other options. **Presence of a valid `autoscaling` object enables autoscaling.** The existing role `replicas` field remains the fixed-count input, and the two fields are mutually exclusive.

For `Histogram`, optional **`metric.metricCacheWindow`** is a positive integer window duration in **seconds**, mapped to the existing metric's `metriccachewindow`. If omitted, omit the annotation field and let the existing scaler apply its default (**300 seconds** today). Reject this field for `Gauge`; do not silently ignore it. The existing scaler derives a windowed mean as **delta sum / delta count**, not a percentile such as P95/P99. Threshold units follow the metric: a histogram of seconds uses thresholds in seconds.

For example, replace the prefill role's `autoscaling.metric` in the main Option #3 example with this proposed Histogram variant, retaining its replica bounds and leaving decode unchanged:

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
| Valid `autoscaling`; no `replicas` | Enable managed autoscaling through the existing annotations; HPA writes child replicas |
| No `autoscaling`; explicit `replicas: N` | Existing fixed-count behavior; MRI writes replicas, subject to safe ownership handoff |
| Neither field present | Preserve existing default/ownership behavior; new fixed roles default to one, while recognized externally managed roles retain external ownership |
| Both `autoscaling` and explicit `replicas` present | Admission rejects the configuration; do not silently ignore `replicas` or treat it as an initial count |

Reject an empty `autoscaling: {}` or an incomplete/invalid policy; presence alone is not sufficient without valid bounds and a metric. When `autoscaling` is present, neither schema nor admission may inject `replicas: 1`. The persisted object must keep replicas unset, and the MRI reconciler must not write an HPA-owned desired count.

Deleting `autoscaling` is an ownership transition, not permission to immediately reset replicas to the default one. A transition from managed autoscaling back to MRI-controlled fixed replicas must specify the target `replicas` in the same update; do not let defaulting invent that target. Remove only MRI-owned managed policy, wait for the old autoscaler/HPA to release ownership, then apply the requested fixed count. If transferring to an existing external manager instead, preserve its explicit intent and coordinate the same single-writer handoff. Merely omitting `autoscaling` never opts into external management.

```text
MRI.spec.roles[].autoscaling                 user-owned typed role policy
  → MRI-controller translation
  → child InferenceSet annotations      existing scaledobject.kaito.sh/* keys
  → keda-kaito-scaler                    existing annotation-based handling
  → ScaledObject → HPA
  → child InferenceSet /scale → Workspaces
```

Users configure the MRI, not a second independent policy on its children. Reconcile the MRI-owned child annotations to the parent policy, preserve unrelated metadata and report conflicts; do not continually reset an autoscaled child's desired replicas to `minReplicas`. Establish initial capacity during activation while enforcing single-writer ownership. This design does not move autoscaling decisions or ScaledObject ownership into the MRI controller and does not require an MRI `/scale` endpoint.

**Annotation projection is the intended Option #3 implementation, not a temporary adapter.** The MRI controller serializes the typed policy into the same effective child annotations produced by Options #1/#2:

| MRI input (`autoscaling`) | Existing child annotation / serialized metric |
| --- | --- |
| Valid `autoscaling` object present | `scaledobject.kaito.sh/auto-provision: "true"` |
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
| **#3: Typed role autoscaling** | Discoverable schema, structured diffs and stronger validation; policy and `replicas` exclusivity are explicit. | Requires coordinated MRI CRD/admission/controller upgrades, deterministic annotation serialization and a versioned API contract. |

**Recommend Option #3 for the long-term user API, while retaining annotations as the existing child/scaler interface.** Option #1 suits an experimental API; Option #2 is useful if general role-level metadata is independently needed, but otherwise pays the CRD evolution cost without full typed-policy benefits. Annotations can be validated and become compatibility contracts once published; typed fields do not automatically provide fine-grained field ownership or runtime safety.

All options still need ownership-aware replica defaulting, single-writer handoff, MRI-child scaler integration and safe downscale. None changes scaling performance or requires a new InferenceSet policy API or KEDA behavior. Select one MRI policy source rather than introducing typed/annotation precedence rules.

## Key Behaviors

- **Policy updates and ownership:** continuously apply each role's policy changes, including annotation-only edits, without affecting other roles. Keep one replica writer; release the old writer before switching ownership, without taking over manually managed autoscalers.
- **Scaling decisions:** use fresh, complete per-Workspace metrics. Scale up above the upper threshold when existing desired capacity is ready, scale down below the lower threshold with stabilization, and otherwise hold, within configured bounds/rate limits. Missing or invalid metrics must not trigger scale-down.
- **Safe scale-down:** before deleting a Workspace, stop new assignments, confirm active requests and KV transfers have completed, and recheck that removal is still needed. If draining cannot be confirmed, keep it running. Enable downscale only after the serving integration is tested.

## API and Compatibility Requirements

- Validate the complete policy before projection: known unique roles, consistent opt-in, no competing replica writer, positive ordered replica bounds, and one supported metric with finite nonnegative lower threshold strictly below the upper threshold. For Options #1/#2 these are `1 <= min-replicas <= max-replicas` and `0 <= downthreshold < upthreshold`; Option #3 uses the equivalent typed `minReplicas`/`maxReplicas` and `scaleDownThreshold`/`scaleUpThreshold`. For Option #3, require complete bounds and a metric, reject empty `autoscaling`, and enforce mutual exclusion between `autoscaling` and explicit `replicas`. Reject policy that conflicts with recognized external ownership; do not silently select a replica writer. Invalid updates must not partially apply or implicitly disable autoscaling. Reuse scaler validation/defaults instead of introducing a second tuning model.
- **Metric types and windows:** accept only `gauge` / `histogram` in Options #1/#2 and `Gauge` / `Histogram` in Option #3. A supplied histogram window (`metriccachewindow` or typed `metricCacheWindow`) must be a positive integer number of seconds; omit it when unset to retain existing scaler defaulting. Reject a window on a gauge and unsupported types such as Counter/Summary. Use the existing gauge and histogram aggregation behavior; MRI only validates/translates policy, and does not add percentile, multi-metric or aggregation-override APIs.
- Align base and Helm CRDs with **policy- and ownership-aware mutating admission**: managed/external roles must keep omitted replicas nil after API-server persistence; new fixed roles retain the legacy default one. In Option #3, valid `autoscaling` prevents replica defaulting; an update removing it to return to fixed replicas requires an explicit target count rather than an injected default. Remove the unconditional role default and preserve existing ownership during migration. Option #1 needs this shared defaulting work too.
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
| **Option #1** | Parse top-level role-map annotations; watch annotation-only edits; normalize each role into child annotations. Test that the parent gate does not opt in unlisted roles. Do not add a role annotations/autoscaling field for this input. |
| **Option #2** | Add optional `spec.roles[].annotations` to the MRI API/CRDs and generated code; validate supported scaling keys and serialized metrics; project to child annotations. Test role-local updates/removals and preservation of unrelated metadata. |
| **Option #3** | Add typed MRI role `autoscaling` to the MRI API/CRDs, generated code and policy-aware admission. Enable autoscaling through the presence of a valid policy; reject `autoscaling` plus explicit `replicas` and empty/incomplete policies. Implement deterministic MRI-controller serialization into the existing child annotations. Test policy-presence/defaulting behavior, explicit target counts on return to fixed replicas, numeric/string and `Gauge`/`gauge` plus `Histogram`/`histogram` conversion, `metricCacheWindow`/`metriccachewindow` serialization and omission, invalid window/type rejection, updates/removals and ownership handoffs. Do not add InferenceSet fields or alter the existing autoscaling functionality. |

For Option #3, there is only one downstream format: the existing InferenceSet annotations. Standalone InferenceSets keep their current API and behavior without migration. Reject competing MRI policy inputs instead of defining precedence between typed MRI policy and the other MRI options. Upgrade the MRI CRD/admission/controller together before enabling the new MRI fields; the scaler does not need a typed-policy reader or an InferenceSet schema upgrade.

Reuse KEDA's existing ScaledObject/HPA integration; none of these options requires a new KEDA API or upstream KEDA controller changes.

## Phase 2: Coordinated Scaling

**Proposed follow-up after completing Option #3; not implemented.** Phase 1 and its default behavior remain unchanged. Coordinated mode makes joint P/D decisions instead of running two independent HPA control loops. By default the P:D ratio may vary; an optional `ratio` constrains targets to fixed proportions.

### API and Policy Reuse

Add the following selector to the Option #3 example, keeping both role policies and workload settings unchanged. This is a configuration fragment, not a complete manifest:

```yaml
spec:
  autoscaling:
    mode: Coordinated
```

- `spec.autoscaling.mode` accepts `Independent | Coordinated`. Omission or `Independent` preserves Phase 1, including existing fixed/default/external behavior for roles without `autoscaling`; mode alone does not enable autoscaling.
- `roles[].autoscaling` remains the sole source of per-role bounds and metric policy. Reuse its selected Gauge/Histogram metric, thresholds and Histogram-only window/default. Apply the same complete-policy validation; the optional top-level `ratio` adds only a cross-role constraint, not duplicate role policies or a new policy CRD.
- Initial coordinated scope requires exactly the supported prefill/decode pair, both with valid policies and no explicit `replicas`. Keep replicas nil after defaulting/persistence. Reject incomplete pairs, unsupported modes, competing MRI annotation inputs and fixed/independent role mixtures; reject detectable external-writer conflicts or block activation.

### Optional Fixed P:D Ratio

Add `ratio` under `spec.autoscaling` to scale in units of Prefill/Decode Workspaces; no separate `strategy` field is needed:

```yaml
spec:
  autoscaling:
    mode: Coordinated
    ratio:
      prefill: 1
      decode: 2
```

- **Validation:** ratio requires explicit `Coordinated` mode and both positive integers. Normalize equivalent ratios (e.g. `2:4` → `1:2`). For ratio `p:d`, choose integer units `m` with targets `(p*m, d*m)`; derive `minUnits = max(ceil(P.min/p), ceil(D.min/d))` and `maxUnits = min(floor(P.max/p), floor(D.max/d))`. Reject empty ranges; clamp units, not each role separately.
- **Decision:** initially add at most one unit when either role exceeds its upper threshold, and remove at most one only when both remain below their lower thresholds and safety/stabilization checks pass. A role may expand without its own pressure as part of the requested ratio. Invalid snapshots or unresolved actions hold new plans; evaluate shrink in whole units, not by rounding two independent single-replica decrements.
- **Execution:** fixed proportions constrain plan targets, not transient desired/Ready counts. Keep the single executor, partial-write recovery and targeted drain/removal; a unit need not be removed simultaneously. On activation or ratio changes, invalidate stale plans, settle in-flight actions and align upward without reducing current desired counts; block if bounds prevent this. Removing ratio retains capacity and resumes variable-ratio coordination. Safe bound reductions still require draining.
- **Scope:** units count Workspaces, not GPUs or statically paired P/D instances. Keep the existing InferenceSets, InferencePool and EPP routing unchanged. Without ratio, use the role-local decision rules below; ratio changes require policy-version checks and compatible rollout/downgrade handling.

### Decision Path

```text
roles[].autoscaling + optional ratio + P/D child identities
  → shared read-only collection/cache/aggregation
  → validated P/D snapshot + Ready/Pending/action state
  → coordinator: role-local candidates or unit decision → (targetP, targetD) plan
  → single scaling executor → both child InferenceSet /scale → Workspaces
```

**Reuse metrics, not active HPAs.** Extract/version the existing scaler's [`metricsource`](https://github.com/kaito-project/keda-kaito-scaler/tree/a85699d6a580f7a1af04ead790efa77a78cb1058/pkg/metricsource), [`MetricCache`](https://github.com/kaito-project/keda-kaito-scaler/blob/a85699d6a580f7a1af04ead790efa77a78cb1058/pkg/scaler/metric_cache.go) and [`aggregator`](https://github.com/kaito-project/keda-kaito-scaler/tree/a85699d6a580f7a1af04ead790efa77a78cb1058/pkg/aggregator) behind a shared read-only interface, or define a versioned collector service. Preserve source/role selectors and independent-mode semantics; collection must work without ScaledObjects/HPAs. A KEDA `GetMetrics` response alone is not a complete snapshot.

Bind observations to MRI UID/generation, child UIDs and policy revision; include timestamps/window validity, successful/expected Workspace coverage, desired/Ready/Pending counts and in-flight actions. Bound freshness and P/D sampling skew. Invalidate incompatible samples on policy/source changes and warm the window after changes or restart. Preserve Gauge aggregation and Histogram **`Δsum / Δcount`**, not percentiles; explicitly handle resets, missing contributors and empty/incomplete windows.

The coordinator never writes replicas. Without ratio it follows the rules below; fixed-ratio mode uses the unit decision above while retaining snapshot validation, bounds and execution safety:

1. **Validate before deciding.** If either role's required snapshot is invalid, issue no new plan and report why (**all-or-hold**). Missing data is unknown, not zero; already-started drains still need safe completion or cancellation.
2. **Honor each role's policy.** Above the upper threshold, propose expansion; below the lower threshold for the stabilization period, propose contraction; otherwise hold. Specify/test normalization, steps, hysteresis and rate limits—reusing metrics does not reproduce HPA recommendation logic. Keep targets within role bounds.
3. **Coordinate candidates.** Valid readiness/backpressure signals may constrain, defer or order candidates, not replace configured metrics. Do not repeatedly expand while requested capacity is Pending, or expand Prefill solely from queue/TTFT when Decode backpressure is the constraint. Any Decode expansion must also be supported by its configured signal. Define mixed expand/shrink handling and avoid simultaneous P/D shrink initially; report target/hold reasons. Additional signals require documented sources and validity.

For example, a valid Prefill expansion with Decode headroom and no pending action can change `(P=2,D=4)` to `(3,4)`. If P desired is already 3 but only 2 are Ready, do not request a fourth merely because the same queue persists. These are examples, not default steps or performance guarantees.

### Execution and Safety

- **One executor, no competing writers.** Neither the coordinator nor the MRI workload reconciler writes coordinated replicas. The executor rechecks ownership, identities, policy/generation, bounds, action state and plan freshness before each write. Bind plans to these preconditions, observed/target counts, an ID, reasons and expiry; invalidate them when preconditions change.
- **Recoverable execution.** The two `/scale` writes are not atomic. Persist enough state in status, not spec, for idempotent partial-plan and restart recovery; re-evaluate before completing the remainder instead of replaying stale plans or rolling back serving capacity. Count capacity only when Ready and report unschedulable/Pending failures.
- **Drain before removal.** Stop new assignments to the selected Workspace, confirm requests and KV transfers have drained, then ensure that this same Workspace is removed. A lower `/scale` alone does not guarantee this. Block downscale when targeted drain/removal is unavailable or drain state is unknown, stale or timed out; tighter bounds do not bypass draining.

### Ownership Handoff and Compatibility

| Transition | Required order |
| --- | --- |
| Independent → Coordinated | Validate policies/controllers; stop MRI-managed auto-provision/recreation; retire only MRI-owned ScaledObjects/HPAs and confirm their write path is inactive; preserve current counts; acquire executor ownership and valid snapshots before planning. Do not reset to minima. |
| Coordinated → Independent | Stop plans, quiesce writes and finish/safely cancel drains; release executor ownership; then restore Phase 1 annotation projection and managed HPAs using the same role policies. |

Gate annotation projection and scaler reconciliation by mode **and handoff state**; coordinated mode must not retain an active MRI-managed auto-provision gate. A leader lease or mode edit alone does not fence an HPA. If ownership or the destination controller cannot be confirmed, block the transition and preserve safe capacity; never silently adopt/delete manual or external autoscalers. Persist transition state for recovery and expose ownership, target/scheduled/Ready capacity and blocked reasons.

Dropping mode selects Independent, not fixed replicas, and requires removing ratio if present; fixed-count handoff still requires explicit targets. Before downgrading to a version without coordinated support, complete a supported handoff—unknown-field pruning is not safe. Preserve standalone APIs, unrelated metadata and Phase 1 behavior. No MRI `/scale`, new InferenceSet policy schema or upstream KEDA API is needed. Node/GPU provisioning and tensor/pipeline parallelism changes remain out of scope.

### Implementation and Validation

- [ ] Add mode and optional ratio to MRI API/base and Helm CRDs, generated code, admission and examples; retain role validation and ownership-aware defaults.
- [ ] Implement the read-only snapshot path, coordinator, executor and recoverable handoff protocol. Define component placement, status/drain contracts, decision age, stabilization/rate limits and pending-action expiry before shipping; avoid speculative user-facing knobs.
- [ ] Test policy reuse and Gauge/Histogram equivalence, nil replicas, invalid inputs, stale/skewed/missing data, counter resets and incomplete windows; test asymmetric bottlenecks, mixed candidates and Pending deduplication.
- [ ] Test bounds/policy edits, expired plans, partial writes, child recreation, restart, targeted drain/removal and both handoff directions, including attempted HPA recreation and external conflicts. Verify single-writer ownership and standalone/Independent regression behavior.
- [ ] Test ratio normalization, feasible unit bounds, expansion-OR/shrink-AND, whole-unit rounding, non-proportional activation and ratio edits/removal. Validate rollout/downgrade and compare independent, variable-ratio and fixed-ratio coordination under the same role policies/workload without assuming performance gains.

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
