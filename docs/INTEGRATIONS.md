# Integration guide

How to connect an application, a script, or an AI agent to Concord. Reference details live in [API.md](./API.md), [SMTP.md](./SMTP.md), and [MCP_AND_TOOLS.md](./MCP_AND_TOOLS.md). Runnable code is in [`examples/`](../examples).

## 1. Choose a channel

| Channel | Use it when | Authenticate with |
| :--- | :--- | :--- |
| **REST** (`/v1/...`) | Your application sends mail, manages domains, suppressions, or keys | `concord_live_` or `concord_test_` key |
| **Go SDK** (`pkg/concord`) | Same as REST, from Go, with retries and typed errors built in | Same keys |
| **SMTP submission** | A legacy app, CMS, or device that can only speak SMTP | `concord_smtp_` key as username and password |
| **MCP** | An agent runtime (Claude Desktop, IDE agents) should operate Concord | `concord_mcp_` key |
| **Tool calling** (`/v1/tools`) | You build your own agent loop against the Anthropic, OpenAI, or JSON Schema tool formats | Any key whose scopes allow the tools |

All channels reach the same core, so policy, suppression, and limits behave identically. Failures carry the same `reason` code everywhere.

## 2. Authentication and key kinds

Keys look like `concord_<kind>_<keyid12>_<secret52>`. Send them as `Authorization: Bearer <key>`. Keys are shown once at creation; store them in a secret manager, never in source control or logs.

| Kind | Purpose |
| :--- | :--- |
| `live` | REST and SDK calls that deliver real mail |
| `test` | Same pipeline, but mail never leaves the platform (see section 7) |
| `smtp` | SMTP AUTH. Username `concord_smtp_<keyid12>`, password the 52-character secret |
| `mcp` | MCP and tool calling by agents |

Give each key the narrowest scopes, and optionally a single domain and `allowed_from`. A missing scope returns `403 UNAUTHORIZED_SCOPE`; a bad or revoked key returns `401 UNAUTHENTICATED`.

## 3. Idempotency

Every `POST` that creates or sends needs an `Idempotency-Key` header. The same key with the same body returns the original response for 24 hours; the same key with a different body returns `409 IDEMPOTENCY_CONFLICT`. Use a random UUID per logical operation and reuse it when you retry. The Go SDK generates one automatically unless you pass `concord.IdempotencyKey("...")`.

## 4. Errors and retries

Errors are `application/problem+json`:

```json
{"type":"https://docs.concord.example/errors/suppressed","title":"Recipient suppressed","status":422,
 "reason":"SUPPRESSED","detail":"...","field":"to","request_id":"req_..."}
```

Branch on `reason`, never on `detail` text. Quote `request_id` when you contact support.

- Retry only `429` and `503` (and network failures), only when the request carries an `Idempotency-Key`. Wait for `Retry-After` when present, otherwise use exponential backoff with jitter.
- Never retry other `4xx`: the request has to change. `reason` and `detail` say how.
- Watch `RateLimit-Limit`, `RateLimit-Remaining`, and `RateLimit-Reset` to stay under limits.

The Go SDK does all of this:

```go
c, err := concord.New(os.Getenv("CONCORD_API_KEY"))
res, err := c.Send(ctx, &concord.SendRequest{From: "hi@acme.com", To: []string{"you@example.com"}, Subject: "Hi", Text: "Hello"})
if errors.Is(err, concord.ErrSuppressed) {
    // skip this recipient
}
var apiErr *concord.Error // Status, Reason, Detail, Field, RequestID
if errors.As(err, &apiErr) { log.Println(apiErr.Reason, apiErr.RequestID) }
```

List calls have iterators: `for d, err := range c.Domains(ctx, nil) { ... }`. The client refuses a plain `http://` base URL except for loopback, and never prints the API key.

## 5. Webhooks

Delivery is asynchronous. Register an endpoint (`POST /v1/webhooks`) and Concord posts events such as `email.delivered` and `email.bounced` (full list in [API.md section 5](./API.md#5-webhooks)). Each request carries:

```http
X-Concord-Signature: t=1767225600,v1=5257a869e7ec...
X-Concord-Event-Id: evt_01JE...
```

To verify: compute `HMAC-SHA256(secret, t + "." + raw_body)` over the **raw** bytes, compare with every `v1` value in constant time (several appear while a secret rotates), and reject timestamps more than 5 minutes from your clock. Deliveries are at least once: de-duplicate on `X-Concord-Event-Id`. Answer any `2xx` within 10 seconds; failures retry for up to 72 hours.

### Go

```go
import "github.com/meghrazchi/concord/pkg/webhook"

// Middleware verifies, limits the body to 1 MiB, and restores r.Body.
// Pass both secrets while rotating.
mux.Handle("/hooks/concord", webhook.Middleware([][]byte{secret})(http.HandlerFunc(handle)))

// Or verify by hand:
err := webhook.Verify(secret, r.Header.Get(webhook.SignatureHeader), body, time.Now(), 0) // 0 = 5 min
```

`webhook.Sign` produces a header for tests. Errors are typed: `ErrTimestampExpired`, `ErrTimestampFuture`, `ErrSignatureMismatch`, `ErrMalformedHeader`, `ErrMissingHeader`.

### Python

```python
import hashlib, hmac, time

def verify(secret: bytes, header: str, body: bytes, tolerance=300) -> bool:
    ts, sigs = None, []
    for part in header.split(","):
        k, _, v = part.strip().partition("=")
        if k == "t" and v.isdigit(): ts = int(v)
        elif k == "v1" and len(v) == 64 and all(c in "0123456789abcdef" for c in v.lower()): sigs.append(v.lower())
    if ts is None or not sigs or abs(time.time() - ts) > tolerance: return False
    want = hmac.new(secret, f"{ts}.".encode() + body, hashlib.sha256).hexdigest()
    return any(hmac.compare_digest(want, s) for s in sigs)
```

### Node

```js
import { createHmac, timingSafeEqual } from "node:crypto";

export function verify(secret, header, body, tolerance = 300) {
  let ts = null; const sigs = [];
  for (const p of header.split(",")) {
    const [k, v = ""] = p.trim().split("=");
    if (k === "t" && /^\d+$/.test(v)) ts = Number(v); else if (k === "v1") sigs.push(v);
  }
  if (ts === null || !sigs.length || Math.abs(Date.now() / 1000 - ts) > tolerance) return false;
  const want = createHmac("sha256", secret).update(`${ts}.`).update(body).digest();
  return sigs.some((s) => { const g = Buffer.from(s, "hex"); return g.length === want.length && timingSafeEqual(g, want); });
}
```

Always verify against the raw body, not re-serialized JSON.

## 6. AI agents

For MCP, create an `mcp` key with minimal scopes and either connect to the Streamable HTTP endpoint or run `concordctl mcp` over stdio ([examples/mcp](../examples/mcp/README.md)). For your own agent loop, fetch definitions with `GET /v1/tools?format=anthropic|openai|jsonschema` and execute calls with `POST /v1/tools/{name}:invoke`. A failed tool returns `is_error: true` plus `reason` and `fix`; feed both back to the model. The safety model (budgets, untrusted-content wrapping) is in [MCP_AND_TOOLS.md](./MCP_AND_TOOLS.md).

## 7. Test locally with the sandbox

A `concord_test_` key runs validation, rendering, policy, scanning, and webhooks without delivering anything. Magic recipients give deterministic results:

| Recipient | Result |
| :--- | :--- |
| `delivered@sandbox.concord.dev` | `email.delivered` |
| `bounce@sandbox.concord.dev` | `email.bounced` (hard) and a suppression |
| `defer@sandbox.concord.dev` | `email.deferred`, then delivered |
| `complaint@sandbox.concord.dev` | `email.delivered`, then `email.complained` |

Sandbox data is isolated and purged after 7 days. To test your webhook receiver without the platform, sign a payload yourself with `webhook.Sign` (Go) and post it to your handler.

## 8. Examples

| File | Shows |
| :--- | :--- |
| [examples/curl.sh](../examples/curl.sh) | Send and read events with curl |
| [examples/go/main.go](../examples/go/main.go) | Go SDK: send, error branching, iterator |
| [examples/python/send.py](../examples/python/send.py), [verify_webhook.py](../examples/python/verify_webhook.py) | Standard-library Python |
| [examples/node/send.mjs](../examples/node/send.mjs), [verify-webhook.mjs](../examples/node/verify-webhook.mjs) | Node 20+ with built-ins |
| [examples/mcp](../examples/mcp/README.md) | Claude Desktop and Streamable HTTP |
| [examples/smtp](../examples/smtp/README.md) | swaks and Go `net/smtp` |
