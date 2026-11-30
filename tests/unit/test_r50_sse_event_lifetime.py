"""Keep protocol snapshots, not already-sent serializations, on a quiet stream."""

import asyncio
import gc
import json
from collections.abc import AsyncGenerator
from weakref import WeakValueDictionary

import pytest
from starlette.types import Message
from test_client_disconnect import _Client

from aistudio_api.api import routes_compat
from aistudio_api.api.app import app
from aistudio_api.api.dependencies import get_client
from aistudio_api.application.api_service_gemini import GeminiStreamResponse
from aistudio_api.application.compat_claude import _ClaudeStreamEmitter
from aistudio_api.application.responses_service import _ResponsesStreamEmitter
from aistudio_api.config import settings


class _WireEvent(str):
    """Weak-referenceable copy of the emitter's actual SSE string."""


@pytest.mark.parametrize("repeats", [1, 65536], ids=["small", "large"])
@pytest.mark.parametrize(
    ("protocol", "ending"),
    [
        ("claude", "eof"),
        ("claude", "disconnect"),
        ("responses", "eof"),
        ("responses", "disconnect"),
        ("responses", "error_frame"),
        ("responses", "exception"),
    ],
)
async def test_sent_event_released_before_next_read_or_close(
    monkeypatch, protocol, ending, repeats
):
    claude = protocol == "claude"
    if claude:
        text = "Blue" * repeats
        part = {"text": text}
        delta = "content_block_delta"
        prefix = ["message_start", "ping", "content_block_start", delta]
        tail = ["content_block_stop", "message_delta", "message_stop"]
    else:
        image = "QUJD" * repeats
        text = f"\n\n![image](data:image/png;base64,{image})"
        part = {"inlineData": {"mimeType": "image/png", "data": image}}
        delta = "response.output_text.delta"
        prefix = [
            "response.created",
            "response.in_progress",
            "response.output_item.added",
            "response.content_part.added",
            delta,
        ]
        tail = [
            "response.output_text.done",
            "response.content_part.done",
            "response.output_item.done",
            "response.completed" if ending == "eof" else "response.failed",
        ]
    if ending == "disconnect":
        tail = []

    # The delta and the lazy Responses close frames each carry the full text.
    # Observe their lifetimes without retaining either the string or its bytes.
    tracked = {delta} if claude else {delta, *tail}
    live = WeakValueDictionary[str, _WireEvent]()
    before_encode: dict[str, tuple[str, ...]] = {}
    emitter = _ClaudeStreamEmitter if claude else _ResponsesStreamEmitter
    encode = emitter.sse

    def watch(*args):
        kind = args[-2]
        if kind not in tracked:
            return encode(*args)
        before_encode[kind] = tuple(live)
        event = _WireEvent(encode(*args))
        live[kind] = event
        return event

    monkeypatch.setattr(emitter, "sse", staticmethod(watch) if claude else watch)
    parked, resume, quiet = asyncio.Event(), asyncio.Event(), asyncio.Event()
    closes = 0

    async def frames() -> AsyncGenerator[dict[str, object], None]:
        nonlocal closes
        try:
            # A usage-only frame may produce no adapter event.
            yield {"usageMetadata": {"promptTokenCount": 2}}
            yield {"candidates": [{"content": {"parts": [part]}}]}
            parked.set()
            await resume.wait()
            if ending == "exception":
                raise ValueError("fixture interrupted")
            if ending == "error_frame":
                yield {"error": {"code": 429, "message": "fixture busy"}}
            else:
                yield {"candidates": [{"finishReason": "STOP"}]}
        finally:
            closes += 1

    async def generate(*_args, **_kwargs):
        return GeminiStreamResponse(frames())

    monkeypatch.setattr(routes_compat, "handle_gemini_generate_content", generate)
    monkeypatch.setitem(app.dependency_overrides, get_client, object)
    monkeypatch.setattr(settings, "request_history", False)
    monkeypatch.setattr(settings, "stream_heartbeat_interval", 0.01)
    client = _Client(protocol, stream=True, spec_version="2.4")
    beats = 0
    http_complete = False
    seen = []
    quoted_text = json.dumps(text, ensure_ascii=False).encode()

    async def sink(message: Message) -> None:
        nonlocal beats, http_complete
        if message["type"] == "http.response.start":
            assert message["status"] == 200
            return
        body = message.get("body", b"")
        if body == b": keepalive\n\n":
            if parked.is_set() and seen[-1:] == [delta]:
                beats += 1
                if beats == 2:
                    quiet.set()
        elif body:
            header, data = body.split(b"\ndata: ", 1)
            assert header.startswith(b"event: ") and data.endswith(b"\n\n")
            kind = header[7:].decode()
            payload = json.loads(data)
            assert kind == payload["type"]
            if not claude:
                assert payload["sequence_number"] == len(seen)
            if kind in tracked:
                assert quoted_text in data
            if kind in ("response.completed", "response.failed"):
                assert payload["response"]["output"][0]["content"] == [
                    {"type": "output_text", "text": text, "annotations": []}
                ]
            if kind == "message_delta":
                assert payload["delta"] == {
                    "stop_reason": "end_turn",
                    "stop_sequence": None,
                }
            seen.append(kind)
        elif not message.get("more_body"):
            http_complete = True

    async with asyncio.timeout(5), asyncio.TaskGroup() as group:
        group.create_task(app(client.scope, client.receive, sink))
        await quiet.wait()
        gc.collect()
        idle = {kind: len(event) for kind, event in live.items()}
        if ending == "disconnect":
            client.disconnect.set()
        else:
            resume.set()

    assert seen == prefix + tail
    assert http_complete == (ending != "disconnect")
    assert closes == 1
    assert (idle, before_encode) == ({}, dict.fromkeys(tracked, ()))
