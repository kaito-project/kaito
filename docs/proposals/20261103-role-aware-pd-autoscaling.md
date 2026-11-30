---
title: Role-aware autoscaling for prefill/decode disaggregation
authors:
  - "@andyzhangx"
reviewers: []
creation-date: 2026-11-03
last-updated: 2026-11-30
status: provisional
see-also:
  - 20250918-introduce_inferenceset_autoscaling.md
  - 20260424-multiroleinference-pd-disaggregation.md
---

# Role-aware autoscaling for prefill/decode disaggregation

## Summary and scope

Add an opt-in, versioned `MultiRoleInference` (MRI) role-policy annotation, projected onto each child `InferenceSet`. The optional `keda-kaito-scaler` creates one `ScaledObject` per role; KEDA creates its HPA, which owns the child's steady-state replicas. One replica is one **Workspace**, potentially spanning GPUs/nodes—not a worker or GPU.

Prefill uses native `vllm:num_requests_waiting`; decode uses native `vllm:num_requests_running`. Independent positive bounds, readiness gates, stabilization, and rate limits accommodate different prompt/generation workloads without imposing a fixed role ratio.

**Proposal only—not implemented or deployable through existing annotations.** KAITO and scaler changes are required. No runtime/cluster was inspected; numbers below are illustrative, not production defaults. Whole-MRI/node scaling, scale-to-zero, router/EPP triggers, predictive ratios, and typed policy fields are out of scope for v1.

This builds on the [InferenceSet proposal](20250918-introduce_inferenceset_autoscaling.md), [MRI proposal](20260424-multiroleinference-pd-disaggregation.md), and [role-aware design note](https://github.com/andyzhangx/demo/blob/fecf817fb2f2776d9409f45964add9b6c13bf484/llm/kaito-llm-d/kaito-role-aware-autoscaling-for-pd.md). It reuses the separately installed scaler, not a built-in MRI autoscaler.

## Source baseline and integration gaps

Pinned source snapshots: KAITO [`4c450c32`](https://github.com/kaito-project/kaito/tree/4c450c328a21047f7fa576780a086cc1a393cc95), scaler [`3964e100`](https://github.com/kaito-project/keda-kaito-scaler/tree/3964e100f0093ec609b663704e726f2bb3fe8fd9). These are not a tested release combination.

| Existing behavior | Required change |
| --- | --- |
| MRI creates role-specific InferenceSets with `/scale`; nil role replicas skip MRI enforcement. | Preserve Workspace units and one replica writer. |
| Helm defaults omitted/null replicas to one; generated base CRD does not. MRI admission is validating-only. | Align installed schemas and implement persisted, mode-aware mutation; see below. |
| MRI propagates annotations into child workload templates. Scaler predicates exclude MRI-owned children. | Project validated policy onto child metadata; add owner-aware, feature-gated eligibility and cleanup events. |
| Scaler supports structured metrics, conservative AND combination, scale-up readiness, and HPA rate limits. | Reuse these semantics, not maximum-of-HPA recommendations. |
| Service-average collection skips failed Services and can count missing series as zero. | Require full, fresh role coverage and correct engine endpoints. |
| InferenceSet deletes surplus Workspaces using readiness/upgrade constraints. | Require candidate-specific request/KV drain acknowledgment before deletion. |
| MRI status lacks per-role autoscaling state. | Add policy identity and role-scoped conditions. |

## Role policy

Use `autoscaling.kaito.sh/roles`, a strict YAML/JSON object keyed by role type, never array position. This is the single user-authored configuration; children and autoscalers are generated.

**Proposed example; not deployable on existing releases:**

```yaml
apiVersion: kaito.sh/v1alpha1
kind: MultiRoleInference
metadata:
  name: phi-4-mini
  annotations:
    autoscaling.kaito.sh/roles: |
      version: v1alpha1
      roles:
        prefill:
          min-replicas: "1"
          max-replicas: "8"
          combinepolicy: AND
          scaleupstabilizationwindow: "60"
          scaleupcooldown: "900"
          scaledownstabilizationwindow: "1800"
          scaledowncooldown: "1800"
          metrics:
          - name: vllm:num_requests_waiting
            type: gauge
            source: modelpod
            aggregation: service-avg
            upthreshold: 8
            downthreshold: 1
        decode:
          min-replicas: "2"
          max-replicas: "16"
          combinepolicy: AND
          scaleupstabilizationwindow: "60"
          scaleupcooldown: "900"
          scaledownstabilizationwindow: "1800"
          scaledowncooldown: "1800"
          metrics:
          - name: vllm:num_requests_running
            type: gauge
            source: modelpod
            aggregation: service-avg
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
    replicas: null
    instanceType: Standard_NC24ads_A100_v4
  - type: decode
    replicas: null
    instanceType: Standard_NC24ads_A100_v4
```

Bounds count Workspaces, do not reserve quota, and must reflect model parallelism, initialization time, traffic, and latency objectives. The model/SKU is illustrative, not validated capacity.

### Validation and projection

- Require `version: v1alpha1`; reject malformed input, unsupported versions, duplicate/unknown keys, and roles absent from `spec.roles`. Limit decoded size (proposed 16 KiB); reject recursive aliases and excessive expansion.
- The role-key allowlist is exactly the scalar keys and `metrics` shown above. Require string integer bounds `1 <= min-replicas <= max-replicas <= MaxInt32`, `combinepolicy: AND`, and exactly one role-appropriate gauge as shown: prefill waiting or decode running, with `modelpod`/`service-avg`.
- Thresholds must be finite and non-negative, with `downthreshold < upthreshold`; equality holds. Behavior scalars use strings and version-pinned scaler defaults when omitted. Validate stabilization windows `[0, 3600]` seconds and HPA policy periods `[1, 1800]` seconds. Generated behavior must match supported Kubernetes/KEDA versions and feature gates.
- Reject non-nil replicas with a policy, global `scaledobject.kaito.sh/*` settings on MRI, arbitrary KEDA fields, scrape URLs, metric names, ownership markers, derived queries, and per-direction HPA tolerance.
- Validate create/update, including annotation-only updates, and revalidate persisted state during reconciliation. Invalid updates must not silently replace or disable working policy.
- On matching **child metadata**, serialize metrics to `scaledobject.kaito.sh/metrics`, prefix scalar keys with `scaledobject.kaito.sh/`, and set `scaledobject.kaito.sh/auto-provision: "true"`. Preserve unrelated metadata; remove stale adapter-owned keys.
- Add controller-owned parent UID and policy digest markers. Scaler verifies the live owner and accepted parent policy; annotations alone do not prove ownership. Filter policy/control markers out of child templates, Workspaces, and pods; retain ordinary annotation propagation.

Annotations reuse the optional scaler vocabulary while policy evolves. Typed fields or a separate policy resource remain future alternatives; any migration must preserve one authoritative policy source.

## Replica modes and persisted defaulting

| Role replicas | Policy | Mode |
| --- | --- | --- |
| Non-nil | Absent | Fixed: MRI enforces replicas |
| Nil | Present | Managed: scaler/HPA owns replicas |
| Nil | Absent | External: adapter installs no scaler |
| Non-nil | Present | Invalid |

**Schema/admission changes are prerequisites.** The pinned [Helm CRD](https://github.com/kaito-project/kaito/blob/4c450c328a21047f7fa576780a086cc1a393cc95/charts/kaito/workspace/templates/kaito.sh_multiroleinferences.yaml#L152-L159) defaults omitted/null replicas to one before admission; the [generated base CRD](https://github.com/kaito-project/kaito/blob/4c450c328a21047f7fa576780a086cc1a393cc95/config/crd/bases/kaito.sh_multiroleinferences.yaml) does not. [MRI webhook registration](https://github.com/kaito-project/kaito/blob/4c450c328a21047f7fa576780a086cc1a393cc95/pkg/workspace/webhooks/webhooks.go#L80-L88) is validating-only: changing `SetDefaults` cannot persist defaults.

Remove unconditional replica defaults and align API markers, generated/base and Helm CRDs, including installed schemas on upgrade. Implement and register a serving **mode-aware mutating/defaulting admission path**: persist legacy create default one without autoscaling intent; leave managed/external replicas absent. Go cannot distinguish omission from null; schema pruning null to absence is acceptable only without restoring one. Never clear explicit non-nil values to repair schema defaulting: conflicting explicit counts must fail validation. Keep validation consistent with mutation and gate activation on installed schema/admission readiness.

Introduce `autoscaling.kaito.sh/external-roles`, a strict JSON list such as `["decode"]`, solely as external-mode intent. Listed roles must exist, have nil replicas and no managed policy; reject duplicates, unknown roles, and overlap. Mutation recognizes this marker; exclude it from workload propagation.

Preserve existing persisted nil roles as external through baseline-aware updates or explicit migration before enabling mutation. Removing managed policy for external mode requires adding this marker in the same update; fixed transition sets explicit replicas. Test raw admission payloads and persisted readback, not only decoded controller objects.

## Ownership, lifecycle, and status

The control path is **MRI policy → child InferenceSet metadata → optional scaler → ScaledObject → KEDA HPA → child `/scale` → Workspaces**. Owner references remain `MRI → InferenceSet → ScaledObject → HPA`. Scaler constructs ScaledObjects; MRI must not duplicate it or feed HPA decisions into user-owned MRI replica fields.

1. Validate policy/modes and detect competing ScaledObjects/HPAs by target, not names. Never adopt, overwrite, or delete manual autoscalers; report `AutoscalerConflict`. Operators remain responsible for undiscoverable external writers.
2. Match children by role and owner UID. Reconcile annotation updates, child drift, and scaler readiness; record an applied digest because metadata-only updates need not increment generation.
3. **Fixed → managed:** stop MRI enforcement before activation; validate ownership, conflicts, and metrics. New children may bootstrap at the InferenceSet default one; HPA converges to the minimum. Report activation pending until minimum capacity is ready; MRI is not a recurring minimum writer.
4. **Policy update:** reconcile in place without a second autoscaler. On dynamic validation failure, retain last accepted configuration, suspend unsafe decisions, and report degradation.
5. **Managed → fixed/external:** disable managed scaling, remove its ScaledObject/HPA without replica restoration, and confirm control release **before** fixed enforcement or another writer starts. External mode retains the last count and installs no policy. Preserve cleanup identity across retries/restarts; policy removal alone does not prove cleanup.
6. **External → managed:** remove the marker and confirm the old writer is gone before activation. Deletion/recreation uses owner UIDs and finalizers as needed; reused names must not inherit stale scaler state. Removal/disable events must cross eligibility predicates.

Unavailable scaler means handoff stays pending, not an orphan-HPA race. Feature disablement must retain cleanup watches until resources are gone. Use owner-scoped RBAC; avoid unconditional KEDA watches when the optional integration is absent and report incompatible/missing components explicitly.

MRI alone writes proposed per-role status: mode, digest, child/scaler reference, desired/ready replicas, sample time/coverage, and conditions (`PolicyAccepted`, `AutoscalerReady`, `MetricsAvailable`, `ReplicaControlReleased`, `DrainBlocked`). Keep serving readiness separate and emit bounded Events for conflicts, missing components/metrics, initialization, capacity, cleanup, and drain failures. These additions require API/generated-artifact work.

### Scale-down barrier

A low role average does not identify an idle candidate: zero prefill waiting may coexist with execution/KV transfer, and decode running excludes sidecar/router work.

Before deleting a selected Workspace, stop routing new work to it and wait for membership convergence. Require a **candidate-specific router/sidecar/runtime drain acknowledgment** that accepted requests, active generation, and outstanding KV transfers finished. Timeout or unavailable state holds removal and reports failure—no forced deletion; administrative removal is separate.

Across retries/restarts, recheck owner UID, target count, and surviving ready capacity. Cancel drains safely when scale-up retains a candidate; coordinate concurrent rolling upgrades. Until demonstrated under load/failure tests, permit only observation or **scale-up-only preview**, not unattended production downscale. Readiness, cooldown, PDBs, and termination grace alone do not establish this guarantee.

## Signals and availability

Native registrations are pinned to [vLLM `8407bc0b`](https://github.com/vllm-project/vllm/blob/8407bc0bb6b0061dacb731ae3cc54b6035f112b3/vllm/v1/metrics/loggers.py), not verified deployment behavior. Prefill waiting counts only the queue inside vLLM; decode running counts executing model requests, not all P/D work. Router-only backlog is invisible: floors mitigate cold starts but cannot guarantee client SLOs.

For each role's validated per-Workspace gauge average: above the up-threshold scales up only when desired replicas are ready; below the down-threshold requests downscale subject to stabilization and drain; otherwise hold, always within positive bounds. Reuse the [provisioner](https://github.com/kaito-project/keda-kaito-scaler/blob/3964e100f0093ec609b663704e726f2bb3fe8fd9/pkg/scaledobject/provisioner.go): composite up/down/hold values are 2.0/0.5/1.0 against target 1, with HPA changes capped at one replica per allowed period. KEDA zero-replica cooldown is distinct and out of scope. Surface stalled initialization rather than repeatedly allocating more capacity.

### Collection contract

- Discover by child owner UID and namespace, using MRI/role labels as additional boundaries. Attach Kubernetes identity during discovery; do not merge same-named models across MRIs/clusters.
- Sum intended request series **within each Workspace**, then average over the complete eligible role set. Deduplicate multi-engine/tensor-parallel views of the same request; never divide by worker count. Reject unsupported heterogeneous topology rather than change units silently.
- In [P/D topology](https://github.com/kaito-project/kaito/blob/4c450c328a21047f7fa576780a086cc1a393cc95/website/docs/prefill-decode-disaggregation.md), prefill vLLM uses 5000; decode's sidecar uses 5000 and vLLM uses **5001**. Scaler discovers Workspace Services: verify `/metrics` forwarding or add role-aware internal endpoint configuration; never assume one global port or scrape the sidecar accidentally.
- Pin KAITO/scaler/KEDA/Kubernetes, actual vLLM image digest, connector, and routing versions. Inspect real `/metrics` names, TYPE, units, labels, and values under load, after scaling, and on upgrades.
- Require fresh, complete eligible-Workspace coverage (proposed maximum age: two scrape intervals). Readiness includes coverage before adding replicas to the denominator. Missing, stale, non-finite, negative, or partially covered gauges are errors, never zero load.
- Propagate errors through KEDA/HPA without synthetic low values or downscaling fallbacks. New policies stay pending; active policies hold and report degradation. Verify caching, composite formulas, activation, and bounds cannot cause unsafe downscale during errors. Optional observation failures affect only that observation.
- Restrict namespace discovery/RBAC and network access; accept no arbitrary policy URLs and verify service identity on new TLS paths.

The current [service-average aggregator](https://github.com/kaito-project/keda-kaito-scaler/blob/3964e100f0093ec609b663704e726f2bb3fe8fd9/pkg/aggregator/service_avg_aggregator.go) does **not** satisfy these failure semantics; managed policies need explicit implementation without silently changing standalone defaults.

### Future work

Native KV utilization (fraction, not percent), engine-local latency histograms, and reset-aware generation-token rates remain observational in v1. Histogram means are not P95 or client-visible P/D latency. Later derived signals require identity/deduplication, sufficient observations, full coverage, and an authenticated adapter. A KV guard should block unsafe contraction without requiring high KV usage for expansion; simply appending KV to today's AND list is incorrect. Raw KV events and counters are not queued-work metrics. These extensions do not replace candidate drain.

## Implementation and acceptance

Implement schema/defaulting/migration and projection/status first; then scaler eligibility, ordered handoffs, role-correct collection, and fail-closed metrics. Preserve legacy fixed MRI and standalone InferenceSet behavior. Open native-gauge observation/scale-up preview only after compatibility verification; release bidirectional scaling only after drain and failure testing. Publish a tested version matrix and tuned operational guidance.

| Layer | Required implementation evidence |
| --- | --- |
| Parser/admission | Versions, duplicate/unknown keys, size/aliases, bounds/thresholds/HPA ranges, role reorder, conflicts, external overlap/migration, annotation-only updates. Raw create/update through API-server schema defaulting plus mutation/validation for base and Helm installs/upgrades; read back nil managed/external replicas, legacy default one, and rejection of explicit-count conflicts. |
| Reconciliation/lifecycle | Correct projection/filtering and stale-key removal; digest/drift/UID recreation; one autoscaler per role; manual conflicts; standalone compatibility; missing components; removal/disable/restarts; cleanup before new writers and no count restoration. |
| Metrics/control | Decode endpoint, identity isolation, per-Workspace deduplication, full/partial failures, missing/stale/invalid versus genuine zero, readiness, bounds, hysteresis, stabilization/rate limits; metric loss never downscales. |
| P/D load/failure | Role-specific bursts, cold starts/quota failures, long generation/KV transfers, drain timeout/restart, concurrent rollout and scale-up cancellation. Compare client latency/errors, scaling delay, ready capacity, and GPU cost against fixed capacity. |
| Rollback | External handoff only with compatible retained KAITO; legacy downgrade only after fixed counts and writer release; persisted counts remain stable through schema rollback/reconciliation. |

These are future acceptance criteria, **not tests run by this documentation PR**. GPU/cluster validation requires an explicitly approved implementation environment.

## Upgrade and rollback

Install compatible schemas/admission and optional components before enabling policies. Missing components must report actionable state. Annotation blobs are atomic and less discoverable than fields; role averages hide hotspots, new replicas do not rebalance KV automatically, and conservative readiness/one-replica steps may react slowly. Benchmark rather than promise SLOs. Drain integration and existing-nil migration remain release blockers.

- **KAITO downgrade:** while compatible KAITO still runs, transition every managed/external role to explicit, capacity-appropriate fixed counts. Wait for managed ScaledObject/HPA cleanup and control release before MRI enforces counts; stop external writers and confirm release before fixed ownership. Verify persisted non-nil counts and remove managed/external annotations through supported transitions **before** downgrading KAITO/chart/CRDs. Legacy Helm converts nil to one and the legacy controller enforces it: external mode is not safe for that downgrade.
- **Scaler-only rollback/external handoff:** retain KAITO and installed schema/admission that preserve external mode. Complete managed cleanup before starting any external writer; external mode installs none. Otherwise use fixed counts. Never remove the managed scaler first and strand an active HPA.

## History

- 2026-11-03: Initial source-reviewed proposal; no runtime changes.
- 2026-11-30: Condensed proposal, retaining admission and downgrade review fixes.
