# Runbook: Workload Identity Refusals at the Mail Core

**Severity:** P2 · **Alerts:** `ConcordWorkloadCallRefused`, `ConcordWorkloadKeysUnavailable`

Every call to the Mail Core carries the caller's projected Kubernetes service account token (audience `concord-core`) in `Concord-Workload-Token`. The core verifies it offline against the cluster's signing keys, maps it to `spiffe://<trust domain>/ns/<namespace>/sa/<service account>` and allows the call only for the workloads its procedure lists in `internal/core/workloadid/allowlist.go` ([ADR-022 addendum](../adr/ADR-022-zero-trust-runtime-security.md), [THREAT_MODEL.md](../THREAT_MODEL.md) T15 and T26). Tenant credentials and service tokens are checked after this and are unaffected.

The metric is `concord_workload_refusals_total{procedure, caller, reason}`. `caller` is the workload name, `other` for a valid token of a service account the allow-list does not know, or `unknown` when there is no valid token. `reason` is `missing_token`, `invalid_token`, `not_allowed` or `keys_unavailable`. The core logs `workload not allowed to call procedure` with the SPIFFE ID and the procedure, and never the token.

## Symptoms

- `ConcordWorkloadCallRefused`: refusals of one procedure from one caller for five minutes.
- Callers see `UNAUTHENTICATED` (no or invalid token), `PERMISSION_DENIED` with reason `UNAUTHORIZED_SCOPE` (not on the allow-list) or `UNAVAILABLE` (signing keys unreadable). Adapters surface these as 5xx or failed deliveries.
- `ConcordWorkloadKeysUnavailable`: `reason="keys_unavailable"` refusals.
- Right after a deploy: an adapter that cannot reach the core at all.

## Impact

Calls from the refused workload to the refused procedure fail. A refusal of `DeliveryService` or `DeliveryEventService` from `concord-worker` stops deliveries (they stay queued and retry, see [delivery-queue.md](./delivery-queue.md)). A refusal from an unknown caller or of a procedure the caller never calls is a possible intrusion: nothing was served to it.

## Immediate mitigation

1. If a deploy caused it and callers are failing, roll the adapter or the core back ([deploy-rollback.md](./deploy-rollback.md)). An adapter and the core ship the allow-list in the same repository, so the previous pair agrees.
2. If the caller is unknown or the procedure is one it never calls, treat it as an intrusion attempt: find the pod (below) and follow [key-compromise.md](./key-compromise.md) for any credential it could have read. The refusal itself protected the call.
3. Never switch the core to `CONCORD_WORKLOAD_IDENTITY=off` to stop an alert: production refuses it, and it disables the check for every caller.

## Diagnosis

1. Read `caller`, `procedure` and `reason` from the alert.
2. `reason="missing_token"`: the caller sends no `Concord-Workload-Token`. Is `CONCORD_WORKLOAD_TOKEN_FILE` set in the caller's pod and the `workload-token` projected volume mounted (`kubectl -n concord describe pod`)? Chart value `workloadToken.enabled`.
3. `reason="invalid_token"`: the token is expired, for another audience (must be `concord-core`) or issuer, or signed by an unknown key. Compare `CONCORD_WORKLOAD_ISSUER` of the core with the cluster's `kube-apiserver --service-account-issuer`. A token read long after rotation points at a caller that stopped re-reading its file.
4. `reason="not_allowed"`: the log line names the SPIFFE ID. Is it a known adapter calling a new RPC (add the workload to `allowList`, which `TestEveryProcedureIsListed` enforces for new RPCs)? A different namespace than `CONCORD_WORKLOAD_NAMESPACE`? Or an unexpected service account (intrusion)?
5. `reason="keys_unavailable"`: can the core pod reach the API server (`NetworkPolicy` egress to the nodes subnet on 6443)? Do `/var/run/secrets/concord/kube-api/token` and `ca.crt` exist in the core pod? Can its service account read `/.well-known/openid-configuration` and the `jwks_uri` path (the default `system:service-account-issuer-discovery` binding covers authenticated service accounts)? Keys already cached keep working, so only calls with a new signing key fail.

## Fix

| Finding | Action |
| :--- | :--- |
| Token not mounted or path wrong | Fix the chart values (`workloadToken`, `CONCORD_WORKLOAD_TOKEN_FILE`) through Git and roll the adapter |
| Issuer mismatch | Set `CONCORD_WORKLOAD_ISSUER` of the core to the cluster's issuer and roll the core |
| New RPC or new caller not on the allow-list | Add the workload to the procedure in `internal/core/workloadid/allowlist.go`, add the service account to the core chart's `authorizationPolicy.allowedServiceAccounts`, release |
| API server unreachable from the core | Fix the egress rule or the control plane; see [service-down.md](./service-down.md) |
| `concordctl` from a workstation is refused (`missing_token`, or `kubectl create token` answers `forbidden`) | The operator must hold a token of `concord-operator` (`kubectl -n concord create token concord-operator --audience concord-core --duration 10m`) and be in the staff group. The chart renders the right as the Role and RoleBinding `concord-operator-token-minter` (`deploy/charts/concord-core/templates/operator-access.yaml`); set `operatorAccess.staffGroup` in `deploy/gitops/envs/<env>/concord-core.values.yaml` to the group your identity provider sends in the `groups` claim, through Git. Never grant `create` on `serviceaccounts/token` more widely or with a ClusterRole |
| Unexpected service account | Intrusion: isolate the pod, rotate what it could read, then review who may create pods in the `concord` namespace |

## Verification

- `concord_workload_refusals_total` stops rising for the procedure and caller.
- The caller's calls succeed (its error rate returns to normal on the SLO dashboards).
- For a new allow-list entry, the allow-list tests pass in CI and the Istio `AuthorizationPolicy` of the core lists the same service accounts.
