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

Whole-MRI/node scaling, scale-to-zero, router/EPP triggers, predictive ratios, and typed policy fields are out of scope for v1.

This builds on the [InferenceSet proposal](20250918-introduce_inferenceset_autoscaling.md), [MRI proposal](20260424-multiroleinference-pd-disaggregation.md), and [role-aware design note](https://github.com/andyzhangx/demo/blob/fecf817fb2f2776d9409f45964add9b6c13bf484/llm/kaito-llm-d/kaito-role-aware-autoscaling-for-pd.md). It reuses the separately installed scaler, not a built-in MRI autoscaler.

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

Replica ownership has three modes: **fixed** roles specify replicas and MRI enforces them; **managed** roles have nil replicas plus a role policy and HPA controls the child; **external** roles have nil replicas and no managed policy, leaving control to an external writer. Explicit replicas and a managed policy are mutually exclusive.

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

A lower HPA replica target is a request to remove capacity, not permission to terminate active inference. The example role averages cannot prove that a particular Workspace has finished generation or KV transfers. For managed roles, add the following deletion gate to **KAITO's InferenceSet controller**; the scaler continues to provide scaling signals and does not select or delete Workspaces.

1. **Select and record a candidate.** When actual replicas exceed the child target, the InferenceSet controller selects one Workspace using its readiness/upgrade-aware selection. Persist the candidate UID and target count as drain state before changing routing, and retain enough ready survivors for the requested count and configured floor.
2. **Stop new assignments.** KAITO requests the role's router/Endpoint Picker to make that candidate ineligible for new requests. Wait for routing membership to converge, while preserving the endpoint and connections needed to finish accepted requests and KV transfers. Do not delete the Workspace or its pods at this point.
3. **Wait for completion.** The serving integration must report a fresh acknowledgment for that candidate and drain attempt: no queued/accepted requests, active generation, or outstanding KV transfers remain, and no new assignments can arrive. This requires a drain request/status contract with the router and inference/connector components; scraping a role-average gauge is not sufficient.
4. **Recheck and delete.** KAITO verifies the same candidate UID, valid acknowledgment, current target, and surviving ready capacity, then deletes that Workspace. Missing/stale status or timeout leaves it running and reports drain pending/failed; timeout must not force deletion. On restart, resume from recorded state. Coordinate with rolling upgrades, and cancel the drain and restore routing if scale-up retains the candidate.

Until this serving integration and failure tests are available, keep managed-role downscale disabled and offer only observation or scale-up preview. Cooldowns, PDBs, and termination grace are not substitutes for this gate.

## Signals and availability

The [example vLLM gauges](https://github.com/vllm-project/vllm/blob/8407bc0bb6b0061dacb731ae3cc54b6035f112b3/vllm/v1/metrics/loggers.py) do not capture router-only backlog; replica floors mitigate cold starts but cannot guarantee client SLOs.

For each role's validated per-Workspace average, scale up above its up-threshold only when desired replicas are ready; request downscale below its down-threshold subject to stabilization and drain; otherwise hold. Reuse the [scaler's existing control](https://github.com/kaito-project/keda-kaito-scaler/blob/main/pkg/scaledobject/provisioner.go) and one-replica rate limits within positive bounds. Report stalled initialization rather than repeatedly allocating capacity; scale-to-zero behavior is out of scope.

### Collection contract

- Discover by namespace and child owner UID, with MRI/role labels as additional boundaries. Sum request series within each Workspace, deduplicate parallel-engine views, then average across eligible Workspaces—not workers. Reject unsupported topologies rather than silently changing units.
- Verify role-specific engine endpoints. In [P/D topology](https://github.com/kaito-project/kaito/blob/main/website/docs/prefill-decode-disaggregation.md), prefill vLLM uses 5000; decode's sidecar uses 5000 and vLLM uses **5001**. Confirm Service `/metrics` forwarding or configure internal engine endpoints. Validate metric names, types, units, and labels against the deployed engine/connector versions.
- Require fresh, complete eligible-Workspace coverage (maximum age: two scrape intervals); readiness includes coverage before adding replicas to the denominator. Missing, stale, non-finite, negative, or partially covered gauges are errors, never zero load.
- Propagate errors through KEDA/HPA without synthetic low values or downscaling fallbacks: new policies stay pending; active policies hold and report degradation. Verify caching, composite formulas, and bounds preserve this behavior. Restrict discovery/network access and do not accept arbitrary policy URLs.

Apply these coverage/error semantics to managed role policies without silently changing standalone [service-average behavior](https://github.com/kaito-project/keda-kaito-scaler/blob/main/pkg/aggregator/service_avg_aggregator.go). KV-cache utilization and latency remain monitoring-only in v1; future trigger support must retain per-Workspace draining.

## Source baseline and integration gaps

[kaito](https://github.com/kaito-project/kaito) already creates role-specific InferenceSets with `/scale` and skips replica enforcement for nil role counts. [keda-kaito-scaler](https://github.com/kaito-project/keda-kaito-scaler) already supports structured metrics, readiness-gated scale-up, HPA rate limits, standalone annotation updates/disable cleanup, and MRI-owner-aware shared-EPP lookup. Remaining changes are assigned below.

| Area | Repository | Required change |
| --- | --- | --- |
| Replica modes and admission | **kaito** | Align [Helm defaults](https://github.com/kaito-project/kaito/blob/main/charts/kaito/workspace/templates/kaito.sh_multiroleinferences.yaml) with the [base CRD](https://github.com/kaito-project/kaito/blob/main/config/crd/bases/kaito.sh_multiroleinferences.yaml), and add mode-aware mutation to the currently [validating-only MRI admission](https://github.com/kaito-project/kaito/blob/main/internal/webhook/workspace/webhooks.go). Helm currently defaults omitted/null role counts to one; the base CRD does not. |
| Policy and writer lifecycle | **kaito + keda-kaito-scaler** | KAITO validates/projects child policy, filters workload annotations, and records per-role status/handoffs. The scaler admits opted-in MRI children through its predicates and extends cleanup for ordered writer release. |
| Metric coverage | **keda-kaito-scaler**, with endpoint wiring in **kaito** | Require fresh, complete role coverage and verified engine endpoints. Current averaging rejects total failure but skips failed Services, treats partially missing metrics as zero, and clamps negative averages. |
| Safe scale-down | **kaito**, plus router/engine/connector integration | Add the candidate-specific deletion gate above. The serving components must provide routing exclusion and drain acknowledgment; role metrics from the scaler cannot establish these guarantees. |

## Delivery and rollback

- **Enable in stages:** install aligned CRDs and mode-aware admission before accepting policies; then enable child-policy/scaler integration and validated metrics. Start with observation or scale-up-only operation, and enable downscale only after the drain gate passes failure testing. Publish the tested component versions.
- **Acceptance gates:** verify persisted replica modes through both base and Helm schemas, single-writer handoffs and restart cleanup, and that missing/partial/stale metrics never trigger downscale. Exercise drain timeout, restart, scale-up cancellation, and rolling upgrades under active requests/KV transfers. Preserve fixed MRI and standalone behavior; compare client latency/errors and GPU cost with fixed capacity.
- **KAITO downgrade:** while compatible KAITO still runs, release managed/external writers and switch roles to explicit, capacity-appropriate fixed counts. Confirm ScaledObject/HPA cleanup or external-writer release **before** MRI enforces counts; verify persisted non-nil counts and remove control annotations before downgrading chart/CRDs/controller. External mode is not a safe legacy downgrade target because Helm can default nil to one.
- **Scaler-only rollback:** retain compatible KAITO/schema/admission, finish managed cleanup, then start an external writer or enforce fixed counts. Do not remove the scaler while its HPA still controls replicas.

## History

- 2026-11-03: Initial source-reviewed proposal; no runtime changes.
- 2026-11-30: Condensed proposal, retaining admission and downgrade review fixes.
- 2026-12-03: Clarified metric examples, assigned integration gaps by repository, specified the drain sequence, and condensed delivery/rollback guidance.
