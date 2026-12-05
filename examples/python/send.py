#!/usr/bin/env python3
"""Send a transactional email with the Concord REST API (standard library only).

Usage:
    CONCORD_API_KEY=concord_test_... FROM=hi@acme.com TO=delivered@sandbox.concord.dev python3 send.py
"""
import json
import os
import sys
import time
import urllib.error
import urllib.request
import uuid

BASE = os.environ.get("CONCORD_API_URL", "https://api.concord.example")
KEY = os.environ["CONCORD_API_KEY"]


def backoff(retry_after, attempt):
    """Seconds to wait: Retry-After when it is an integer, else exponential."""
    if retry_after is not None and retry_after.strip().isdigit():
        return min(int(retry_after), 60)
    return 2 ** attempt


def request(method, path, body=None, idempotency_key=None, retries=3):
    data = json.dumps(body).encode() if body is not None else None
    headers = {"Authorization": f"Bearer {KEY}", "Accept": "application/json"}
    if data is not None:
        headers["Content-Type"] = "application/json"
    if idempotency_key:
        headers["Idempotency-Key"] = idempotency_key
    for attempt in range(retries + 1):
        req = urllib.request.Request(BASE + path, data=data, headers=headers, method=method)
        try:
            with urllib.request.urlopen(req, timeout=30) as resp:
                raw = resp.read()
                return json.loads(raw) if raw else None
        except urllib.error.HTTPError as err:
            try:
                problem = json.loads(err.read() or b"{}")
            except ValueError:
                problem = {}
            if not isinstance(problem, dict):
                problem = {}
            # Retry only 429/503, and only because the Idempotency-Key makes it safe.
            if err.code in (429, 503) and idempotency_key and attempt < retries:
                time.sleep(backoff(err.headers.get("Retry-After"), attempt))
                continue
            sys.exit(f"{err.code} {problem.get('reason')}: {problem.get('detail')} "
                     f"(request_id={problem.get('request_id')})")
        except urllib.error.URLError as err:
            sys.exit(f"network error: {err.reason}")


def main():
    result = request(
        "POST",
        "/v1/send/transactional",
        {
            "from": os.environ["FROM"],
            "to": [os.environ["TO"]],
            "subject": "Hello from Concord",
            "text": "It works.",
        },
        idempotency_key=str(uuid.uuid4()),
    )
    print(json.dumps(result, indent=2))


if __name__ == "__main__":
    main()
