"""Bounded request bodies for the seek helper servers.

This module is deliberately stdlib-only so the byte-cap middleware can be
unit tested without fastapi or the model libraries installed.
"""

from __future__ import annotations

import json
import os

DEFAULT_MAX_BODY_BYTES = 100 * 1024 * 1024  # 100 MiB, mirroring xberg_server


def positive_env_int(name: str, default: int) -> int:
    """Read a positive int from the environment, falling back on invalid input."""
    try:
        value = int(os.getenv(name, str(default)))
    except (TypeError, ValueError):
        return default
    return value if value > 0 else default


def max_body_bytes(env_name: str) -> int:
    """The configured request-body cap: ``env_name`` overrides the default."""
    return positive_env_int(env_name, DEFAULT_MAX_BODY_BYTES)


class _BodyTooLarge(BaseException):
    """Internal signal that the streamed body crossed the limit.

    A ``BaseException`` on purpose: the 413 has already gone out when it is
    raised, so nothing downstream may turn it into another response. FastAPI
    converts any ``Exception`` raised while a handler reads the body into a
    400, which would put a second response on a request already answered.
    """


async def _reject(send, limit: int) -> None:
    body = json.dumps({"detail": f"request body exceeds the {limit} byte limit"}).encode("utf-8")
    await send(
        {
            "type": "http.response.start",
            "status": 413,
            "headers": [
                (b"content-type", b"application/json"),
                (b"content-length", str(len(body)).encode("ascii")),
            ],
        }
    )
    await send({"type": "http.response.body", "body": body})


def _content_length(scope) -> int | None:
    for name, value in scope.get("headers") or ():
        if name == b"content-length":
            try:
                return int(value)
            except ValueError:
                return None
    return None


class BodyLimitMiddleware:
    """Pure ASGI middleware rejecting request bodies above ``limit`` bytes.

    Content-Length is advisory: when present it is rejected before routing,
    mirroring xberg_server's early check. The enforced check counts the
    bytes actually received, so a missing or lying header cannot bypass the
    cap (chunked transfers, dribbled bodies). The rejection happens before
    the downstream app sees the excess bytes, and the signal that stops the
    app cannot be answered by it, so the 413 is the only response on the
    wire. Non-HTTP scopes pass through untouched.
    """

    def __init__(self, app, limit: int = DEFAULT_MAX_BODY_BYTES) -> None:
        self.app = app
        self.limit = limit

    async def __call__(self, scope, receive, send) -> None:
        if scope["type"] != "http":
            await self.app(scope, receive, send)
            return
        declared = _content_length(scope)
        if declared is not None and declared > self.limit:
            await _reject(send, self.limit)
            return
        received = 0

        async def counting_receive():
            nonlocal received
            message = await receive()
            if message["type"] == "http.request":
                received += len(message.get("body", b""))
                if received > self.limit:
                    await _reject(send, self.limit)
                    raise _BodyTooLarge
            return message

        try:
            await self.app(scope, counting_receive, send)
        except _BodyTooLarge:
            pass
