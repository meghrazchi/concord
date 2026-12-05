// Send a transactional email (Node 20+, built-in fetch).
// CONCORD_API_KEY=concord_test_... FROM=hi@acme.com TO=delivered@sandbox.concord.dev node send.mjs
import { randomUUID } from "node:crypto";

const base = process.env.CONCORD_API_URL ?? "https://api.concord.example";
const key = process.env.CONCORD_API_KEY;
if (!key) throw new Error("set CONCORD_API_KEY");

const idempotencyKey = randomUUID();
const body = JSON.stringify({
  from: process.env.FROM,
  to: [process.env.TO],
  subject: "Hello from Concord",
  text: "It works.",
});

for (let attempt = 0; attempt <= 3; attempt++) {
  const res = await fetch(`${base}/v1/send/transactional`, {
    method: "POST",
    headers: {
      Authorization: `Bearer ${key}`,
      "Content-Type": "application/json",
      "Idempotency-Key": idempotencyKey,
    },
    body,
    signal: AbortSignal.timeout(30_000),
  });
  if (res.ok) {
    console.log(await res.json());
    break;
  }
  const problem = await res.json().catch(() => ({}));
  // Retry only 429/503; the same Idempotency-Key makes the retry safe.
  if ((res.status === 429 || res.status === 503) && attempt < 3) {
    const header = res.headers.get("retry-after");
    // Retry-After may be an HTTP date; fall back to exponential backoff then.
    const wait = header && /^\d+$/.test(header.trim()) ? Math.min(Number(header), 60) : 2 ** attempt;
    await new Promise((r) => setTimeout(r, wait * 1000));
    continue;
  }
  throw new Error(`${res.status} ${problem.reason}: ${problem.detail} (request_id=${problem.request_id})`);
}
