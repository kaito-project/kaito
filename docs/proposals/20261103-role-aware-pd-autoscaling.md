---
title: Role-aware autoscaling for prefill/decode disaggregation
authors:
  - "@andyzhangx"
reviewers: []
creation-date: 2026-11-03
last-updated: 2026-12-09
status: provisional
see-also:
  - 20250918-introduce_inferenceset_autoscaling.md
  - 20260424-multiroleinference-pd-disaggregation.md
---

# Role-Aware Autoscaling for Prefill/Decode Inference

## Summary

Scale prefill and decode independently through their child `InferenceSet` resources. Users configure role policies on `MultiRoleInference` (MRI); KAITO projects them to child metadata; the optional `keda-kaito-scaler` reconciles one `ScaledObject` per managed role, and KEDA's HPA owns that child's replicas.

**Review decision:** choose one of the two input formats below. Both produce the same downstream policy; they are alternatives, not simultaneous configuration paths. One replica means one **Workspace**, potentially spanning multiple GPUs/nodes.

**Documentation-only proposal:** neither MRI input/projection path is implemented here. The scaler currently skips MRI children. The integration requires admission, controller and safe-drain work before use.

**Scope:** positive replica bounds and one native gauge per role. No scale-to-zero, node scaling, router-backlog triggers, predictive ratios, or multi-metric/KV-cache/latency scaling in this phase.

## Configuration Options

The examples intentionally use identical workloads and effective policies. Bounds, thresholds, model and SKU are illustrative, not defaults. Managed roles omit `replicas`; the proposed admission must preserve nil.

### Option #1: Top-Level Role Policy

Keep policy in MRI metadata; no new role annotations field. The global gate opts in only roles listed in the policy map, never all roles implicitly.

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

Add optional `spec.roles[].annotations` and reuse the scaler's annotation names and string encodings.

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

### Trade-Offs and Equivalent Output

| | Option #1 | Option #2 |
| --- | --- | --- |
| API cost | No new role annotations field; strict embedded-policy parser required | New role map, deepcopy and base/Helm schema updates |
| Policy encoding | Role-keyed YAML/JSON; nested metric list | Existing scaler keys; serialized metric-list string |
| Change detection | Watch both metadata annotations; generation alone is insufficient | Spec edits increment generation; child drift and external intent still require metadata watches |
| Other role metadata | Scaling policy only | Ordinary child annotations allowed subject to ownership/reserved-key rules |

Both normalize into **child InferenceSet `metadata.annotations` only**, never Workspace/pod annotations or templates. Option #1 prefixes settings with `scaledobject.kaito.sh/`, serializes metrics and adds the child's opt-in gate; it does not copy the raw role map or broadcast the parent gate.

| Common output | Prefill | Decode |
| --- | --- | --- |
| Child name / ScaledObject target | `phi-4-mini-prefill` | `phi-4-mini-decode` |
| Min / max Workspaces | 1 / 8 | 2 / 16 |
| Gauge | `vllm:num_requests_waiting` | `vllm:num_requests_running` |
| Up / down thresholds | 8 / 1 | 24 / 4 |

The model, SKU, selectors/role labels, canonical child annotations, ScaledObject target (`kaito.sh/v1beta1`, `InferenceSet`), bounds and effective trigger/behavior defaults must match across examples. Thresholds are scaler policy inputs, not invented ScaledObject fields. The scaler reads only normalized child annotations; it needs no MRI-policy parser.

This is intended configuration equivalence, not a runtime test or a promise of byte-identical objects or instantaneous replica counts. UID, timestamps, status and bookkeeping are excluded. Select one input before implementation, reject the other managed input, and require explicit migration rather than precedence/fallback. **Option #1 still needs the shared admission, replica-defaulting and status/drain changes.**

## Validation and Replica Ownership

Validate the complete MRI before projection; malformed input must neither partially update children nor count as disablement.

- **Option #1:** require gate exactly `"true"` with a nonempty role map. Reject duplicate/unknown roles or fields, a true gate without policies, and nonempty policies with a false/missing gate. Map values use strings except the nested `metrics` list. Unlisted roles retain fixed/external ownership; disabling management requires an explicit handoff in the same MRI update.
- **Option #2:** use an annotation `map[string]string` on each role; match roles by type, not array position. Validate Kubernetes annotation keys, input/resulting metadata size and reserved keys; reject collisions with other owners or replica writers.
- **Managed policy:** accept only exact `"true"`/`"false"` gate values. Management requires `auto-provision: "true"`, nil role replicas, int32 bounds `1 <= min-replicas <= max-replicas`, and one gauge with finite thresholds `0 <= downthreshold < upthreshold`. Explicit replicas or external intent conflict with managed intent; other scaler settings without true opt-in are invalid.
- **Metrics:** strictly parse the existing YAML/JSON list schema; reject duplicate/unknown fields. Require a valid name and `type: gauge`; optional `source` is only `modelpod`, and `aggregation` only `service-avg`. Reject arbitrary endpoints, histograms, activation settings and extra metrics.
- **Allowed scaler keys:** `auto-provision`, `metrics`, `min-replicas`, `max-replicas`, `combinePolicy`, `scaleUpStabilizationWindow`, `scaleUpCooldown`, `scaleDownStabilizationWindow`, `scaleDownCooldown`, `scaleUpTolerance`, `scaleDownTolerance`. Use the exact `scaledobject.kaito.sh/` prefix and canonical spellings. Reuse case-insensitive key normalization, require byte-identical values for aliases, and reject conflicts/unknown keys; values and metric fields remain case-sensitive.
- **Optional tuning:** retain scaler defaults; allow only `combinePolicy: AND`, stabilization 0–3600 seconds, cooldown 1–1800 seconds, and finite non-negative tolerances with compatible HPA feature gates. Reject empty/malformed values and scale-to-zero settings. High tolerances can suppress scaling.

### Three Replica Modes

| Mode | MRI input | Replica writer |
| --- | --- | --- |
| Fixed | Explicit replicas, or legacy default for new roles without autoscaling intent | MRI controller |
| Managed | Selected valid policy; nil replicas | KEDA HPA via child `/scale` |
| External | Nil replicas, no managed policy, explicit `scaledobject.kaito.sh/external-roles` marker | External writer |

The external marker is a strict JSON list of unique existing roles, e.g. `["decode"]`. Missing/false auto-provision alone does not mean external mode.

**Defaulting prerequisite:** align API markers and base/Helm CRDs, removing the Helm schema's unconditional role `default: 1`. Add mode-aware **mutating admission**, not just `SetDefaults` or validation: persist the legacy default one for new fixed roles, preserve omitted/null replicas for managed/external roles, and reject explicit-count conflicts. Preserve already-persisted nil ownership through baseline-aware updates/migration. Install schema and admission together before enabling policies.

Existing standalone InferenceSets keep their annotation format and semantics; do not require a role map or impose MRI-only validation on them. Existing fixed MRIs must not silently become autoscaled.

## Reconciliation and Writer Handoffs

```text
MRI policy
  → KAITO: validate, normalize, project child metadata
  → keda-kaito-scaler: reconcile the owned ScaledObject
  → KEDA: reconcile HPA configuration
  → HPA: write child InferenceSet /scale
  → KAITO: create Workspaces / drain before deletion
```

Resource ownership is **MRI → InferenceSet → ScaledObject → HPA**. The router/Endpoint Picker places requests and participates in draining; it does not control replica counts.

### Continuous Updates

- **MRI controller:** watch policy/ownership changes and child drift, including metadata-only gate, role-map and external-marker edits. Persist projected-key ownership; patch only matching MRI-owned children, remove stale owned keys, preserve unrelated metadata and reject ownership collisions. Filter every projected/scaler/control key from downstream workload-copy paths. Normalize metrics/defaults to avoid formatting-only patch loops.
- **Scaler controller:** extend its standalone annotation-update/cleanup path to opted-in MRI children. Watch child metadata and owned-object drift/deletion; update the existing ScaledObject's managed fields in place. Removed settings revert to documented defaults. Do not adopt manual autoscalers or recreate an object for ordinary bounds/threshold/tuning edits.
- **KEDA:** owns HPA configuration. MRI must not patch the HPA or reset replicas during policy updates. Changing a bound may subsequently change replicas through the HPA; it never bypasses draining.

For example, prefill `max-replicas: "8" → "12"` updates only prefill's child annotation, ScaledObject `maxReplicaCount`, then HPA `maxReplicas`; decode is unchanged.

This chain is not atomic. Retry conflicts, restarts and partial failures against the latest desired state; retain accepted configuration and mark pending/degraded until downstream state converges. Track a normalized desired/applied policy revision scoped to MRI/child UID, not just `observedGeneration`, to acknowledge metadata-only updates. Report policy acceptance, projection, scaler/HPA readiness, metric coverage and handoff/drain status separately from serving readiness. Avoid unconditional KEDA watches when the optional integration is absent.

### Single-Writer Transitions

1. **Enter managed:** stop MRI enforcement or confirm external-writer release before enabling scaling. Detect competing autoscalers by target/UID; report conflicts without adopting/deleting manual resources. New children may bootstrap at the InferenceSet default one; HPA converges to the minimum, with activation pending until capacity is ready.
2. **Update policy:** retain the HPA writer and reconcile in place. Reject invalid updates; if invalid stored state is discovered, retain accepted child configuration, suspend unsafe scaling decisions and report degradation.
3. **Leave managed:** in one MRI update, remove managed settings and select explicit fixed replicas or the external marker. Disable activation, delete only the owned ScaledObject/HPA without restoring replicas, and confirm control release **before** starting the replacement writer. External mode retains the last count and creates no autoscaler.
4. **Recover/replace:** retain cleanup identity across policy/role removal, disablement, restarts and child UID changes. A reused name is not the same target. Missing components leave handoff pending; operators must stop external writers not discoverable as Kubernetes autoscalers.

## Metrics and Safe Scale-Down

### Metric Contract

- Discover Workspaces by namespace and child owner UID, with MRI/role labels as additional boundaries. Sum request series per Workspace, deduplicate parallel-engine views, then average across eligible Workspaces—not workers. Reject unsupported topologies rather than changing units.
- Verify deployed engine metric names/types/labels and role-specific endpoints: prefill vLLM uses 5000; decode's sidecar uses 5000 and its vLLM engine uses **5001**. Confirm Service `/metrics` forwarding or configure the internal engine endpoint; do not accept arbitrary policy URLs.
- Require fresh, complete eligible-Workspace coverage (maximum age: two scrape intervals). Include coverage in readiness before adding a Workspace to the denominator. Missing, stale, negative, non-finite or partial metrics are errors, never zero load.
- Scale up above the up-threshold only when desired capacity is ready; below the down-threshold request stabilized downscale; otherwise hold. Reuse scaler defaults and one-replica rate limits within positive bounds. On metric errors, new policies remain pending and active policies hold/degrade; verify KEDA caching/formulas/bounds cannot produce a downscaling fallback. Preserve standalone aggregation behavior.

Native engine gauges exclude router-only backlog. Floors mitigate cold starts but do not guarantee client SLOs; stalled initialization must be reported rather than repeatedly allocating capacity.

### Candidate-Specific Drain Barrier

An HPA target reduction is **not permission to terminate active inference**. The InferenceSet controller, not the scaler, must:

1. Select one candidate Workspace and persist its UID, target and drain-attempt identity before changing routing; retain enough ready survivors for the target/floor.
2. Exclude that candidate from new router/EPP assignments while keeping connections/endpoints needed for accepted requests and KV transfers.
3. Require a fresh acknowledgment for that candidate and attempt: no queued/accepted requests, active generation or outstanding KV transfers, and no new assignments possible.
4. Recheck candidate UID, routing exclusion, current target and surviving capacity before deletion. Resume after restart; coordinate with rolling upgrades; cancel and restore routing if scale-up retains the candidate. Missing/stale acknowledgments or timeout keep it running—no forced deletion.

**Keep managed-role downscale disabled until the serving integration and failure tests exist.** Role-average metrics, cooldowns, PDBs and termination grace do not replace this barrier; start with observation or scale-up-only operation.

## Required Changes and Acceptance Criteria

| Area | Required work |
| --- | --- |
| Input/API | Select one input. Option #2 adds optional role `Annotations map[string]string`, JSON `annotations,omitempty`, string-valued OpenAPI map and deepcopy support. Both options require strict parsing/validation, mode-aware mutation and aligned base/Helm CRDs. |
| MRI status | Add optional `status.roles[]`, list-map keyed by type: ownership mode, policy revision, child/scaler/HPA name+UID refs, desired/ready counts, metric timestamp/expected/sampled coverage, and standard conditions. Keep top-level status fields; unknown metrics stay unset. |
| Drain status | Add optional controller-owned `InferenceSet.status.drain` to **both served API versions**: drain ID, Workspace name/UID, target, policy digest, phase/timestamps and conditions. Only the InferenceSet controller writes it; MRI summarizes it. Persist until deletion or canceled-drain routing recovery completes. |
| Controllers | Metadata-only watches, normalized projection, stale-key cleanup, revision-aware status, MRI-child scaler support, in-place updates and ordered writer release. Current MRI workload-template annotation copying is not the proposed child-metadata projection. |
| Metrics/serving | Complete role-specific coverage, Workspace aggregation, router/engine/connector drain request and acknowledgment integration. |

Update API/deepcopy code under `api/v1alpha1/` and `api/v1beta1/`, and both resources' manifests in `config/crd/bases/` and `charts/kaito/workspace/templates/`. Keep InferenceSet replica defaults/minimums, status replica/selector fields and `/scale` unchanged. No new resource kind, API version, MRI `/scale`, Workspace field or KEDA CRD change is needed.

Acceptance tests must cover:

- Equivalent normalized workload/policy output from the two examples as design fixtures, without requiring both production inputs; strict parser, gate/map consistency, aliases, conflicts, role isolation and metadata-size validation.
- Raw create/update through API-server schema defaulting, mutation and validation, with persisted readback for **base and Helm installs**: omitted/null managed/external replicas stay nil; legacy fixed defaults and explicit-count conflicts behave correctly. Round-trip new status through both served InferenceSet versions; test Option #2 map deepcopy if selected.
- Metadata-only edits and child drift; bounds/threshold/tuning updates and removal/default restoration; owned ScaledObject recovery, partial failures, restarts, UID changes and latest-policy status without a second replica writer.
- Missing/partial/stale metrics never cause downscale; drain timeout/restart, scale-up cancellation and rolling upgrades preserve active requests/KV transfers. Compare client errors/latency and GPU cost with fixed capacity.
- Fixed MRI and standalone scaler compatibility, ordered handoffs and both rollback paths below.

## Rollout and Rollback

Enable in order: aligned CRDs/admission → projection/scaler/validated metrics → tested drain integration. Publish compatible component versions. Users edit MRI policy, not generated children or HPA-owned counts, and inspect MRI role status plus child InferenceSets, ScaledObjects and HPAs for convergence.

- **KAITO downgrade:** while compatible KAITO still runs, release managed/external writers and select explicit, capacity-appropriate fixed counts. Confirm HPA cleanup/external release before MRI enforces counts; verify persisted non-nil counts and remove managed/external intent before downgrading chart/CRDs/controller. External mode is **not** a safe legacy downgrade target: the old Helm schema can default nil to one. Schema pruning is not autoscaler cleanup.
- **Scaler-only rollback:** retain KAITO/schema/admission that preserve ownership semantics; complete managed cleanup before enforcing fixed counts or starting an external writer. Never remove the scaler while its HPA still controls replicas.

## References

- [MultiRoleInference P/D proposal](20260424-multiroleinference-pd-disaggregation.md)
- [InferenceSet autoscaling proposal](20250918-introduce_inferenceset_autoscaling.md)
- [keda-kaito-scaler configuration](https://github.com/kaito-project/keda-kaito-scaler#multi-metric-example)
- [KAITO P/D deployment guide](https://github.com/kaito-project/kaito/blob/main/website/docs/prefill-decode-disaggregation.md)
