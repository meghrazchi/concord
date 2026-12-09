// Verify Concord webhook deliveries (Node 20+, built-in http and crypto).
// CONCORD_WEBHOOK_SECRET=whsec_... node verify-webhook.mjs   (listens on :8000)
import { createHmac, timingSafeEqual } from "node:crypto";
import { createServer } from "node:http";
import { pathToFileURL } from "node:url";

const TOLERANCE_SECONDS = 300;
const MAX_BODY = 1 << 20;

export function verify(secret, header, body, now = Date.now() / 1000) {
  let timestamp = null;
  const signatures = [];
  for (const part of header.split(",")) {
    const [k, v = ""] = part.trim().split("=");
    if (k === "t" && /^\d+$/.test(v)) timestamp = Number(v);
    else if (k === "v1") signatures.push(v);
  }
  if (timestamp === null || signatures.length === 0) return false;
  if (Math.abs(now - timestamp) > TOLERANCE_SECONDS) return false;
  const expected = createHmac("sha256", secret).update(`${timestamp}.`).update(body).digest();
  // Several v1 values appear during secret rotation; any match is valid.
  return signatures.some((sig) => {
    const got = Buffer.from(sig, "hex");
    return got.length === expected.length && timingSafeEqual(got, expected);
  });
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  const secret = process.env.CONCORD_WEBHOOK_SECRET;
  if (!secret) {
    console.error("set CONCORD_WEBHOOK_SECRET");
    process.exit(1);
  }
  createServer(async (req, res) => {
    const chunks = [];
    let size = 0;
    for await (const chunk of req) {
      size += chunk.length;
      if (size > MAX_BODY) {
        res.writeHead(413).end();
        return;
      }
      chunks.push(chunk);
    }
    const body = Buffer.concat(chunks);
    if (!verify(secret, req.headers["x-concord-signature"] ?? "", body)) {
      res.writeHead(401).end();
      return;
    }
    // De-duplicate on x-concord-event-id: delivery is at least once. Header
    // values come from the network: log the ID only when it is a plain token.
    const eventId = String(req.headers["x-concord-event-id"] ?? "");
    console.log("event", /^[A-Za-z0-9_-]{1,64}$/.test(eventId) ? eventId : "(invalid id)");
    res.writeHead(204).end();
  }).listen(8000);
}
