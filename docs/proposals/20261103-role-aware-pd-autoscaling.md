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
| MRI controller | Validate role policy and continuously project it to child InferenceSet annotations. |
| `keda-kaito-scaler` | Read child annotations and reconcile one ScaledObject per opted-in role. |
| KEDA / HPA | Configure autoscaling and write the child InferenceSet's `/scale`. |
| InferenceSet controller | Create/remove Workspaces and coordinate safe scale-down with the serving layer. |
| Router / Endpoint Picker | Route requests and stop new assignments to a draining Workspace; never write replica counts. |

**Only one component may write a role's replicas.** Fixed roles remain MRI-controlled; autoscaled roles omit `replicas` and give control to the HPA. Existing externally managed roles retain explicit external intent (`scaledobject.kaito.sh/external-roles`), rather than treating a missing policy as permission for another writer. Changing ownership requires the old writer to release control first.

Both configuration options below lead to this same architecture. Select **one** as the supported input; do not combine them or rely on precedence rules.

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

### Common Output

Both options produce the same workload configuration and effective scaling policy:

| Child InferenceSet / ScaledObject target | Workspace bounds | Gauge | Up / down thresholds |
| --- | --- | --- | --- |
| `phi-4-mini-prefill` | 1–8 | `vllm:num_requests_waiting` | 8 / 1 |
| `phi-4-mini-decode` | 2–16 | `vllm:num_requests_running` | 24 / 4 |

MRI normalizes either input into existing `scaledobject.kaito.sh/*` keys on **child InferenceSet metadata only**, not Workspace/pod annotations. The scaler consumes that common format; it does not parse MRI policy. Option #1 converts the role map into each child's own opt-in, bounds and serialized metrics; it never copies the raw map or broadcasts the parent gate.

## Key Behaviors

### Policy Updates and Ownership

Policy changes must propagate continuously, not only when children are created. For example, changing prefill's maximum from 8 to 12 updates its child annotation, ScaledObject and HPA without affecting decode or resetting replicas.

Watch metadata-only changes as well as spec changes. Reconcile owned resources in place, remove stale managed settings, preserve unrelated metadata, and report pending/degraded status when the latest policy has not converged. Do not adopt or delete manually managed autoscalers. Disabling autoscaling requires an explicit fixed/external ownership handoff and cleanup of the owned ScaledObject/HPA before the replacement writer starts.

### Scaling Signals and Safety

- **Metrics:** read each role's actual engine endpoint and aggregate per Workspace, not per worker/GPU. Require fresh, complete coverage; missing or invalid data is not zero load and must not trigger scale-down. Native engine gauges do not include router-only backlog.
- **Decisions:** scale up above the upper threshold once existing desired capacity is ready; request stabilized scale-down below the lower threshold; otherwise hold. Respect positive bounds and scaler rate limits.
- **Safe removal:** before deleting a selected Workspace, stop new assignments and confirm its accepted requests, active generation and KV transfers have completed. The InferenceSet controller coordinates this with the router/engine. Missing acknowledgment or a drain timeout keeps the Workspace running; a changed replica target must be rechecked before deletion. Cooldowns, PDBs and termination grace alone are insufficient. Enable downscale only after this integration is tested; observation or scale-up-only operation can come first.

## API and Compatibility Requirements

- Validate the complete policy before projection: known unique roles, consistent opt-in, no competing replica writer, `1 <= min-replicas <= max-replicas`, and one gauge with finite `0 <= downthreshold < upthreshold`. Invalid updates must not partially apply or implicitly disable autoscaling. Reuse scaler validation/defaults instead of introducing a second tuning model.
- Align base and Helm CRDs with **mode-aware mutating admission**: managed/external roles must keep omitted replicas nil after API-server persistence; new fixed roles retain the legacy default one. Remove the unconditional role default and preserve existing ownership during migration. Option #1 needs this shared defaulting work too.
- Expose per-role ownership, policy convergence, scaling readiness and blocked-drain state through status. Detailed status fields and drain protocol belong in the implementation design, not this proposal's core API decision.
- Keep standalone InferenceSet behavior, existing fixed MRI behavior and the child `/scale` interface compatible. No new resource kind or MRI `/scale` is needed.
- Before a KAITO downgrade, release autoscaler/external ownership and persist explicit fixed counts while the compatible controller is still running. External mode is not a safe legacy downgrade target because old schema defaults can turn nil into one. A scaler-only rollback must also release its HPA before another writer takes over.

## Implementation To-do — Option #1 Only

Implement the top-level `scaledobject.kaito.sh/auto-provision` and `scaledobject.kaito.sh/roles` input. This checklist does **not** add Option #2's `spec.roles[].annotations` field.

- [ ] **KAITO admission webhooks:** parse and validate the role-policy map; reject invalid policies and competing replica writers. Apply mode-aware defaults so persisted managed/external replicas remain nil and fixed roles retain their existing defaults.
- [ ] **KAITO API/CRDs and Helm chart:** align replica defaulting and webhook installation across base and Helm deployments; add the status support needed for policy convergence and draining. Update generated schemas/deepcopy code without adding a role annotations field or changing `/scale`.
- [ ] **KAITO MRI controller:** watch top-level annotation changes, normalize each role's policy into its child InferenceSet metadata, reconcile updates/removals, and report role status. Preserve unrelated metadata and coordinate single-writer ownership handoffs.
- [ ] **`keda-kaito-scaler` controller:** enable opted-in MRI children, reconcile their ScaledObjects in place, and clean up owned autoscaling resources on disablement. Preserve standalone InferenceSet behavior and reject conflicting manual autoscalers.
- [ ] **`keda-kaito-scaler` metrics path:** discover role-specific engine endpoints, aggregate by Workspace, and enforce fresh/complete coverage and capacity-readiness checks before scaling decisions.
- [ ] **KAITO InferenceSet controller:** drain a selected Workspace before deletion, retain progress across reconciliation/restarts, and recheck the desired replica count before completing removal.
- [ ] **Serving integration — router/EPP and engine/KV-transfer layer:** stop new assignments to the selected Workspace and expose confirmation that accepted requests and KV transfers have completed. Keep downscale disabled until this integration is validated.
- [ ] **Tests across KAITO and the scaler:** cover Option #1 normalization, persisted defaults with base/Helm installs, role-isolated policy updates, ownership handoffs, missing metrics, restart recovery, safe draining and rollback.
- [ ] **Deployment and user documentation:** document compatible component versions, Option #1 configuration, rollout order and safe downgrade; verify fixed MRI and standalone InferenceSet compatibility.

Reuse KEDA's existing ScaledObject/HPA integration; this design does not require a new KEDA API or upstream KEDA controller changes.

## References

- [MultiRoleInference P/D proposal](20260424-multiroleinference-pd-disaggregation.md)
- [InferenceSet autoscaling proposal](20250918-introduce_inferenceset_autoscaling.md)
- [keda-kaito-scaler configuration](https://github.com/kaito-project/keda-kaito-scaler#multi-metric-example)
- [KAITO P/D deployment guide](https://github.com/kaito-project/kaito/blob/main/website/docs/prefill-decode-disaggregation.md)
