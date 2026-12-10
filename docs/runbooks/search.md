# Runbook: Mail Search Slow or Failing

**Severity:** P2/P3 · **Alerts:** `ConcordSearchSlow`, `ConcordSearchFailing`, `ConcordSearchIndexingFailing`, `ConcordSearchIndexBacklog`, `ConcordInboxSearchDocumentsDropped`

How search works: [INBOX.md §7](../INBOX.md#7-search) and [ADR-006](../adr/ADR-006-fulltext-search-meilisearch-and-ast-filters.md). Queries are parsed in Go (`internal/search/query`), run in Meilisearch with a per-search tenant token, and fed by the micro-batching indexer (`internal/search/indexer`).

## Symptoms

- `ConcordSearchSlow`: `concord_search_query_duration_seconds` p99 above 45 ms (the Phase 4 objective).
- `ConcordSearchFailing`: searches end `unavailable` (Meilisearch unreachable, 5xx, 429, timeout), `rejected` (401/403: a key revoked, rotated or missing an action) or `error`.
- `ConcordSearchIndexingFailing`: `concord_search_index_flushes_total{outcome="failed"}` grows for `upsert` or `delete`.
- `ConcordSearchIndexBacklog`: `concord_search_index_queue_depth` stays near the queue size; the hook's own queue (`CONCORD_INBOX_INDEX_QUEUE_SIZE`) fills behind it.
- `ConcordInboxSearchDocumentsDropped`: `concord_inbox_search_documents_total{outcome="dropped"}` grows: the hook's indexing queue was full and delivered messages were left out of the index. `outcome="failed"` counts messages the backend refused or could not take through every retry.

## Impact

Webmail, API and MCP search are slow or return errors. New mail is not searchable (indexing failures) or searchable late (backlog). Mail delivery, IMAP and JMAP are not affected: IMAP `SEARCH` is answered by Stalwart. No tenant data is exposed by any of these failures: the tenant token confines every search whatever happens to the query path.

## Immediate mitigation

1. Check the Meilisearch pods (readiness, restarts, memory, disk). A full disk stops indexing first.
2. A deploy of Meilisearch, of the index settings (`EnsureSettings` after a change of filterable attributes reindexes everything) or of the keys in the last hour: roll it back through Git.
3. For `rejected`: confirm the index key and the search key named by `CONCORD_SEARCH_SEARCH_KEY_UID` still exist and carry their actions (index key: `documents.*`, `indexes.create`, `indexes.get`, `settings.*`, `tasks.get`; search key: `search`), limited to the index.
4. For a backlog or dropped documents: scale the hook (`concord-inbox`) out; the queues are per replica and writes are idempotent. Messages dropped or failed meanwhile stay delivered but are not searchable through the API until they are indexed again (`concordctl search reindex`, not built yet); IMAP `SEARCH` still finds them.

## Diagnosis

1. Split `concord_search_query_duration_seconds_count` by `outcome` to tell overload (`unavailable`) from configuration (`rejected`).
2. Meilisearch `GET /tasks?statuses=failed` (with the index key) shows why batches fail; `invalid_document_*` points at a document the indexer could not normalise.
3. `GET /tasks?statuses=enqueued,processing`: a long queue means a settings change or a large reindex is running.
4. Latency only for queries with free text inside `OR`: each alternative is a federated query (at most 8, `query.MaxBranches`).
5. Compare `concord_search_index_flush_duration_seconds` with `CONCORD_SEARCH_TASK_TIMEOUT`: tasks that outlast it are reported as `unavailable` and retried.

## Fix

| Finding | Action |
| :--- | :--- |
| Meilisearch out of memory or disk | Raise its resources or volume through Git; rebuild the index if it is corrupt (`concordctl search reindex`) |
| A key revoked or rotated | Provision the key again and update the secret; restart the service |
| Settings change reindexing | Wait for the task, or roll back the change |
| A tenant's documents keep failing | Fix normalisation in `internal/search` (a cap or a field rule) with a test and a fuzz seed |
| Sustained overload | Scale Meilisearch vertically (one primary index); lower `CONCORD_SEARCH_BATCH_LATENCY` contention by raising `CONCORD_SEARCH_BATCH_SIZE` |

## Verification

- Search p99 back under 45 ms and failed outcomes near zero for 15 minutes.
- `concord_search_index_flushes_total{outcome="failed"}` flat and `concord_search_index_queue_depth` back near zero.
- A message delivered now is found by a search within a few seconds.
