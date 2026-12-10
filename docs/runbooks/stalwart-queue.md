# Runbook: Stalwart Queue and Relay to concord-smtp

**Severity:** P2/P3 · **Alerts:** `StalwartQueueBacklog`, `StalwartRelayDeliveryFailing`

Stalwart delivers nothing to the internet. Mail for a local mailbox is stored; every other message, which means the mail a mailbox user sends from webmail or an IMAP client, is relayed to `concord-smtp` on port 2525 (implicit TLS 1.3 with a client certificate, [SMTP.md §9](../SMTP.md#9-mailbox-relay-port-2525)), where the Mail Core applies the usual policy. In the pod, a `relay-tls-proxy` container presents the client certificate: Stalwart connects to it on the node's loopback in plain SMTP and it speaks mTLS to `concord-smtp-relay`.

## Symptoms

- Users report that mail they sent stays in Outbox or never arrives.
- `stalwart_queue_messages` above 1,000 for 30 minutes.
- `stalwart_delivery_implicit_tls_error_total`, `_greeting_failed_total` or `_ehlo_rejected_total` increasing; `concord_smtp_relay_connections_total{outcome!="accepted"}` increasing on the other side.

## Impact

Sent mail is delayed, not lost: Stalwart keeps it queued and retries with backoff, and gives up (a bounce to the sender) only after its queue expiry. Received mail is not affected.

## Immediate mitigation

1. Look at the other end first: `ConcordSMTPRelayClientsRefused` or `ConcordSMTPRelayMessagesFailing` firing means the relay is refusing Stalwart or the core is rejecting the messages → [smtp-submission.md](./smtp-submission.md).
2. TLS errors with the relay healthy: the client certificate. `kubectl -n concord-mail get certificate stalwart-relay-client-tls` must be Ready; if it is not, fix issuance ([cert-expiry.md](./cert-expiry.md)). A renewed certificate reaches the proxy container only when the pod restarts: replace the pods one node at a time (`concordctl ops roll`).
3. `identity_not_allowed` on the relay: the SPIFFE ID in the certificate is not on the relay's allow-list. Both sides take it from `mail.trustDomain` in `deploy/gitops/apps/values.yaml`; a changed value must reach `concord-smtp` and Stalwart in the same sync.
4. Queue growing with the relay healthy: the core is deferring (a `4xx` such as `452 4.7.1` for a suspended organization, or quotas). Look at the reply codes in Stalwart's queue; they are the same as [SMTP.md §4](../SMTP.md#4-reply-codes).

## Diagnosis

- Stalwart's queue through its management API (reachable from the reconciler's peers only): messages by status and last error.
- `kubectl -n concord-mail logs stalwart-<n> -c relay-tls-proxy`: handshake errors (certificate, CA, name).
- The `concord-smtp` relay Service and NetworkPolicy (`relay.allowedFrom` must list the mail nodes' subnet).
- DNS from the mail node: the proxy resolves `concord-smtp-relay.concord.svc` through cluster DNS (`ClusterFirstWithHostNet`).

## Fix

- Restore the relay, its certificate or the allow-list; Stalwart's retries deliver the queue.
- Messages that must not be sent (a compromised mailbox): suspend the mailbox in the core; the reconciler disables its login, and the relay refuses its sender.

## Verification

- `stalwart_queue_messages` falling to near zero.
- `concord_smtp_relay_messages_total{outcome="accepted"}` increasing; a test message from a mailbox reaches its recipient.
