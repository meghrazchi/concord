# SMTP Submission Guide

> Decision: [ADR-015](./adr/ADR-015-transactional-smtp-submission-service.md) · Related: [API.md](./API.md) · [DELIVERABILITY.md](./DELIVERABILITY.md)

`concord-smtp` accepts mail from applications and devices that speak SMTP and streams each message to the Mail Core, where it passes the same policy gates as an API send. It is a submission service (RFC 6409), not an open relay and not the MX.

## 1. Connection settings

| Setting | Value |
| :--- | :--- |
| Host | `smtp.concord.example` |
| Port | **465** (implicit TLS, preferred) or **587** (STARTTLS required) |
| Username | The key prefix, for example `concord_smtp_8f92a1` (or the full mailbox address for mailbox users) |
| Password | The key secret (or the mailbox app password) |
| Auth mechanism | `PLAIN` (also `LOGIN` for old clients). Never offered before TLS |
| TLS | 1.2 minimum, 1.3 preferred |

Port 25 is not offered for submission. Port 2525 exists only inside the cluster for Stalwart's outbound relay (mTLS, [§9](#9-mailbox-relay-port-2525)).

```bash
swaks --server smtp.concord.example --port 465 --tlsc \
  --auth-user concord_smtp_8f92a1 --auth-password "$CONCORD_SMTP_SECRET" \
  --from billing@acme.com --to ana@example.org \
  --header "Subject: Receipt 1042" --header "X-Concord-Tags: receipt"
```

## 2. What the server does with a message

1. Authenticates the key through the core (each core replica caches a success for 30 s; a revocation is pushed to every replica over NATS, and a replica that lost its subscription serves a cached key for 5 s at most).
2. Checks that `MAIL FROM` **and** the `From:` header are on a verified domain of the key's organization (and match `allowed_from` if set).
3. Streams `DATA` to the core without buffering the whole message in memory. Bare `LF` or `CR` line endings are rejected (SMTP smuggling defence).
4. The core removes caller-supplied `DKIM-Signature`, `Received`, `Return-Path`, and `Authentication-Results` headers, adds `Message-ID` and `Date` if missing, scans attachments, applies the policy gates, and queues the message.
5. The `250` reply carries the message ID: `250 2.0.0 queued as msg_01JE…`.

## 3. Control headers

| Header | Meaning | Default |
| :--- | :--- | :--- |
| `X-Concord-Stream` | `transactional` or `marketing` (the key must allow it) | The key's stream scope |
| `X-Concord-Template` + `X-Concord-Variables` (JSON) | Render a stored template instead of the supplied body | — |
| `X-Concord-Tags` | Comma-separated tags for analytics and webhooks | — |
| `X-Concord-Idempotency-Key` | Same semantics as the API header | The `Message-ID`, if supplied |
| `X-Concord-Track` | `none`, `opens`, `clicks`, `all` | Domain setting |

Control headers are removed before delivery.

## 4. Reply codes

| Reply | Reason code | What to do |
| :--- | :--- | :--- |
| `535 5.7.8` | Bad credentials (lockout after repeated failures) | Fix credentials |
| `530 5.7.0` | AUTH attempted before TLS | Enable TLS |
| `550 5.7.1` | `DOMAIN_NOT_VERIFIED`, `DOMAIN_NOT_ALIGNED`, `SUPPRESSED` (per recipient), `CONTENT_REJECTED`, `COMPLIANCE_MISSING`, `SPAM_SCORE_TOO_HIGH` | Do not retry unchanged |
| `550 5.1.3` | `INVALID_RECIPIENT` | Fix the address |
| `552 5.3.4` | `MESSAGE_TOO_LARGE` | Reduce size |
| `554 5.7.1` | `MALWARE_DETECTED` | Do not retry |
| `550 5.6.11` | Bare line endings in `DATA` | Fix the client library |
| `451 4.7.1` | `RATE_LIMITED`, `QUOTA_EXCEEDED`, `SENDING_PAUSED` | Retry later |
| `451 4.3.0` | Temporary internal failure (for example, scanner unavailable) | Retry with backoff |
| `421 4.3.2` | Server shutting down (deploy) | Reconnect; another instance answers |

Your client must queue and retry on `4xx`. Most libraries and MTAs do.

## 5. Limits

| Limit | Default |
| :--- | :--- |
| Message size | 25 MB (per-organization setting) |
| Recipients per message | 50 |
| Messages per connection | 100, then reconnect |
| Concurrent connections per key | 20 |
| Idle timeout | 60 s (5 min during `DATA`) |
| Failed AUTH before lockout | 5 per key and source IP in 15 min |

"Source IP" is the client's address, also behind the load balancer (§8).

## 6. Mailbox users (IMAP clients and webmail)

A mailbox user's mail client submits to the same host and ports with the mailbox address and an app password. Webmail sends through Stalwart (JMAP `EmailSubmission` by way of the [JMAP proxy](./INBOX.md#the-jmap-proxy)), which relays to `concord-smtp:2525` ([§9](#9-mailbox-relay-port-2525)). Both paths run the same policy; the `From:` address must be the mailbox or an alias the user may send as.

App passwords are created with `POST /v1/domains/{id}/mailboxes/{mailbox_id}/app-passwords` ([INBOX.md §3](./INBOX.md#app-passwords)). `concord-smtp` recognizes the login by the `@` in the AUTH user name, checks the password shape locally (36 characters, `a-z` and `2-7`) and asks the core, which verifies the Argon2id hash. It has the scope `send:tx` only, and the core accepts it for SMTP submission only (the principal kind is `mailbox`; any other API answers `401`). A wrong or revoked password gives the same `535 5.7.8` as a wrong key and counts toward the lockout. The core refuses a message whose header or envelope `From:` is neither the mailbox nor an alias of the same organization targeting it (`550 5.7.1`, reason `UNAUTHORIZED_SCOPE`). The mailbox's connection slot is the app password, so each device has its own.

## 7. Relaying from your own MTA

To route an existing Postfix through Concord:

```text
relayhost = [smtp.concord.example]:465
smtp_tls_wrappermode = yes
smtp_tls_security_level = verify
smtp_sasl_auth_enable = yes
smtp_sasl_password_maps = hash:/etc/postfix/sasl_passwd
smtp_sasl_security_options = noanonymous
```

Only mail from your verified domains is accepted; forwarding third-party mail through submission is refused.

## 8. Client addresses behind the load balancer (PROXY protocol)

Operator setting; clients need not do anything.

The per-IP connection cap, the AUTH lockout, the logs and abuse signals all key on the client's IP address. In production, ports 465 and 587 sit behind a Hetzner Load Balancer whose TCP connections come from the balancer's own address, so the balancer sends a PROXY protocol header (v1 or v2) carrying the client's address, and `concord-smtp` reads it.

| Variable | Default | Meaning |
| :--- | :--- | :--- |
| `CONCORD_SMTP_PROXY_TRUSTED_CIDRS` | empty (off) | Comma-separated CIDRs or IPs of the load balancer, as the pod sees them: in production the balancer's private address on the Network (a `/32`), with the Service on `externalTrafficPolicy: Local` so no node address replaces it. Never a range that also holds nodes: `hostNetwork` pods (KumoMTA, Stalwart) connect from node addresses and could then claim any client address. A connection from these addresses **must** open with a valid PROXY header, otherwise it is closed without a reply. `0.0.0.0/0` and `::/0` are refused |
| `CONCORD_SMTP_PROXY_HEADER_TIMEOUT` | `5s` | Time a trusted peer has to send the complete header (at most 1m) |
| `CONCORD_SMTP_MAX_CONNECTIONS_PER_IP` | `20` | Open connections per client address, counted after the header is read |

Rules:

- **Only trusted peers are parsed.** From any other address the bytes go to the SMTP server unchanged: a `PROXY …` line from a client is an unknown command (`500`) and its own TCP address is used. A client therefore cannot choose the address it is limited or locked out by ([THREAT_MODEL.md](./THREAT_MODEL.md) T39).
- **Strict header.** v1 must be a single CRLF-terminated line of at most 107 bytes, arriving in one segment; v2 may carry at most 4 KiB after its fixed part. TLVs are skipped, never interpreted. A malformed header, a source of `0.0.0.0`/`::`, or a family other than TCP over IPv4/IPv6 closes the connection.
- **`LOCAL` and v1 `UNKNOWN`** (health checks, connections the balancer makes itself) keep the socket address; such sessions count against the balancer's own address.
- **Bounded work.** Headers are read off the accept loop, at most `CONCORD_SMTP_MAX_CONNECTIONS` at once; over that a trusted connection is closed at once.
- Rejections are counted in `concord_smtp_proxy_headers_total{result}` (`proxied`, `local`, `missing`, `invalid`, `timeout`, `overload`) and logged at debug level without any address.

Enable the PROXY protocol on the balancer's 465 and 587 services and set the variable in the same change: with the variable set and the balancer not sending headers, every connection is closed (`missing` rises); with the balancer sending headers and the variable empty, every session starts with an unknown `PROXY` command and fails. Without the PROXY protocol, the pod must see client addresses directly (`externalTrafficPolicy: Local`, no source NAT), or every client shares one address, one cap and one lockout.

## 9. Mailbox relay (port 2525)

Operator setting; mail clients never connect here. Stalwart relays the outbound mail of mailbox users (webmail, JMAP `EmailSubmission`, IMAP clients) to this listener, so it passes the same policy as every other send. It is off unless `CONCORD_SMTP_RELAY_ADDR` is set.

**Transport.** TLS from the first byte (implicit TLS, TLS 1.3 only) with a **required client certificate**; there is no STARTTLS and no `AUTH`. Implicit TLS is used so the client's identity is verified before any SMTP byte is read (no plaintext phase to strip or inject into, and an unauthenticated peer never reaches the command parser). A connection without a certificate, with one that does not chain to the configured CA bundle for client authentication, or whose identity is not on the allow-list is closed in the handshake. The subject common name is never an identity.

| Variable | Default | Meaning |
| :--- | :--- | :--- |
| `CONCORD_SMTP_RELAY_ADDR` | empty (off) | Listen address, for example `:2525`. When it is empty none of the other relay variables may be set |
| `CONCORD_SMTP_RELAY_TLS_CERT_FILE`, `CONCORD_SMTP_RELAY_TLS_KEY_FILE` | none | The relay's own certificate, valid for the in-cluster Service name; reloaded when it changes. Required outside dev (dev falls back to the listener certificate of the public ports) |
| `CONCORD_SMTP_RELAY_CLIENT_CA_FILE` | none | PEM bundle of the CAs that issue client certificates. Required; read at start (restart to rotate the bundle) |
| `CONCORD_SMTP_RELAY_ALLOWED_CLIENTS` | none | Comma-separated identities that may relay: SPIFFE IDs (`spiffe://trust-domain/path`, URI SAN, exact match) or DNS names (DNS SAN, case-insensitive, no wildcards). Required |
| `CONCORD_SMTP_RELAY_MAX_CONNECTIONS` | `200` | Open relay connections, counted apart from `CONCORD_SMTP_MAX_CONNECTIONS` so a flood on 465/587 cannot starve Stalwart |
| `CONCORD_RELAY_TOKEN` | none | Service token the relay presents to the core (at least 32 bytes, the same value as the core's `CONCORD_RELAY_TOKEN`). Required |

The relay reuses the session limits of the public ports: message size, recipients per message, line length, messages per connection, idle and DATA timeouts, bare `LF`/`CR` rejection (`550 5.6.0`) and streaming to the core. The PROXY protocol is never used here, and `MAIL FROM:<>` is refused.

**Authorization is the core's.** The relay is an adapter ([ADR-013](./adr/ADR-013-mail-core-boundary.md)): it streams each message to the core's `MailboxRelayService.RelayMessage` with its relay service token. That token is a service principal of its own, accepted only by that service; a tenant API key, the worker, console, edge, reports and inbox tokens are refused there, and the relay token opens no other service. The core then:

1. resolves the envelope sender to an **active mailbox** (otherwise `550 5.7.1`); the message is attributed to that mailbox's organization, as transactional mail with the `send:tx` scope, never to anything the client names;
2. refuses a **suspended** organization (`452 4.7.1`, like every send path);
3. checks that the `From:` header is the mailbox itself or an **alias that targets it** (otherwise `550 5.7.1`, `UNAUTHORIZED_SCOPE`, decided by the same policy gate as an app password login); the catch-all alias is never a sending identity, and an alias of another organization never matches;
4. runs the same intake as `SubmitMessage`, including every policy gate (domain verification, suppression, quotas, content, malware): a policy refusal comes back as the usual reply.

The reply codes are those of §4.

**Cluster.** The `concord-smtp` chart (`relay.enabled`) serves the relay on its own `ClusterIP` Service, never on the public load balancer Service, and its NetworkPolicy allows only the peers in `relay.allowedFrom` (the Stalwart pods or mail nodes). The certificate comes from cert-manager, the client CA is the internal CA, and the token from OpenBao (`concord/shared/service-tokens`, key `relay`). The Stalwart chart's client certificate (cert-manager, internal CA, SPIFFE ID in the URI SAN) is presented by a TLS proxy beside Stalwart, because Stalwart 0.11 has no client certificate for a relay host ([INBOX.md](./INBOX.md#stalwart-in-the-cluster)); the app-of-apps derives `relay.allowedClients`, `relay.allowedFrom` and the certificate's identity from one setting (`mail.trustDomain`) whenever Stalwart is enabled.

**Observability.** `concord_smtp_relay_connections_total{outcome}` counts TLS handshakes (`accepted`, `no_certificate`, `untrusted_certificate`, `identity_not_allowed`) and `concord_smtp_relay_messages_total{outcome}` the relayed messages (`accepted`, `deferred` for 4xx, `rejected`). Neither carries an identity, address or organization. Relayed mail is not counted in `concord_smtp_messages_total`, which stays the signal of public submission. Alerts: `ConcordSMTPRelayClientsRefused`, `ConcordSMTPRelayMessagesFailing` ([runbook](./runbooks/smtp-submission.md)).
