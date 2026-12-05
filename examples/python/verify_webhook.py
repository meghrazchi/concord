#!/usr/bin/env python3
"""Verify Concord webhook deliveries (standard library only).

Run: CONCORD_WEBHOOK_SECRET=whsec_... python3 verify_webhook.py   (listens on :8000)
"""
import hashlib
import hmac
import os
import time
from http.server import BaseHTTPRequestHandler, HTTPServer

TOLERANCE = 300  # seconds
MAX_BODY = 1 << 20
SECRET = b""


def verify(secret: bytes, header: str, body: bytes, now: float | None = None) -> bool:
    """Return True when header is a valid X-Concord-Signature for body."""
    now = time.time() if now is None else now
    timestamp, signatures = None, []
    for part in header.split(","):
        key, _, value = part.strip().partition("=")
        if key == "t" and value.isdigit():
            timestamp = int(value)
        elif key == "v1" and len(value) == 64 and all(c in "0123456789abcdef" for c in value.lower()):
            signatures.append(value.lower())
    if timestamp is None or not signatures or abs(now - timestamp) > TOLERANCE:
        return False
    expected = hmac.new(secret, f"{timestamp}.".encode() + body, hashlib.sha256).hexdigest()
    # Several v1 values appear during secret rotation; any match is valid.
    return any(hmac.compare_digest(expected, sig) for sig in signatures)


class Handler(BaseHTTPRequestHandler):
    def do_POST(self):
        try:
            length = int(self.headers.get("Content-Length", ""))
        except ValueError:
            return self._reply(411)
        if length < 0:
            return self._reply(400)
        if length > MAX_BODY:
            return self._reply(413)
        body = self.rfile.read(length)
        secret = SECRET
        if not verify(secret, self.headers.get("X-Concord-Signature", ""), body):
            return self._reply(401)
        # De-duplicate on X-Concord-Event-Id: delivery is at least once.
        print("event", self.headers.get("X-Concord-Event-Id"))
        self._reply(204)

    def _reply(self, status):
        self.send_response(status)
        self.send_header("Content-Length", "0")
        self.end_headers()


if __name__ == "__main__":
    if not os.environ.get("CONCORD_WEBHOOK_SECRET"):
        raise SystemExit("set CONCORD_WEBHOOK_SECRET")
    SECRET = os.environ["CONCORD_WEBHOOK_SECRET"].encode()
    HTTPServer(("", 8000), Handler).serve_forever()
