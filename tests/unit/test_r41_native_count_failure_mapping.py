"""Native CountTokens must return a count or a correctly classified HTTP error."""

import asyncio
import json
from contextlib import asynccontextmanager
from types import SimpleNamespace
from unittest.mock import AsyncMock

import h11
import httpx
import pytest
from google import genai
from google.genai import errors, types
from test_responses_scope_lifetime import _InMemoryTransport
from uvicorn import Config
from uvicorn.protocols.http.h11_impl import H11Protocol
from uvicorn.server import ServerState

from aistudio_api.api.app import app
from aistudio_api.api.dependencies import get_client
from aistudio_api.application import api_service_gemini as service
from aistudio_api.config import settings
from aistudio_api.infrastructure.gateway.client import AIStudioClient
from aistudio_api.infrastructure.gateway.session import COUNT_TOKENS_URL
from aistudio_api.infrastructure.request_history import request_history

_MODEL = "gemini-3.8-flash"
_PATH = f"/v1beta/models/{_MODEL}:countTokens"
_PRIVATE = b"private-response-fragment"
_QUOTA = b'{"error":{"code":429,"message":"counting quota exhausted"}}'
_BAD_GATEWAY = "Upstream CountTokens did not return a usable response."


@pytest.fixture
def wire(monkeypatch):
    # Run the actual CountTokens decoder, without constructing a signer or transport.
    gateway = AIStudioClient.__new__(AIStudioClient)
    send = AsyncMock()
    session = SimpleNamespace(
        ensure_ready=AsyncMock(return_value=SimpleNamespace(auth_user="0")),
        send_request=send,
    )
    monkeypatch.setattr(gateway, "_session", session, raising=False)
    monkeypatch.setitem(app.dependency_overrides, get_client, lambda: gateway)
    monkeypatch.setattr(service.runtime_state, "account_service", None)
    monkeypatch.setattr(service, "ensure_active_account", AsyncMock())
    switch = AsyncMock(return_value=False)
    monkeypatch.setattr(service, "try_switch_account", switch)
    monkeypatch.setattr(settings, "request_history", True)
    return send, switch


@asynccontextmanager
async def _client(retry_on: int | None = None):
    replies: list[httpx.Response] = []

    async def collect(response):
        assert response.request.method == "POST" and response.request.url.path == _PATH
        replies.append(response)

    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app), event_hooks={"response": [collect]}
    ) as http:
        retry = (
            types.HttpRetryOptions(attempts=1)
            if retry_on is None
            else types.HttpRetryOptions(
                attempts=2,
                http_status_codes=[retry_on],
                initial_delay=0.001,
                max_delay=0.002,
                jitter=0.001,
            )
        )
        options = types.HttpOptions(
            base_url="http://fixture.invalid",
            api_version="v1beta",
            httpx_async_client=http,
            retry_options=retry,
        )
        async with genai.Client(api_key="fixture", http_options=options).aio as client:
            yield client, replies


def _history(request_id, code, result):
    row = request_history().get(request_id)
    assert row is not None and (row["status_code"], row["result"]) == (code, result)
    assert row["first_byte_ms"] is not None
    return row


@pytest.mark.parametrize(
    ("upstream", "code", "status"),
    [
        ((429, _QUOTA), 429, "RESOURCE_EXHAUSTED"),
        ((429, _PRIVATE), 429, "RESOURCE_EXHAUSTED"),
        ((200, _QUOTA), 429, "RESOURCE_EXHAUSTED"),
        ((200, b'[null,[8,"quota exhausted"]]'), 429, "RESOURCE_EXHAUSTED"),
        ((200, b'[12,"' + _PRIVATE), 502, "UNAVAILABLE"),
        ((200, b"[false]"), 502, "UNAVAILABLE"),
        ((202, _PRIVATE), 502, "UNAVAILABLE"),
        ((204, b""), 502, "UNAVAILABLE"),
        ((205, b""), 502, "UNAVAILABLE"),
        ((302, _PRIVATE), 502, "UNAVAILABLE"),
        ((304, b""), 502, "UNAVAILABLE"),
        (
            (400, b'{"error":{"code":400,"message":"bad input"}}'),
            400,
            "INVALID_ARGUMENT",
        ),
        ((401, b"unauthenticated"), 401, "UNAUTHENTICATED"),
        ((403, b"not allowed"), 403, "PERMISSION_DENIED"),
        ((503, b'{"error":{"code":503,"message":"busy"}}'), 503, "UNAVAILABLE"),
    ],
)
async def test_sdk_sees_classified_error_and_history(wire, upstream, code, status):
    send, switch = wire
    send.return_value = upstream
    async with _client() as (sdk, replies):
        with pytest.raises(
            errors.ClientError if code < 500 else errors.ServerError
        ) as failed:
            await sdk.models.count_tokens(model=_MODEL, contents="Count this.")
    assert (failed.value.code, failed.value.status) == (code, status)
    (response,) = replies
    assert response.status_code == code
    error = response.json()["error"]
    assert error == {"code": code, "status": status, "message": failed.value.message}
    row = _history(
        response.headers["x-request-id"],
        code,
        "rate_limited" if code == 429 else "error",
    )
    assert row["error"] == error["message"]
    if code in (429, 502):
        assert row["error"] == (
            "Upstream CountTokens rate limit reached." if code == 429 else _BAD_GATEWAY
        )
        assert _PRIVATE not in response.content and _PRIVATE.decode() not in str(row)
    elif code in (400, 503):
        assert row["error"] == (
            "HTTP 400: bad input" if code == 400 else "HTTP 503: busy"
        )
    send.assert_awaited_once()
    assert send.await_args.kwargs["url"] == COUNT_TOKENS_URL
    assert switch.await_count == (1 if code in (401, 403) else 0)


@pytest.mark.parametrize("total", [0, 12])
async def test_sdk_receives_valid_count(wire, total):
    send, switch = wire
    send.return_value = (200, json.dumps([total, []]).encode())
    async with _client() as (sdk, replies):
        count = await sdk.models.count_tokens(model=_MODEL, contents="Count this.")
    assert count.total_tokens == total
    (response,) = replies
    assert response.status_code == 200 and response.json() == {"totalTokens": total}
    _history(response.headers["x-request-id"], 200, "success")
    send.assert_awaited_once()
    switch.assert_not_awaited()


@pytest.mark.parametrize("retry_on", [429, 502])
async def test_only_the_sdk_retries_a_quota_error_if_configured(wire, retry_on):
    send, switch = wire
    send.side_effect = [(429, _QUOTA), (200, b"[12,[]]")]
    async with _client(retry_on) as (sdk, replies):
        count = sdk.models.count_tokens(model=_MODEL, contents="Count this.")
        if retry_on == 429:
            assert (await count).total_tokens == 12
        else:
            with pytest.raises(errors.ClientError) as failed:
                await count
            assert failed.value.code == 429
    assert [r.status_code for r in replies] == (
        [429, 200] if retry_on == 429 else [429]
    )
    for response in replies:
        code = response.status_code
        _history(
            response.headers["x-request-id"],
            code,
            "rate_limited" if code == 429 else "success",
        )
    assert send.await_count == len(replies)
    switch.assert_not_awaited()


async def test_upstream_204_completes_on_a_real_http11_connection(wire):
    send, switch = wire
    send.return_value = (204, b"")
    state = ServerState()
    protocol = H11Protocol(
        Config(
            app,
            http="h11",
            ws="none",
            lifespan="off",
            access_log=False,
            log_config=None,
            proxy_headers=False,
        ),
        state,
        {},
        _loop=asyncio.get_running_loop(),
    )
    transport = _InMemoryTransport(lambda _: None)
    protocol.connection_made(transport)
    # An ASGI-only client accepts an illegal JSON body after HTTP 204. A real
    # h11 writer rejects it after committing the headers and closes the connection.
    payload = b'{"contents":[{"parts":[{"text":"Count this."}]}]}'
    try:
        protocol.data_received(
            (
                f"POST {_PATH} HTTP/1.1\r\nHost: fixture\r\n"
                "Content-Type: application/json\r\n"
                f"Content-Length: {len(payload)}\r\n\r\n"
            ).encode()
            + payload
        )
        async with asyncio.timeout(3):
            await asyncio.gather(*state.tasks)
        peer = h11.Connection(h11.CLIENT)
        peer.receive_data(bytes(transport.output))
        headers = peer.next_event()
        assert isinstance(headers, h11.Response) and headers.status_code == 502
        data = bytearray()
        while isinstance(event := peer.next_event(), h11.Data):
            data.extend(event.data)
        assert isinstance(event, h11.EndOfMessage)
        assert json.loads(data) == {
            "error": {"code": 502, "message": _BAD_GATEWAY, "status": "UNAVAILABLE"}
        }
        assert protocol.cycle.response_complete and not transport.closed
        _history(dict(headers.headers)[b"x-request-id"].decode(), 502, "error")
        send.assert_awaited_once()
        switch.assert_not_awaited()
    finally:
        transport.close()
        protocol.connection_lost(None)
