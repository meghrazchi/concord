# Runbook: Concord Service Down or Missing Replicas

**Severity:** P1 (every instance down, or no target) / P2 (redundancy lost) · **Alerts:** `ConcordServiceDown`, `ConcordServiceTargetsMissing`, `ConcordInstanceDown`, `ConcordDeploymentReplicasUnavailable`, `ConcordPodRestarting`

## Symptoms

- `up{job="concord-<service>"} == 0` for every instance, or no scrape target at all.
- A Deployment has fewer available replicas than desired, or a pod restarts repeatedly.
- Synthetic probes and SLO burn alerts for the same service usually fire together.

## Impact

Depends on the service: `concord-core` down stops every send path; `concord-api`, `concord-smtp` or `concord-mcp` down stops that entry point; `concord-worker` down stops delivery from the queue (mail waits in JetStream, nothing is lost). One instance down only reduces redundancy.

## Immediate mitigation

1. A deploy in progress or just finished: abort the canary or revert the digest PR ([deploy-rollback.md](./deploy-rollback.md)).
2. Pods crash-looping: read the last log lines (`kubectl logs --previous`); a configuration error at startup is fixed by reverting the values change in Git.
3. Pods pending: node capacity or a zone outage; check the node pool.
4. No scrape target but pods healthy: the PodMonitor or NetworkPolicy changed (`deploy/observability/scrape`).

## Diagnosis

1. `kubectl get pods -l app.kubernetes.io/name=<service>` and the events of failing pods.
2. `/readyz` on the admin port tells which dependency the pod waits for (database, NATS, Valkey).
3. Memory: OOM kills show in `kube_pod_container_status_last_terminated_reason`; compare with `GOMEMLIMIT` and the limits.

## Fix

| Finding | Action |
| :--- | :--- |
| Bad release | Roll back, fix forward |
| Dependency not ready | Follow the dependency's runbook |
| Capacity | Scale the node pool or the service through Git |
| Scrape configuration | Fix the PodMonitor or the policy through Git |

## Verification

- `up` is 1 for every instance, available replicas equal desired, restarts stop.
- The service's synthetic probe and SLO alerts resolve.
