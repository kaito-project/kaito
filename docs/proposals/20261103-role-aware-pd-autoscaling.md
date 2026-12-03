---
title: Role-aware autoscaling for prefill/decode disaggregation
authors:
  - "@andyzhangx"
reviewers: []
creation-date: 2026-11-03
last-updated: 2026-12-03
status: provisional
see-also:
  - 20250918-introduce_inferenceset_autoscaling.md
  - 20260424-multiroleinference-pd-disaggregation.md
---

# Role-aware autoscaling for prefill/decode disaggregation

## Summary and scope

Add an opt-in, versioned `MultiRoleInference` (MRI) role-policy annotation, projected onto each child `InferenceSet`. The optional `keda-kaito-scaler` creates one `ScaledObject` per role; KEDA creates its HPA, which owns the child's steady-state replicas. One replica is one **Workspace**, potentially spanning GPUs/nodes—not a worker or GPU.

Each role selects its own native gauge; `vllm:num_requests_waiting` for prefill and `vllm:num_requests_running` for decode are examples, not required metrics or defaults. Independent positive bounds, readiness gates, stabilization, and rate limits accommodate different prompt/generation workloads without imposing a fixed role ratio.

Whole-MRI/node scaling, scale-to-zero, router/EPP triggers, predictive ratios, and typed policy fields are out of scope for v1.

This builds on the [InferenceSet proposal](20250918-introduce_inferenceset_autoscaling.md), [MRI proposal](20260424-multiroleinference-pd-disaggregation.md), and [role-aware design note](https://github.com/andyzhangx/demo/blob/fecf817fb2f2776d9409f45964add9b6c13bf484/llm/kaito-llm-d/kaito-role-aware-autoscaling-for-pd.md). It reuses the separately installed scaler, not a built-in MRI autoscaler.

## Source baseline and integration gaps

KAITO already creates role-specific InferenceSets with `/scale` and skips replica enforcement for nil role counts. The [optional scaler](https://github.com/kaito-project/keda-kaito-scaler) already supports structured metrics, conservative AND combination, readiness-gated scale-up, HPA rate limits, standalone annotation updates/disable cleanup, and MRI-owner-aware shared-EPP lookup. Reuse these capabilities; the remaining gaps are:

| Integration area | Required change |
| --- | --- |
| Replica modes | The base CRD permits nil role counts, but Helm still defaults them to one. Align schemas/defaulting and add persisted, mode-aware mutation; current MRI admission is validating-only. |
| Role-policy lifecycle | Project validated policy onto child metadata rather than workload templates; admit MRI-owned children through feature-gated scaler predicates, including cleanup, and coordinate replica-writer handoffs. Add role-scoped policy identity and conditions to MRI status. |
| Metric coverage | Require fresh, complete role coverage and verified engine endpoints. Service averaging already rejects total scrape failure or a metric absent everywhere, but skips failed Services, treats partial metric absence as zero, and clamps negative averages. |
| Scale-down | Extend existing readiness/upgrade-aware Workspace selection with candidate-specific request/KV drain acknowledgment before deletion. |

## Role policy

Use `autoscaling.kaito.sh/roles`, a strict YAML/JSON object keyed by role type, never array position. This is the single user-authored configuration; children and autoscalers are generated.

Example policy: metric choices, thresholds, bounds, and model/SKU are illustrative, not defaults.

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
          - name: vllm:num_requests_waiting # Example prefill gauge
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
          - name: vllm:num_requests_running # Example decode gauge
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

Configure one native gauge per role, bounds `1 <= min-replicas <= max-replicas`, and finite thresholds `0 <= downthreshold < upthreshold`; reuse scaler defaults for optional behavior settings. Reject unknown versions, duplicate/unknown roles, unsupported settings, and replica-mode conflicts. Size Workspace bounds for model parallelism, startup time, quota, and latency objectives.

Project validated policies onto matching child InferenceSet **metadata** as `scaledobject.kaito.sh/*` annotations, including `auto-provision: "true"`. Preserve unrelated metadata, remove stale projected settings, and keep policy/control annotations out of workload templates and pods. Replica ownership and policy updates follow the lifecycle below.

## Replica modes and persisted defaulting

| Role replicas | Policy | Mode |
| --- | --- | --- |
| Non-nil | Absent | Fixed: MRI enforces replicas |
| Nil | Present | Managed: scaler/HPA owns replicas |
| Nil | Absent | External: adapter installs no scaler |
| Non-nil | Present | Invalid |

The [Helm CRD](https://github.com/kaito-project/kaito/blob/main/charts/kaito/workspace/templates/kaito.sh_multiroleinferences.yaml) defaults omitted/null replicas to one; the [generated base CRD](https://github.com/kaito-project/kaito/blob/main/config/crd/bases/kaito.sh_multiroleinferences.yaml) does not. [MRI admission](https://github.com/kaito-project/kaito/blob/main/internal/webhook/workspace/webhooks.go) is validating-only, so changing `SetDefaults` alone cannot persist defaults.

Align API markers and base/Helm CRDs, removing unconditional replica defaults from installed schemas. Register **mode-aware mutating admission**: persist the legacy create default of one without autoscaling intent, but preserve nil for managed/external roles. Omission and null may both become absence; neither may become one for these modes. Reject explicit-count/policy conflicts instead of silently clearing counts. Enable policies only after schema and admission upgrades are ready.

Use `autoscaling.kaito.sh/external-roles`, a strict JSON list such as `["decode"]`, to distinguish external intent from legacy omission. Entries must be unique existing roles with nil replicas and no managed policy. Preserve previously persisted nil roles through baseline-aware updates or migration. Switching managed → external must add this marker when removing policy; switching to fixed must set explicit replicas. Keep control annotations out of workload templates.

## Ownership, lifecycle, and status

The control path is **MRI policy → child metadata → optional scaler → ScaledObject → KEDA HPA → child `/scale` → Workspaces**. Ownership remains `MRI → InferenceSet → ScaledObject → HPA`; MRI neither creates a second autoscaler nor copies HPA decisions into user-owned role counts.

1. Match children by role and owner UID; track an applied policy digest for annotation-only updates and drift. Detect competing autoscalers by target, not name; report `AutoscalerConflict` without adopting or deleting manual resources.
2. **Enter managed mode:** stop MRI enforcement or confirm external-writer release before activating the scaler. New children may bootstrap at the InferenceSet default one; HPA converges to the minimum. Report activation pending until minimum capacity is ready, without making MRI another replica writer.
3. **Update policy:** reconcile in place. Invalid updates must not replace the last accepted configuration; suspend unsafe decisions and report degradation.
4. **Leave managed mode:** disable scaling, remove its ScaledObject/HPA without restoring replicas, and confirm control release **before** fixed enforcement or another writer starts. External mode retains the last count and installs no autoscaler. Keep cleanup identity/watches across removal, feature disablement, retries, restarts, and UID changes; missing components leave handoff pending.

MRI writes per-role mode, applied digest, child/scaler reference, desired/ready replicas, metric freshness/coverage, and policy/scaler/metric/control-release/drain conditions. Keep these separate from serving readiness. Use owner-scoped access and avoid unconditional KEDA watches when the optional integration is absent. Operators must stop external writers that cannot be discovered as Kubernetes autoscalers.

### Scale-down barrier

A low role average does not identify an idle candidate: the example prefill queue excludes execution/KV transfer, and decode running excludes sidecar/router work. Stop routing new work to the selected Workspace, wait for membership convergence, then require a **candidate-specific drain acknowledgment** covering accepted requests, active generation, and outstanding KV transfers. Timeout or unavailable state blocks deletion.

Persist/recheck candidate identity, target count, and surviving ready capacity across retries/restarts; coordinate rolling upgrades and cancel drains when scale-up retains a candidate. Until load/failure tests demonstrate this barrier, allow only observation or scale-up-only preview. Readiness, cooldown, PDBs, and termination grace do not replace draining.

## Signals and availability

The [example vLLM gauges](https://github.com/vllm-project/vllm/blob/8407bc0bb6b0061dacb731ae3cc54b6035f112b3/vllm/v1/metrics/loggers.py) do not capture router-only backlog; replica floors mitigate cold starts but cannot guarantee client SLOs.

For each role's validated per-Workspace average, scale up above its up-threshold only when desired replicas are ready; request downscale below its down-threshold subject to stabilization and drain; otherwise hold. Reuse the [scaler's existing control](https://github.com/kaito-project/keda-kaito-scaler/blob/main/pkg/scaledobject/provisioner.go) and one-replica rate limits within positive bounds. Report stalled initialization rather than repeatedly allocating capacity; scale-to-zero behavior is out of scope.

### Collection contract

- Discover by namespace and child owner UID, with MRI/role labels as additional boundaries. Sum request series within each Workspace, deduplicate parallel-engine views, then average across eligible Workspaces—not workers. Reject unsupported topologies rather than silently changing units.
- Verify role-specific engine endpoints. In [P/D topology](https://github.com/kaito-project/kaito/blob/main/website/docs/prefill-decode-disaggregation.md), prefill vLLM uses 5000; decode's sidecar uses 5000 and vLLM uses **5001**. Confirm Service `/metrics` forwarding or configure internal engine endpoints. Validate metric names, types, units, and labels against the deployed engine/connector versions.
- Require fresh, complete eligible-Workspace coverage (maximum age: two scrape intervals); readiness includes coverage before adding replicas to the denominator. Missing, stale, non-finite, negative, or partially covered gauges are errors, never zero load.
- Propagate errors through KEDA/HPA without synthetic low values or downscaling fallbacks: new policies stay pending; active policies hold and report degradation. Verify caching, composite formulas, and bounds preserve this behavior. Restrict discovery/network access and do not accept arbitrary policy URLs.

Apply these coverage/error semantics to managed role policies without silently changing standalone [service-average behavior](https://github.com/kaito-project/keda-kaito-scaler/blob/main/pkg/aggregator/service_avg_aggregator.go). KV-cache utilization and latency remain monitoring-only in v1; future trigger support must retain per-Workspace draining.

## Implementation and acceptance

Implement schema/admission and policy projection first, then scaler handoffs and role-correct metrics. Preserve fixed MRI and standalone InferenceSet behavior. Start with observation/scale-up preview; enable downscale only after drain/failure testing and publish the tested component versions.

| Area | Acceptance criteria |
| --- | --- |
| Admission | Validate policy/modes and existing-nil migration. Exercise raw create/update through base and Helm schemas plus mutation/validation; read back nil managed/external counts, legacy default one, and explicit-count rejection, including upgrades. |
| Lifecycle | Verify metadata projection/filtering, annotation-only updates, drift/UID recreation, manual conflicts, missing components, and cleanup across disable/restart before new writers; preserve standalone behavior. |
| Metrics/control | Verify decode endpoint, Workspace identity/deduplication, partial/missing/stale/invalid samples versus zero, readiness, bounds, and rate limits. Metric loss must not downscale. |
| Load/failure | Exercise bursts, cold starts/quota failures, long generation/KV transfers, drain timeout/restart, rollout and scale-up cancellation. Compare client latency/errors, scaling delay, ready capacity, and GPU cost against fixed capacity. |
| Rollback | Verify writer release and persisted fixed counts before legacy downgrade; external handoff requires compatible retained schema/admission. |

## Upgrade and rollback

Install compatible schemas/admission and optional components before enabling policies. Benchmark against workload SLOs: role averages hide hotspots, new replicas do not rebalance KV automatically, and conservative scale-up may react slowly.

- **KAITO downgrade:** while compatible KAITO still runs, transition all managed/external roles to explicit, capacity-appropriate fixed counts. Confirm managed ScaledObject/HPA cleanup or external-writer release before MRI enforces counts. Verify persisted non-nil counts and remove control annotations before downgrading chart/CRDs/controller. Legacy Helm defaults nil to one, so external mode is not a safe downgrade target.
- **Scaler-only rollback/external handoff:** retain KAITO/schema/admission that preserve external mode, finish managed cleanup, then start the replacement writer. Otherwise use fixed counts. Do not remove the scaler while its HPA still controls replicas.

## History

- 2026-11-03: Initial source-reviewed proposal; no runtime changes.
- 2026-11-30: Condensed proposal, retaining admission and downgrade review fixes.
- 2026-12-03: Clarified metric examples, refreshed main-branch integration gaps, and condensed the design.
