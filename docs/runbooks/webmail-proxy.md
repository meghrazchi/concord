# Runbook: Webmail JMAP Proxy

**Severity:** P2/P3 · **Alerts:** `ConcordWebmailUpstreamFailing`, `ConcordWebmailRefusedRequests`

`concord-api` serves the JMAP proxy of the webmail at `/jmap/session`, `/jmap/api` and `/jmap/download/...` ([INBOX.md §6](../INBOX.md#6-webmail)). A client signs in with a mailbox address and an app password; the Mail Core verifies it (`AuthenticateMailbox`); the proxy then acts in Stalwart as that mailbox through the master user `CONCORD_WEBMAIL_MASTER_USER` and forwards only requests that name that mailbox's account. The proxy is off unless `CONCORD_WEBMAIL_STALWART_URL` is set.

## Symptoms

- `ConcordWebmailUpstreamFailing`: more than 20% of webmail requests ended `upstream_error` (Stalwart unreachable, refused the master user, or answered something that is not a JMAP session or response) or `core_error` (the core could not verify the sign-in), for 15 minutes.
- `ConcordWebmailRefusedRequests`: `concord_webmail_rejections_total` with `kind` `wrong_account`, `foreign_sender`, `read_only_account` or `own_account_only` keeps growing. Webmail clients never build such requests (the session marks a read-only account and offers no folders, sending or filters on a shared one). `sieve_script` is not in the alert: a person writing a script with `redirect` is refused by design.
- Users report the webmail does not load mail or cannot sign in; `concord_webmail_requests_total{outcome="rate_limited"}` grows for one client.
- Access logs show `webmail upstream failed` with a `cause` (`transport`, `status_<code>`, `unreadable_session`, `unreadable_response`, `no_mail_account`, `blob_size`, `request`).

## Impact

Webmail users cannot read or manage mail; IMAP, POP3, SMTP submission and inbound mail are not affected. Nothing is lost: the mail stays in Stalwart. A message a user already submitted is queued by Stalwart and relayed to the core independently of this proxy ([stalwart-queue.md](./stalwart-queue.md)).

## Immediate mitigation

1. Tell users to use an IMAP client with an app password meanwhile ([INBOX.md §3](../INBOX.md#app-passwords)).
2. `cause=transport` or `status_5xx`: Stalwart is down or overloaded ([stalwart-mx.md](./stalwart-mx.md), [stalwart-store.md](./stalwart-store.md)). Restore it; the proxy needs no restart.
3. `cause=status_401` or `status_403`: Stalwart refuses the master user. Check that the user in `CONCORD_WEBMAIL_MASTER_USER` exists in Stalwart, has the master role, and that `CONCORD_WEBMAIL_MASTER_SECRET` is its current secret (OpenBao `concord/shared/stalwart`, `webmail_master_secret`).
4. `core_error`: the Mail Core is unavailable ([core-degraded.md](./core-degraded.md)). A sign-in the proxy already verified keeps working for up to 30 seconds without the core.
5. A refused-request alert is a client problem, not an outage: do not loosen the proxy to silence it. Find the client (access logs carry the request ID, route and status, never the address) and, when a mailbox's app password is being used to probe other accounts, revoke it ([INBOX.md §3](../INBOX.md#app-passwords)).

## Diagnosis

- `sum by (endpoint, outcome) (rate(concord_webmail_requests_total[10m]))` shows which endpoint fails and how. `unauthenticated` and `rate_limited` are clients; `upstream_error` and `core_error` are ours.
- `sum by (kind) (rate(concord_webmail_rejections_total[10m]))`: `too_many_calls` and `too_large` mean a client above the limits (16 calls, 256 KiB per request; the session advertises them, so a conforming client stays below); `unknown_method` and `unknown_capability` mean a client using contacts, `Identity/set` or an extension the webmail does not offer; `wrong_account` and `foreign_sender` mean a request for another account (including a shared mailbox the core did not grant) or an envelope sender that is not the mailbox; `read_only_account` and `own_account_only` mean a write on a read-only shared mailbox or a folder, send or filter call on a shared one; `sieve_script` means a script refused (a forbidden command such as `redirect`, too large, or too many scripts) and is normal user feedback.
- Compare with the Stalwart JMAP and master user logins in Stalwart's logs: every proxy request logs in as `<mailbox>%<master user>`.
- `no_mail_account`: the mailbox exists in the core but not yet in Stalwart (status `provisioning`, [inbox-reconcile.md](./inbox-reconcile.md)).

## Fix

| Finding | Action |
| :--- | :--- |
| Stalwart down or the JMAP listener unreachable | Restore Stalwart; check the NetworkPolicy lists `concord-api` under `networkPolicy.jmapClients` |
| Master user missing or secret rotated | Create or fix the user in Stalwart, update OpenBao, bump `secretsRevision` in `concord-api.values.yaml` |
| Mailbox has no account yet | Wait for the reconciler, or fix its failure ([inbox-reconcile.md](./inbox-reconcile.md)) |
| `blob_size` | An attachment above `MaxDownloadBytes` (64 MiB) or without a length: download it over IMAP |
| One client rate limited | Expected for a runaway client; 20 requests a second per mailbox and 30 password checks per client address (then 0.5 a second) |
| Probing with a real app password | Revoke that app password; review the audit log for the mailbox |

Rotating the master secret: create the new secret in Stalwart next to the old master user's, switch OpenBao, bump `secretsRevision`, then remove the old one. The proxy has its own master user, separate from `concord-inbox`'s, so each can be rotated and revoked alone.

## Verification

- `concord_webmail_requests_total{outcome="ok"}` grows and `upstream_error` and `core_error` stop.
- `GET /jmap/session` with a test mailbox's app password returns a session whose `apiUrl` is the public API host and whose only account is that mailbox's.
- A request naming another account is answered `403 UNAUTHORIZED_SCOPE` and counted under `wrong_account`.
- The alerts resolve.
