"""A closed streaming candidate is not a login page just because it cites one."""

import json
from typing import cast
from unittest.mock import AsyncMock

import pytest
import test_ordered_tool_routes as wire
from test_r40_buffered_error_envelope import route as route, wire_source as wire_source

from aistudio_api.application import api_service_gemini as gem
from aistudio_api.domain.errors import AuthError, SessionExpiredError, TransportError

_WELCOME = "https://aistudio.google.com/welcome"
_EXPLANATION = f"For an example, see {_WELCOME}."


def _finish_only(finish: int, message: str = _EXPLANATION) -> bytes:
    return wire.wire([[[None, finish, None, message]]])


@pytest.mark.parametrize(("finish", "expected"), [(2, "MAX_TOKENS"), (3, "SAFETY")])
@pytest.mark.parametrize("prefix", [b"", b" \n)]}'\n"])
async def test_native_finish_only_is_not_a_login_error(
    route, monkeypatch, finish, expected, prefix
):
    route.wire.raw = prefix + _finish_only(finish)

    async def unexpected_buffering(**_kwargs):
        pytest.fail("this response should use the byte-fragmented true stream")

    monkeypatch.setattr(route.wire, "send_request", unexpected_buffering)
    path, request = wire.input_request("native", True)
    response = await route.raw.post(
        path, json=request, headers={"X-Anti-Truncation": "0"}
    )

    assert response.status_code == 200
    frames = wire.sse_events(response.text)
    assert not [event for event in frames if "error" in event]
    assert [
        candidate["finishReason"]
        for event in frames
        for candidate in event["candidates"]
        if "finishReason" in candidate
    ] == [expected]
    cast(AsyncMock, gem.try_switch_account).assert_not_awaited()


@pytest.mark.parametrize(
    ("body", "status", "expected", "message"),
    [
        (
            b"<!DOCTYPE html><p>Redirecting to accounts.google.com/ServiceLogin</p>"
            b"<script>const sample = " + _finish_only(2, "Sample.") + b";</script>",
            200,
            SessionExpiredError,
            "被重定向",
        ),
        (
            b"<!DOCTYPE html><title>Maintenance</title><script>const sample = "
            + _finish_only(2, "Sample.")
            + b";</script>",
            200,
            TransportError,
            "HTML error page",
        ),
        (
            b'{"redirect":"'
            + _WELCOME.encode()
            + b'","sample":'
            + _finish_only(2, "Sample.")
            + b"}",
            200,
            SessionExpiredError,
            "被重定向",
        ),
        (
            b'{"error":{"code":401,"message":"Expired fixture session."}}',
            200,
            SessionExpiredError,
            "Expired fixture session",
        ),
        (
            json.dumps(
                [None, [16, f"Redirect to {_WELCOME}", [[[None, 2, None, "Sample."]]]]]
            ).encode(),
            200,
            SessionExpiredError,
            "被重定向",
        ),
        (
            b'{"error":{"code":403,"message":"Denied fixture request."}}',
            403,
            AuthError,
            "Denied fixture request",
        ),
        (_finish_only(22), 200, SessionExpiredError, "被重定向"),
        (_finish_only(99), 200, SessionExpiredError, "被重定向"),
        (_finish_only(2).rstrip(b"]"), 200, SessionExpiredError, "被重定向"),
        (
            _finish_only(2, "Fixture diagnostic.").rstrip(b"]"),
            200,
            TransportError,
            "no usable content or finish reason",
        ),
    ],
    ids=[
        "login-html",
        "ordinary-html",
        "redirect-object",
        "structured-401",
        "compact-redirect",
        "http-403",
        "continuation-is-not-terminal",
        "unknown-terminal-with-marker",
        "eof-login-marker",
        "eof-no-marker",
    ],
)
async def test_no_trusted_model_terminal_preserves_error(
    wire_source, body, status, expected, message
):
    async def send(**_kwargs):
        yield "status", status
        for offset in range(0, len(body), 11):
            yield "chunk", body[offset : offset + 11]

    wire_source.send_streaming_request = send
    gateway = wire.app.dependency_overrides[wire.get_client]()
    with pytest.raises(expected, match=message) as failure:
        [event async for event in gateway.stream_generate_content(model=wire.MODEL)]
    assert type(failure.value) is expected


async def test_unknown_terminal_without_redirect_marker_is_unchanged(wire_source):
    wire_source.raw = _finish_only(99, "Fixture diagnostic.")
    gateway = wire.app.dependency_overrides[wire.get_client]()
    events = [evt async for evt in gateway.stream_generate_content(model=wire.MODEL)]
    assert ("finish_reason", 99) in events
