"""Ordinary error pages do not override the generation HTTP status or retry policy."""

from types import SimpleNamespace
from typing import cast
from unittest.mock import AsyncMock

import pytest
import test_ordered_tool_routes as wire
from test_r40_buffered_error_envelope import route as route, wire_source as wire_source

from aistudio_api.application import api_service_gemini as gem
from aistudio_api.application.anti_truncation import ModelVariantResolution
from aistudio_api.domain.errors import (
    AuthError,
    RequestError,
    SessionExpiredError,
    UsageLimitExceeded,
)

_PAGE = b" \n<!DOCTYPE HTML><title>private-upstream-fragment</title>"


def _reply(source, status, raw):
    calls = []

    async def send(**_kwargs):
        calls.append("buffered")
        return status, raw

    async def stream(**_kwargs):
        calls.append("stream")
        yield "status", status
        yield "chunk", raw[:7]
        yield "chunk", raw[7:]

    source.send_request = send
    source.send_streaming_request = stream
    return calls


@pytest.mark.parametrize("delivery", ["unary", "buffered-stream", "true-stream"])
@pytest.mark.parametrize(
    ("status", "public", "name", "attempts"),
    [
        (400, 400, "INVALID_ARGUMENT", 1),
        (404, 404, "NOT_FOUND", 1),
        (500, 500, "INTERNAL", 1),
        (502, 502, "UNAVAILABLE", 3),
        (503, 503, "UNAVAILABLE", 3),
        (504, 504, "DEADLINE_EXCEEDED", 3),
        (200, 502, "UNAVAILABLE", 3),  # No genuine failure status to preserve.
    ],
)
async def test_native_terminal_status_and_dispatch_budget(
    route, monkeypatch, delivery, status, public, name, attempts
):
    body = _PAGE
    if status == 404:
        # Diagnostic prose in an HTML page is not a structured retryable RPC 404.
        body += b"<p>Ambiguous request for service on GenerateContent</p>"
    if status == 500:
        # A script containing a JSPB-looking substring is still an HTML document.
        body += b"<script>let sample = [null,[3,'fixture']];</script>"
    calls = _reply(route.wire, status, body)
    if delivery == "buffered-stream":
        monkeypatch.setattr(
            gem,
            "resolve_model_variant",
            lambda model: ModelVariantResolution(model, False, True),
        )
    path, req = wire.input_request("native", delivery != "unary")
    reply = await route.raw.post(path, json=req, headers={"X-Anti-Truncation": "0"})
    if delivery == "unary":
        assert reply.status_code == public
        error = reply.json()["error"]
    else:
        assert reply.status_code == 200
        (error,) = [ev["error"] for ev in wire.sse_events(reply.text) if "error" in ev]
    assert (error["code"], error["status"]) == (public, name)
    assert "HTML" in error["message"] and "private-upstream-fragment" not in reply.text
    if status != 200:
        assert error["message"] == f"HTTP {status}: 上游返回 HTML 错误页"
    assert calls == ["stream" if delivery == "true-stream" else "buffered"] * attempts
    assert cast(AsyncMock, gem.ensure_active_account).await_count == attempts
    assert cast(AsyncMock, gem.try_switch_account).await_count == attempts - 1


@pytest.mark.parametrize("stream", [False, True])
@pytest.mark.parametrize(
    ("status", "body", "buffered", "streamed"),
    [
        (401, _PAGE, SessionExpiredError, SessionExpiredError),
        (403, _PAGE, AuthError, AuthError),
        (429, _PAGE, UsageLimitExceeded, UsageLimitExceeded),
        (503, _PAGE + b"ServiceLogin", SessionExpiredError, 503),
        (
            503,
            _PAGE + b"[null,[]] ServiceLogin",
            SessionExpiredError,
            SessionExpiredError,
        ),
        (503, b'[null,[3,"<html>literal JSON message"]]', 400, 400),
        (
            503,
            b'{"error":{"code":400,"message":"<html>literal JSON message"}}',
            400,
            503,
        ),
    ],
)
async def test_preexisting_error_classification(
    wire_source, stream, status, body, buffered, streamed
):
    _reply(wire_source, status, body)
    gateway = wire.app.dependency_overrides[wire.get_client]()
    expected = streamed if stream else buffered
    error = RequestError if isinstance(expected, int) else expected
    with pytest.raises(error) as failed:
        if stream:
            [event async for event in gateway.stream_generate_content(model=wire.MODEL)]
        else:
            await gateway.generate_content(model=wire.MODEL)
    assert type(failed.value) is error
    if isinstance(expected, int):
        assert failed.value.status == expected
        if body.startswith((b"[", b"{")):
            assert "literal JSON message" in failed.value.message


@pytest.mark.parametrize("status", [400, 503, 200])
async def test_count_tokens_keeps_its_own_opaque_error_policy(route, status):
    route.wire.ensure_ready = AsyncMock(return_value=SimpleNamespace(auth_user="0"))
    calls = _reply(route.wire, status, _PAGE)
    reply = await route.raw.post(
        f"/v1beta/models/{wire.MODEL}:countTokens",
        json={"contents": [{"parts": [{"text": "Count."}]}]},
    )
    assert reply.status_code == 502
    assert reply.json()["error"] == {
        "code": 502,
        "status": "UNAVAILABLE",
        "message": "Upstream CountTokens did not return a usable response.",
    }
    assert calls == ["buffered"]
    cast(AsyncMock, gem.try_switch_account).assert_not_awaited()
