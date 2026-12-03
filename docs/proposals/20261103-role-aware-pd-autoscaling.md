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

# Role-Aware Autoscaling for Prefill/Decode Inference

## Summary

Add an opt-in, versioned `MultiRoleInference` (MRI) role-policy annotation, projected onto each child `InferenceSet`. The optional `keda-kaito-scaler` creates one `ScaledObject` per role; KEDA creates its HPA, which owns the child's steady-state replicas. One replica is one **Workspace**, potentially spanning GPUs/nodes—not a worker or GPU.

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
- Router/EPP-derived scaling triggers, predictive role ratios, and typed policy fields.
- KV-cache and latency-based scaling in v1; these remain monitoring signals.

## Proposal

### Scaling Flow

1. The user adds a role-policy annotation to MRI and leaves managed role replica counts nil.
2. KAITO validates the policy and projects it onto the matching child InferenceSets.
3. The optional scaler reconciles one ScaledObject per opted-in role and supplies validated role metrics to KEDA.
4. KEDA's HPA updates the child InferenceSet through `/scale` within its configured bounds.
5. KAITO reconciles Workspaces, applying the candidate-specific drain gate before managed-role scale-down.

## Architecture

```text
MultiRoleInference: role-policy annotation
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

### User-Facing CR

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

### Policy Rules

Configure one native gauge per role, bounds `1 <= min-replicas <= max-replicas`, and finite thresholds `0 <= downthreshold < upthreshold`; reuse scaler defaults for optional behavior settings. Reject unknown versions, duplicate/unknown roles, unsupported settings, and replica-mode conflicts. Size Workspace bounds for model parallelism, startup time, quota, and latency objectives.

### Replica Ownership and Defaulting

Replica ownership has three modes: **fixed** roles specify replicas and MRI enforces them; **managed** roles have nil replicas plus a role policy and HPA controls the child; **external** roles have nil replicas and no managed policy, leaving control to an external writer. Explicit replicas and a managed policy are mutually exclusive.

Align API markers and base/Helm CRDs, removing unconditional replica defaults from installed schemas. Register **mode-aware mutating admission**: persist the legacy create default of one without autoscaling intent, but preserve nil for managed/external roles. Omission and null may both become absence; neither may become one for these modes. Reject explicit-count/policy conflicts instead of silently clearing counts. Enable policies only after schema and admission upgrades are ready.

Use `autoscaling.kaito.sh/external-roles`, a strict JSON list such as `["decode"]`, to distinguish external intent from legacy omission. Entries must be unique existing roles with nil replicas and no managed policy. Preserve previously persisted nil roles through baseline-aware updates or migration. Switching managed → external must add this marker when removing policy; switching to fixed must set explicit replicas. Keep control annotations out of workload templates.

### CRD Changes

The annotation-based policy avoids new autoscaling **spec** fields, but implementing this design still changes two KAITO CRDs: `MultiRoleInference` and `InferenceSet`.

| Resource / field | Current schema | Proposed change |
| --- | --- | --- |
| `MultiRoleInference.spec.roles[].replicas` (`v1alpha1`) | Optional integer, minimum 1. The Go type and base CRD have no unconditional default, but the Helm CRD sets `default: 1`. | Remove the Helm default and keep both schemas aligned: optional, minimum 1, **no schema default**. Persist the legacy fixed-mode default through mode-aware mutating admission; preserve nil for managed/external roles. No field type change is needed. |
| `MultiRoleInference.status.roles[]` (`v1alpha1`) | Does not exist; status currently contains only `conditions` and `observedGeneration`. | Add optional per-role status, keyed by `type`, for replica ownership, accepted policy, resource identity, metric coverage, and handoff/drain conditions. Keep the existing top-level fields. |
| `InferenceSet.status.drain` (`v1alpha1` and `v1beta1`) | Does not exist; current replica/condition status cannot identify a persisted drain attempt. | Add an optional controller-owned drain record for the single active candidate in each managed role. Persist this before changing routing, and clear it after completed deletion or canceled-drain routing recovery. |

**New status fields:**

- `MultiRoleInference.status.roles[]`: `type` (`prefill` or `decode`), `mode` (`fixed`, `managed`, or `external`), `appliedPolicyDigest`, `inferenceSetRef`, `scaledObjectRef`, `hpaRef`, `desiredReplicas`, `readyReplicas`, `metrics`, and `conditions`. Resource references retain name/UID for cleanup across recreation or policy removal; retain handoff state until the previous writer releases control. `metrics` contains `lastSampleTime`, `expectedWorkspaces`, and `sampledWorkspaces`; unknown observations remain unset, not synthetic zero load. Use a list-map keyed by `type` and standard `metav1.Condition` entries keyed by condition type.
- `InferenceSet.status.drain`: `drainID`, `workspaceRef` (name/UID), `targetReplicas`, `policyDigest`, `phase`, `startedAt`, `acknowledgedAt`, and `conditions`. The candidate/attempt identity must match the serving acknowledgment; revalidate freshness and routing exclusion before deletion rather than trusting a stored timestamp alone. Only the InferenceSet controller writes this record; it observes the serving components' drain acknowledgment through their integration contract. MRI summarizes this state rather than maintaining a second drain state machine.

All new status containers are optional for existing objects. Add the drain schema to **both served InferenceSet versions** so version round-trips do not prune it. The changes require updates to:

- API types and generated deepcopy code under `api/v1alpha1/` and `api/v1beta1/`.
- `config/crd/bases/kaito.sh_multiroleinferences.yaml` and `charts/kaito/workspace/templates/kaito.sh_multiroleinferences.yaml`.
- `config/crd/bases/kaito.sh_inferencesets.yaml` and `charts/kaito/workspace/templates/kaito.sh_inferencesets.yaml`.

**Unchanged schema:** retain `InferenceSet.spec.replicas` (including its default of 1 and minimum of 0), `status.replicas`, `status.readyReplicas`, `status.selector`, and the existing `/scale` paths. Managed policies impose positive bounds without changing standalone InferenceSet semantics. No new resource kind, API version, MRI `/scale`, Workspace CRD field, or KEDA CRD modification is required. The role policy and external-role marker remain metadata annotations; they do not add typed spec fields.

**Non-CRD work:** policy parsing/validation, persisted mode-aware mutation and webhook registration/configuration, child annotation projection, scaler predicates/cleanup, and router/engine drain integration remain controller/webhook changes. Update CRDs and admission together before enabling managed policies; test status round-trips through both served InferenceSet versions as well as persisted MRI defaults.

## Controller-Generated Resources

### 1. Child InferenceSet Annotations

Project validated policies onto matching child InferenceSet **metadata** as `scaledobject.kaito.sh/*` annotations, including `auto-provision: "true"`. Preserve unrelated metadata, remove stale projected settings, and keep policy/control annotations out of workload templates and pods. Replica ownership and policy updates follow the lifecycle below.

### 2. ScaledObject and HPA

For each opted-in child, the scaler reconciles a ScaledObject targeting that child's `/scale` subresource; KEDA manages its HPA. Reuse existing scaler provisioning and behavior defaults rather than generating another autoscaler in KAITO. Manual autoscalers targeting the same child are conflicts, not resources to adopt.

### 3. MRI Status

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

Apply these coverage/error semantics to managed role policies without silently changing standalone [service-average behavior](https://github.com/kaito-project/keda-kaito-scaler/blob/main/pkg/aggregator/service_avg_aggregator.go). KV-cache utilization and latency remain monitoring-only in v1; future trigger support must retain per-Workspace draining.

### Replica-Writer Handoffs

1. Match children by role and owner UID; track an applied policy digest for annotation-only updates and drift. Detect competing autoscalers by target, not name; report `AutoscalerConflict` without adopting or deleting manual resources.
2. **Enter managed mode:** stop MRI enforcement or confirm external-writer release before activating the scaler. New children may bootstrap at the InferenceSet default one; HPA converges to the minimum. Report activation pending until minimum capacity is ready, without making MRI another replica writer.
3. **Update policy:** reconcile in place. Invalid updates must not replace the last accepted configuration; suspend unsafe decisions and report degradation.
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

Install compatible CRDs/admission and the optional scaler before applying the MRI configuration above. Select workload-appropriate bounds and thresholds; begin with observation or scale-up-only operation until the drain integration is available and tested.

Inspect MRI role status and the child resources to distinguish policy rejection, metric loss, pending initialization, writer handoff, and draining from serving readiness:

```bash
kubectl get multiroleinference phi-4-mini -n default -o yaml
kubectl get inferencesets -n default
kubectl get scaledobjects,hpa -n default
```

Change the MRI annotation to update policy; do not edit generated children or HPA-owned replica counts. When disabling management, explicitly select fixed replicas or the external-role marker and wait for writer release.

### Upgrade and Rollback

- **Enable in stages:** install aligned CRDs and mode-aware admission before accepting policies; then enable child-policy/scaler integration and validated metrics. Enable downscale only after drain failure tests pass, and publish the tested component versions.
- **KAITO downgrade:** while compatible KAITO still runs, release managed/external writers and switch roles to explicit, capacity-appropriate fixed counts. Confirm ScaledObject/HPA cleanup or external-writer release **before** MRI enforces counts; verify persisted non-nil counts and remove control annotations before downgrading chart/CRDs/controller. External mode is not a safe legacy downgrade target because Helm can default nil to one.
- **Scaler-only rollback:** retain compatible KAITO/schema/admission, finish managed cleanup, then start an external writer or enforce fixed counts. Do not remove the scaler while its HPA still controls replicas.

## Implementation Checklist

KAITO already creates role-specific InferenceSets with `/scale` and skips replica enforcement for nil role counts. The scaler already supports structured metrics, readiness-gated scale-up, HPA rate limits, standalone annotation updates/disable cleanup, and MRI-owner-aware shared-EPP lookup. The checklist covers the remaining integration work, not reimplementation of these capabilities.

| Phase | Repository | Task | Status |
| --- | --- | --- | --- |
| **1. Configuration** | **kaito** | Align [Helm defaults](https://github.com/kaito-project/kaito/blob/main/charts/kaito/workspace/templates/kaito.sh_multiroleinferences.yaml) and the [base CRD](https://github.com/kaito-project/kaito/blob/main/config/crd/bases/kaito.sh_multiroleinferences.yaml); add mode-aware mutation to the currently [validating-only MRI admission](https://github.com/kaito-project/kaito/blob/main/internal/webhook/workspace/webhooks.go). Helm currently defaults omitted/null role counts to one; the base CRD does not. Add MRI `status.roles[]` and regenerate both CRD manifests; validate/project role policy, filter workload annotations, and record status/handoffs. | TODO |
| **2. Scaling integration** | **keda-kaito-scaler** | Admit opted-in MRI children through controller predicates, extend cleanup for ordered writer release, and require fresh, complete metric coverage. Current averaging skips failed Services, treats partially missing metrics as zero, and clamps negative averages. | TODO |
| | **kaito + keda-kaito-scaler** | Wire and verify role-specific engine endpoints, metric identity, and Workspace-level aggregation. | TODO |
| **3. Safe scale-down** | **kaito**, plus router/engine/connector integration | Add `InferenceSet.status.drain` to both served versions and regenerate both CRD manifests; implement persisted candidate selection, routing exclusion, drain acknowledgment, and deletion rechecks. Keep managed-role downscale disabled until this contract is available. | TODO |
| **4. Validation** | **kaito + keda-kaito-scaler** | Test persisted replica modes through base/Helm schemas, new status round-trips through served API versions, single-writer handoffs, restart cleanup, and no downscale on missing/partial/stale metrics. Exercise drain timeout/restart, scale-up cancellation, and rolling upgrades under active requests/KV transfers. Preserve fixed/standalone behavior; compare client latency/errors and GPU cost with fixed capacity. | TODO |

## References

- [MultiRoleInference for P/D Disaggregated Inference](20260424-multiroleinference-pd-disaggregation.md)
- [InferenceSet Autoscaling Proposal](20250918-introduce_inferenceset_autoscaling.md)
- [Role-Aware Autoscaling Design Note](https://github.com/andyzhangx/demo/blob/fecf817fb2f2776d9409f45964add9b6c13bf484/llm/kaito-llm-d/kaito-role-aware-autoscaling-for-pd.md)
- [keda-kaito-scaler](https://github.com/kaito-project/keda-kaito-scaler)
- [KAITO P/D Deployment Guide](https://github.com/kaito-project/kaito/blob/main/website/docs/prefill-decode-disaggregation.md)
