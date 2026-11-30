"""A native encoder may identify its exact terminal bytes, never an ASGI write ahead."""

from __future__ import annotations

import asyncio
import base64
import json
import struct
import zlib
from types import SimpleNamespace
from unittest.mock import AsyncMock

import httpx
import pytest
import test_anti_truncation_variants as variants
import test_ordered_tool_routes as wire
from google import genai
from google.genai import types
from starlette.requests import ClientDisconnect

from aistudio_api.api import request_middleware as middleware, routes_gemini
from aistudio_api.api.dependencies import get_client
from aistudio_api.application import api_service_gemini as service
from aistudio_api.config import settings
from aistudio_api.domain.errors import RequestError
from aistudio_api.infrastructure.gateway.wire_types import AistudioPart
from aistudio_api.infrastructure.request_context import record_result

wire_source = wire.wire_source
variant_config = variants.variant_config
_MODEL = "gemini-3.7-flash"
_PATH = f"/v1beta/models/{_MODEL}:streamGenerateContent"
_MARK = "mark_native_terminal"
_HEADERS = {"x-anti-truncation": "0"}


@pytest.fixture
def parsed_sizes(monkeypatch):
    sizes = []

    def loads(data):
        sizes.append(len(data))
        return json.loads(data)

    # Observe only this middleware's reads, not SDK or gateway parsing.
    monkeypatch.setattr(
        middleware, "json", SimpleNamespace(loads=loads, dumps=json.dumps)
    )
    monkeypatch.setattr(settings, "request_history", False)
    monkeypatch.setattr(settings, "stream_heartbeat_interval", 60)
    return sizes


def _swatch(height):
    """A valid, uncompressed RGB PNG; the 1048-row fixture makes a 4.1 MiB SSE."""
    width = 1024
    scan = b"\0" + b"\x41\x80\xc0" * width

    def chunk(tag, data):
        return (
            struct.pack(">I", len(data))
            + tag
            + data
            + struct.pack(">I", zlib.crc32(tag + data))
        )

    return (
        b"\x89PNG\r\n\x1a\n"
        + chunk(b"IHDR", struct.pack(">IIBBBBB", width, height, 8, 2, 0, 0, 0))
        + chunk(b"IDAT", zlib.compress(scan * height, level=0))
        + chunk(b"IEND", b"")
    )


@pytest.mark.parametrize("sdk", [True, False], ids=["google-genai", "plain-http"])
@pytest.mark.parametrize(
    "buffered", [False, True], ids=["true-stream", "forced-buffered"]
)
async def test_accepted_bytes_equal_legacy_path_without_reloading_output(
    monkeypatch, parsed_sizes, wire_source, variant_config, sdk, buffered
):
    png = _swatch(1048 if sdk and not buffered else 2)
    encoded = base64.b64encode(png).decode()
    wire_source.raw = wire.wire(
        [
            *wire.chunk(
                [
                    wire.text("Swatch."),
                    AistudioPart(inline_data=("image/png", encoded)).to_wire(),
                ],
                1,
            ),
            None,
            [8, 3, 11],
            None,
            None,
            None,
            None,
            "swatch-id",
        ]
    )

    async def local_wire(**_kwargs):
        yield "status", 200
        yield "chunk", wire_source.raw

    monkeypatch.setattr(wire_source, "send_streaming_request", local_wire)
    generate = routes_gemini.handle_gemini_generate_content
    model = _MODEL + ("-at" if buffered else "")
    runs = []
    for tracked in (False, True):
        # First run is the same production app/SDK with an uninstrumented writer.
        async def native(*args, enable=tracked, **kwargs):
            if not enable:
                kwargs.pop(_MARK, None)
            return await generate(*args, **kwargs)

        monkeypatch.setattr(routes_gemini, "handle_gemini_generate_content", native)
        chunks = []

        async def capture(scope, receive, send, writes=chunks):
            async def accepted(message):
                await send(message)
                if message["type"] == "http.response.body":
                    writes.append(
                        (message.get("body", b""), message.get("more_body", False))
                    )

            await wire.app(scope, receive, accepted)
            assert _MARK not in scope["state"]

        parsed_sizes.clear()
        async with httpx.AsyncClient(
            base_url="http://fixture.invalid", transport=httpx.ASGITransport(capture)
        ) as http:
            if sdk:
                options = types.HttpOptions(
                    base_url="http://fixture.invalid",
                    api_version="v1beta",
                    httpx_async_client=http,
                    headers=_HEADERS,
                )
                async with genai.Client(
                    api_key="fixture", http_options=options
                ).aio as client:
                    chat = client.chats.create(model=model)
                    replies = [
                        f
                        async for f in await chat.send_message_stream("Draw a swatch.")
                    ]
                    assert replies[-1].response_id == "swatch-id"
                    assert (
                        replies[-1].usage_metadata
                        and replies[-1].usage_metadata.total_token_count == 11
                    )
                    assert (
                        replies[-1].candidates
                        and replies[-1].candidates[0].finish_reason
                        == types.FinishReason.STOP
                    )
                    parts = [
                        part
                        for turn in chat.get_history(curated=True)
                        if turn.role == "model"
                        for part in turn.parts or []
                    ]
                    assert [p.text for p in parts if p.text] == ["Swatch."]
                    assert parts[-1].inline_data and parts[-1].inline_data.data == png
            else:
                response = await http.post(
                    f"/v1beta/models/{model}:streamGenerateContent?alt=sse",
                    headers=_HEADERS,
                    json={"contents": [{"parts": [{"text": "Draw a swatch."}]}]},
                )
                assert response.status_code == 200

        assert chunks[0] == (b"\n\n", True) and chunks[-1] == (b"", False)
        events = [json.loads(b[6:]) for b, more in chunks[1:-1] if more]
        assert len(events) == (1 if buffered else 2)
        assert wire.native_parts(events) == [
            {"text": "Swatch."},
            {"inlineData": {"mimeType": "image/png", "data": encoded}},
        ]
        assert events[-1]["candidates"][0]["finishReason"] == "STOP"
        terminal_parts = events[-1]["candidates"][0]["content"]["parts"]
        assert bool(terminal_parts) == (sdk or buffered)
        terminal_size = len(chunks[-2][0]) - len(b"data: ")
        if sdk and not buffered:
            assert terminal_size > 4 * 1024 * 1024
        assert parsed_sizes == (
            [terminal_size] if terminal_parts and not tracked else []
        )
        runs.append(chunks)
    assert runs[0] == runs[1]


@pytest.mark.parametrize(
    ("change", "terminal_parses", "delivered"),
    [
        ("producer-finished", 0, True),
        ("equal-copy-then-original", 2, True),
        ("duplicate", 1, True),
        ("duplicate-prefix-drop-terminal", 0, False),
        ("reject", 0, False),
        ("block", 0, False),
    ],
)
async def test_exact_identity_after_outer_accept(
    monkeypatch, parsed_sizes, change, terminal_parses, delivered
):
    # The lookalike is real structured model data, not a terminal candidate field.
    prefix = service._content_frame(
        [{"functionCall": {"name": "palette", "args": {"finishReason": "STOP"}}}]
    )
    terminal = service._usage_payload(
        None, finish_reason="STOP", parts=[{"text": "swatch"}]
    )
    closed = False

    async def frames():
        nonlocal closed
        try:
            yield prefix
            record_result("success", finish_reason="STOP")
            yield terminal
        finally:
            closed = True

    prefix_bytes = service._encode_sse(prefix).encode()
    terminal_bytes = service._encode_sse(terminal).encode()
    accepted = []
    marker = object()
    scope = {
        "type": "http",
        "asgi": {"spec_version": "2.4"},
        "method": "POST",
        "path": _PATH,
        "headers": [],
        "state": {"unrelated": marker},
    }

    retained = []

    def check_disarmed():
        hook = retained[0]
        assert hook.__self__.pending is None
        late = memoryview(terminal_bytes).tobytes()
        assert hook(late) is late and hook.__self__.pending is None

    async def transformed(scope, receive, send):
        held = None
        hook = scope["state"][_MARK]
        retained.append(hook)

        async def rewrite(message):
            nonlocal held
            body = message.get("body")
            if body == terminal_bytes:
                # An unrelated earlier write may cross after the encoder ran.
                assert hook.__self__.pending is body
                await send({**message, "body": b"\n\n"})
                assert hook.__self__.pending is body
                if change == "producer-finished":
                    held = message
                    return
                if change == "duplicate-prefix-drop-terminal":
                    await send({**message, "body": prefix_bytes})
                    return
                if change == "equal-copy-then-original":
                    copied = memoryview(body).tobytes()
                    assert copied is not body
                    await send({**message, "body": copied})
                    check_disarmed()
                if change == "duplicate":
                    await send(message)
                    check_disarmed()
            elif body == b"" and held is not None:
                assert closed
                await send(held)
            try:
                await send(message)
            except (OSError, asyncio.CancelledError):
                check_disarmed()
                raise

        await service.GeminiStreamResponse(frames(), mark_native_terminal=hook)(
            scope, receive, rewrite
        )

    async def socket(message):
        if message["type"] != "http.response.body":
            return
        body = message["body"]
        if body == terminal_bytes:
            if change == "reject":
                raise OSError("unaccepted terminal")
            if change == "block":
                await asyncio.Event().wait()
        if not message.get("more_body", False):
            # Closing immediately after the previous accepted frame reveals
            # whether that frame alone committed the protocol result.
            raise OSError("client closed")
        accepted.append(body)

    monkeypatch.setattr(
        settings, "stream_send_timeout", 0.05 if change == "block" else 10
    )
    app = middleware.RequestMiddleware(transformed)
    persist = AsyncMock()
    monkeypatch.setattr(app, "_persist", persist)
    with pytest.raises((ClientDisconnect, OSError)):
        async with asyncio.timeout(3):
            await app(scope, AsyncMock(), socket)
    assert persist.await_args is not None
    record, _, observer, *_ = persist.await_args.args
    assert closed and app.active == 0 and scope["state"] == {"unrelated": marker}
    check_disarmed()
    assert observer.stream_terminal_sent is observer.response_delivered is delivered
    assert record["result"] == ("success" if delivered else "cancelled")
    assert record["finish_reason"] == ("STOP" if delivered else "")
    assert record["first_byte_ms"] is not None and observer.completed is False
    assert bool(accepted.count(terminal_bytes)) is delivered
    assert parsed_sizes.count(len(prefix_bytes) - 6) == (
        2 if change == "duplicate-prefix-drop-terminal" else 1
    )
    assert parsed_sizes.count(len(terminal_bytes) - 6) == terminal_parses


@pytest.mark.parametrize(
    "disconnect", [False, True], ids=["http-close", "receive-disconnect"]
)
async def test_dropped_body_released_before_history(
    monkeypatch, parsed_sizes, disconnect
):
    retained = []
    gone = asyncio.Event()
    first = True

    async def receive():
        nonlocal first
        if first:
            first = False
            return {"type": "http.request", "body": b"{}"}
        await gone.wait()
        return {"type": "http.disconnect"}

    async def dropped(scope, receive, send):
        await receive()
        await send(
            {
                "type": "http.response.start",
                "status": 200,
                "headers": [(b"content-type", b"text/event-stream")],
            }
        )
        hook = scope["state"][_MARK]
        retained.append(hook)
        hook(b"data: never forwarded\n\n")
        if disconnect:
            gone.set()
            await asyncio.Event().wait()
        else:
            await send({"type": "http.response.body", "body": b""})
            # Before this application even returns, not just before the next request.
            assert hook.__self__.pending is None

    scope = {
        "type": "http",
        "method": "POST",
        "path": _PATH,
        "headers": [],
        "state": {},
    }

    async def persist(record, context, observer, *_):
        assert _MARK not in scope["state"] and not observer.stream_terminal_sent
        (hook,) = retained
        assert hook.__self__.pending is None
        hook(b"data: late encoder\n\n")
        assert hook.__self__.pending is None
        assert record["result"] == ("cancelled" if disconnect else "success")

    app = middleware.RequestMiddleware(dropped)
    snapshot = AsyncMock(side_effect=persist)
    monkeypatch.setattr(app, "_persist", snapshot)
    async with asyncio.timeout(3):
        await app(scope, receive, AsyncMock())
    snapshot.assert_awaited_once()
    assert not parsed_sizes


@pytest.mark.parametrize(
    "partial", [False, True], ids=["retry-before-output", "error-after-output"]
)
async def test_retry_boundary_and_native_error(monkeypatch, parsed_sizes, partial):
    calls = 0

    async def events(**_kwargs):
        nonlocal calls
        calls += 1
        if calls == 1:
            if partial:
                yield "body", "partial"
            raise RequestError(503, "fixture unavailable")
        yield "body", "recovered"
        yield "finish_reason", "STOP"

    client = SimpleNamespace(stream_generate_content=events)
    monkeypatch.setitem(wire.app.dependency_overrides, get_client, lambda: client)
    monkeypatch.setattr(service, "ensure_active_account", AsyncMock())
    monkeypatch.setattr(service, "try_switch_account", AsyncMock(return_value=False))
    raw_sdk_headers = {
        **_HEADERS,
        "x-goog-api-client": "google-genai-sdk/1 gl-python/3.12",
    }
    async with httpx.AsyncClient(
        base_url="http://fixture.invalid", transport=httpx.ASGITransport(wire.app)
    ) as http:
        response = await http.post(
            _PATH,
            headers=raw_sdk_headers,
            json={"contents": [{"parts": [{"text": "go"}]}]},
        )
    assert response.status_code == 200
    frames = wire.sse_events(response.text)
    assert wire.native_parts(frames) == [
        {"text": "partial" if partial else "recovered"}
    ]
    if partial:
        assert (
            calls == 1
            and len(frames) == 2
            and "finishReason" not in frames[0]["candidates"][0]
        )
        assert (
            frames[-1]["error"]["code"] == 503
            and "fixture unavailable" in frames[-1]["error"]["message"]
        )
    else:
        assert (
            calls == 2
            and len(frames) == 1
            and frames[0]["candidates"][0]["finishReason"] == "STOP"
        )
    assert not parsed_sizes
