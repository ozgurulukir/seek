"""Unit tests for the request-body cap middleware.

Deliberately stdlib-only (like body_limit.py) — run with any Python 3.10+:
    python3 tools/flashrank_server/test_body_limit.py
"""

from __future__ import annotations

import asyncio
import os
import sys

from body_limit import (
    DEFAULT_MAX_BODY_BYTES,
    BodyLimitMiddleware,
    max_body_bytes,
)

FAILURES: list[str] = []


def check(name: str, condition: bool, detail: str = "") -> None:
    if condition:
        print(f"  ok    {name}")
    else:
        FAILURES.append(f"{name}: {detail}")
        print(f"  FAIL  {name}: {detail}")


def scope(headers=(), path="/rerank"):
    return {
        "type": "http",
        "method": "POST",
        "path": path,
        "headers": list(headers),
    }


class Downstream:
    """A minimal ASGI app that drains the body and answers 200."""

    def __init__(self) -> None:
        self.bodies: list[bytes] = []
        self.calls = 0

    async def __call__(self, scope, receive, send) -> None:
        self.calls += 1
        body = b""
        while True:
            message = await receive()
            if message["type"] == "http.request":
                body += message.get("body", b"")
                if not message.get("more_body"):
                    break
        self.bodies.append(body)
        await send(
            {
                "type": "http.response.start",
                "status": 200,
                "headers": [(b"content-type", b"application/json")],
            }
        )
        await send({"type": "http.response.body", "body": b'{"ok": true}'})


class Capture:
    def __init__(self) -> None:
        self.status = None
        self.body = b""

    async def __call__(self, message) -> None:
        if message["type"] == "http.response.start":
            self.status = message["status"]
        else:
            self.body += message.get("body", b"")


async def drain(app, scope, body: bytes, chunk: int = 16) -> Capture:
    """Drive one request through the middleware, sending ``body`` in chunks."""
    capture = Capture()
    chunks = [body[i : i + chunk] for i in range(0, len(body), chunk)] or [b""]
    messages = [{"type": "http.request", "body": c, "more_body": True} for c in chunks]
    messages[-1]["more_body"] = False
    messages.append({"type": "http.disconnect"})
    it = iter(messages)

    async def receive():
        return next(it)

    await app(scope, receive, capture)
    return capture


def test_body_under_limit_passes() -> None:
    downstream = Downstream()
    app = BodyLimitMiddleware(downstream, limit=100)
    capture = asyncio.run(drain(app, scope(), b'{"query": "hi"}'))
    check("under limit returns 200", capture.status == 200, f"status={capture.status}")
    check(
        "under limit reaches the app",
        downstream.calls == 1 and downstream.bodies == [b'{"query": "hi"}'],
        f"calls={downstream.calls} bodies={downstream.bodies}",
    )


def test_body_at_limit_passes() -> None:
    downstream = Downstream()
    app = BodyLimitMiddleware(downstream, limit=8)
    capture = asyncio.run(drain(app, scope(), b"12345678"))
    check("body exactly at the limit returns 200", capture.status == 200, f"status={capture.status}")


def test_content_length_over_limit_rejects_early() -> None:
    downstream = Downstream()
    app = BodyLimitMiddleware(downstream, limit=8)
    headers = [(b"content-length", b"999")]
    capture = asyncio.run(drain(app, scope(headers), b"tiny"))
    check("lying-but-large content-length gets 413", capture.status == 413, f"status={capture.status}")
    check("reject before the app runs", downstream.calls == 0, f"calls={downstream.calls}")
    check(
        "413 body names the limit",
        b"8 byte limit" in capture.body,
        f"body={capture.body!r}",
    )


def test_chunked_body_over_limit_rejects() -> None:
    downstream = Downstream()
    app = BodyLimitMiddleware(downstream, limit=8)
    # 40 bytes in three body chunks: the cumulative count across messages
    # must cross the limit, not just any single chunk (no chunk alone
    # exceeds 8 bytes).
    capture = asyncio.run(drain(app, scope(), b"1234567890" * 4, chunk=16))
    check("chunked body over the limit gets 413", capture.status == 413, f"status={capture.status}")
    check(
        "oversized body never completes at the app",
        downstream.bodies == [],
        f"bodies={downstream.bodies}",
    )


def test_invalid_content_length_falls_through() -> None:
    downstream = Downstream()
    app = BodyLimitMiddleware(downstream, limit=8)
    headers = [(b"content-length", b"not-a-number")]
    capture = asyncio.run(drain(app, scope(headers), b"12345678"))
    check(
        "garbage content-length defers to the framework",
        capture.status == 200 and downstream.bodies == [b"12345678"],
        f"status={capture.status} bodies={downstream.bodies}",
    )


def test_non_http_scope_passes_through() -> None:
    seen: dict = {}

    async def app(scope, receive, send) -> None:
        seen["scope_type"] = scope["type"]

    asyncio.run(BodyLimitMiddleware(app, limit=8)({"type": "lifecycle"}, None, None))
    check("non-http scope reaches the app", seen.get("scope_type") == "lifecycle", f"seen={seen}")


def test_max_body_bytes_env() -> None:
    os.environ["TEST_BODY_LIMIT"] = "2048"
    check("env override applies", max_body_bytes("TEST_BODY_LIMIT") == 2048, "")
    os.environ["TEST_BODY_LIMIT"] = "junk"
    check(
        "invalid env falls back to the default",
        max_body_bytes("TEST_BODY_LIMIT") == DEFAULT_MAX_BODY_BYTES,
        "",
    )
    os.environ["TEST_BODY_LIMIT"] = "0"
    check(
        "non-positive env falls back to the default",
        max_body_bytes("TEST_BODY_LIMIT") == DEFAULT_MAX_BODY_BYTES,
        "",
    )
    del os.environ["TEST_BODY_LIMIT"]
    check(
        "unset env uses the default",
        max_body_bytes("TEST_BODY_LIMIT") == DEFAULT_MAX_BODY_BYTES,
        "",
    )


def main() -> int:
    test_body_under_limit_passes()
    test_body_at_limit_passes()
    test_content_length_over_limit_rejects_early()
    test_chunked_body_over_limit_rejects()
    test_invalid_content_length_falls_through()
    test_non_http_scope_passes_through()
    test_max_body_bytes_env()
    if FAILURES:
        print(f"\n{len(FAILURES)} failure(s)")
        return 1
    print("\nall body_limit tests passed")
    return 0


if __name__ == "__main__":
    sys.exit(main())
