# Runbook: Mail Search Slow or Failing

**Severity:** P2/P3 · **Alerts:** `ConcordSearchSlow`, `ConcordSearchFailing`, `ConcordSearchIndexingFailing`, `ConcordSearchIndexBacklog`, `ConcordInboxSearchDocumentsDropped`, `ConcordInboxSearchEraseFailing`

How search works: [INBOX.md §7](../INBOX.md#7-search) and [ADR-006](../adr/ADR-006-fulltext-search-meilisearch-and-ast-filters.md). Queries are parsed in Go (`internal/search/query`), run in Meilisearch with a per-search tenant token, and fed by the micro-batching indexer (`internal/search/indexer`).

## Symptoms

- `ConcordSearchSlow`: `concord_search_query_duration_seconds` p99 above 45 ms (the Phase 4 objective).
- `ConcordSearchFailing`: searches end `unavailable` (Meilisearch unreachable, 5xx, 429, timeout), `rejected` (401/403: a key revoked, rotated or missing an action) or `error`.
- `ConcordSearchIndexingFailing`: `concord_search_index_flushes_total{outcome="failed"}` grows for `upsert` or `delete`.
- `ConcordSearchIndexBacklog`: `concord_search_index_queue_depth` stays near the queue size; the hook's own queue (`CONCORD_INBOX_INDEX_QUEUE_SIZE`) fills behind it.
- `ConcordInboxSearchDocumentsDropped`: `concord_inbox_search_documents_total{outcome="dropped"}` grows: the hook's indexing queue was full and delivered messages were left out of the index. `outcome="failed"` counts messages the backend refused or could not take through every retry.
- `ConcordInboxSearchEraseFailing`: `concord_inbox_search_erases_total{outcome="failed"}` keeps growing for 30 minutes: the reconciler cannot erase the documents of a deleted mailbox from the index. This is a retention and erasure failure ([COMPLIANCE.md](../COMPLIANCE.md)), not a search-quality one.

## Impact

Webmail, API and MCP search are slow or return errors. New mail is not searchable (indexing failures) or searchable late (backlog). Mail delivery, IMAP and JMAP are not affected: IMAP `SEARCH` is answered by Stalwart. No tenant data is exposed by any of these failures: the tenant token confines every search whatever happens to the query path.

## Immediate mitigation

1. Check the Meilisearch pods (readiness, restarts, memory, disk). A full disk stops indexing first.
2. A deploy of Meilisearch, of the index settings (`EnsureSettings` after a change of filterable attributes reindexes everything) or of the keys in the last hour: roll it back through Git.
3. For `rejected`: confirm the index key and the search key named by `CONCORD_SEARCH_SEARCH_KEY_UID` still exist and carry their actions (index key: `documents.*`, `indexes.create`, `indexes.get`, `settings.*`, `tasks.get`; search key: `search`), limited to the index.
4. For a backlog or dropped documents: scale the hook (`concord-inbox`) out; the queues are per replica and writes are idempotent. Messages dropped or failed meanwhile stay delivered but are not searchable through the API until they are indexed again (`concord-inbox reindex`, see [Rebuild the index](#rebuild-the-index)); IMAP `SEARCH` still finds them.

## Diagnosis

1. Split `concord_search_query_duration_seconds_count` by `outcome` to tell overload (`unavailable`) from configuration (`rejected`).
2. Meilisearch `GET /tasks?statuses=failed` (with the index key) shows why batches fail; `invalid_document_*` points at a document the indexer could not normalise.
3. `GET /tasks?statuses=enqueued,processing`: a long queue means a settings change or a large reindex is running.
4. Latency only for queries with free text inside `OR`: each alternative is a federated query (at most 8, `query.MaxBranches`).
5. Compare `concord_search_index_flush_duration_seconds` with `CONCORD_SEARCH_TASK_TIMEOUT`: tasks that outlast it are reported as `unavailable` and retried.

## Fix

| Finding | Action |
| :--- | :--- |
| Meilisearch out of memory or disk | Raise its resources or volume through Git; rebuild the index if it is corrupt (`concord-inbox reindex`, see [Rebuild the index](#rebuild-the-index)) |
| A key revoked or rotated | Provision the key again and update the secret; restart the service |
| Settings change reindexing | Wait for the task, or roll back the change |
| A tenant's documents keep failing | Fix normalisation in `internal/search` (a cap or a field rule) with a test and a fuzz seed |
| Sustained overload | Scale Meilisearch vertically (one primary index); lower `CONCORD_SEARCH_BATCH_LATENCY` contention by raising `CONCORD_SEARCH_BATCH_SIZE` |

## Erase failing

How it works: when a mailbox disappears from the core's desired state (the mailbox is deleted, or its organization lost its domains), the reconciler erases the mailbox's documents from the index with a delete-by-filter on `org_id` and `mailbox_id`, and only then deletes the account from Stalwart. Before the erase the account becomes an inert tombstone (login disabled, secrets and addresses removed, description marked `pending-erase`), so a deleted mailbox cannot be logged into or receive mail even while the index is down. The tombstone is the record that an erase is owed: while an erase fails, it stays, the pass reports a partial failure and the erase is retried with a growing delay (15 s up to 15 min). Nothing needs to be re-triggered. Erasing a mailbox that has no documents, or an index that does not exist, succeeds.

1. `concord_inbox_reconcile_errors_total{op="delete"}` and the reconciler's log (`error_class`) say why; `concord_search_writes_total{op="erase_mailbox",outcome}` splits the backend's side (`unavailable`: Meilisearch down or slow; `rejected`: the index key lacks `documents.delete` or the `mailbox_id` and `org_id` filterable attributes are not applied, which the hook's start applies).
2. Fix the cause as for indexing above (Meilisearch health, the index key). The next pass erases and deletes the accounts; the alert clears when `concord_inbox_search_erases_total{outcome="failed"}` stops growing.
3. `outcome="unscoped"` counts accounts deleted without an erase because they carry no organization (stored before accounts recorded it, and deleted before the first pass of this version stamped them). Erase those by hand: `/ko-app/inbox search-erase --org <org> --mailbox <mailbox>`.
4. To erase a whole organization at once (an organization erasure request): `/ko-app/inbox search-erase --org <org>`. It retries a few times and exits non-zero if the index stays down; run it again. With `CONCORD_SEARCH_DRIVER=none` it succeeds without doing anything.

## Rebuild the index

Reindex rebuilds the documents of one mailbox or one organization from the mail Stalwart stores: after dropped or failed documents, a lost or recreated index, or when search was turned on after mail arrived. It is the `reindex` command of the `concord-inbox` binary (in the image: `/ko-app/inbox reindex ...`), run with the service's environment, so it holds the index key, the inbox token and Stalwart's address, which `concordctl` does not have. Run it as a one-off Job from the reconciler's image and environment (`concord-inbox-reconciler`), with the two master-user variables added to the Job only:

```sh
/ko-app/inbox reindex --org org_123 --rate 100
```

Prerequisites: search on (`CONCORD_SEARCH_DRIVER` is not `none`; otherwise the command refuses with a clear message and exits 3), and Stalwart's master user configured, with `CONCORD_STALWART_MASTER_USER` and `CONCORD_STALWART_MASTER_SECRET` in the Job's environment (the services never read them). It reads each mailbox over JMAP, logging in as `<address>%<master user>`. This reader is tested against the JMAP specification with a fake server; confirm it against your Stalwart with one small mailbox (`--mailbox`) before an organization-wide run.

| Flag | Meaning |
| :--- | :--- |
| `--org` | The organization to rebuild (required). Mailboxes of other organizations are never read or written. |
| `--mailbox` | Only this mailbox of the organization. |
| `--rate` | Most messages read per second (default 200); lower it to keep Stalwart and Meilisearch quiet. |
| `--batch` | Messages read and written at once (default 100). |
| `--replace` | Erase each mailbox's documents before rebuilding it. |
| `--after` | Resume: skip the mailboxes up to and including this ID. |

Safe to repeat and to run during live indexing: documents are keyed by the message (its `Message-ID`, or a digest that ignores the headers Stalwart and the transport add), so the document the hook wrote and the one reindex writes for the same message are the same document and a repeated run adds nothing; only mail received before the run started is read, so newer mail stays with the hook; mailboxes are visited in ID order. The run prints each failure class and ends with the last mailbox done. If it is interrupted, run it again with `--after <that mailbox>` (or simply again: nothing is duplicated). A mailbox that fails is listed; retry it with `--mailbox`. `--replace` is not needed to avoid duplicates; use it when the index may hold documents that Stalwart no longer has (messages refused after the hook, deleted mail). Two different messages with the same `Message-ID` in one mailbox are one document. With `--replace` a mailbox is empty until its turn ends.

## Verification

- Search p99 back under 45 ms and failed outcomes near zero for 15 minutes.
- `concord_search_index_flushes_total{outcome="failed"}` flat and `concord_search_index_queue_depth` back near zero.
- A message delivered now is found by a search within a few seconds.
- `concord_inbox_search_erases_total{outcome="failed"}` flat and no deleted mailbox's account is kept on Stalwart for longer than the erase takes.
