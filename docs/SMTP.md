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

Port 25 is not offered for submission. Port 2525 exists only inside the cluster for Stalwart's outbound relay (mTLS).

```bash
swaks --server smtp.concord.example --port 465 --tlsc \
  --auth-user concord_smtp_8f92a1 --auth-password "$CONCORD_SMTP_SECRET" \
  --from billing@acme.com --to ana@example.org \
  --header "Subject: Receipt 1042" --header "X-Concord-Tags: receipt"
```

## 2. What the server does with a message

1. Authenticates the key through the core (cached for 60 s; revocation is pushed immediately).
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

## 6. Mailbox users (IMAP clients and webmail)

A mailbox user's mail client submits to the same host and ports with the mailbox address and an app password. Webmail sends through Stalwart, which relays to `concord-smtp:2525`. Both paths run the same policy; the `From:` address must be the mailbox or an alias the user may send as.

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
