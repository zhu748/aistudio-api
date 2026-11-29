"""A Responses deadline closes only the accepted output, one physical write at a time."""

import asyncio
import base64
import gc
import json
import struct
import zlib
from collections.abc import AsyncGenerator
from contextlib import aclosing
from weakref import WeakSet, WeakValueDictionary, ref

import pytest
from test_client_disconnect import _Client
from test_responses_failure_sdk import _arm_wire_deadline

from aistudio_api.api import routes_compat
from aistudio_api.api.app import app
from aistudio_api.api.dependencies import get_client
from aistudio_api.api.request_middleware import RequestMiddleware
from aistudio_api.application.api_service_gemini import GeminiStreamResponse
from aistudio_api.application.responses_delivery import ResponsesStreamDelivery
from aistudio_api.application.responses_service import (
    _ResponsesStreamEmitter,
    responses_stream_adapter,
)
from aistudio_api.config import settings

_PREFIX = [
    "response.created",
    "response.in_progress",
    "response.output_item.added",
    "response.content_part.added",
    "response.output_text.delta",
]
_CLOSE = [
    "response.output_text.done",
    "response.content_part.done",
    "response.output_item.done",
    "response.failed",
]
_TAGS = {"batch": "green", "label": " 東京 🌿 "}


def _png(side):
    def chunk(tag, data):
        return (
            struct.pack(">I", len(data))
            + tag
            + data
            + struct.pack(">I", zlib.crc32(tag + data))
        )

    row = b"\0" + b"\x41\x80\xc0" * side
    png = (
        b"\x89PNG\r\n\x1a\n"
        + chunk(b"IHDR", struct.pack(">IIBBBBB", side, side, 8, 2, 0, 0, 0))
        + chunk(b"IDAT", zlib.compress(row * side, level=0))
        + chunk(b"IEND", b"")
    )
    return base64.b64encode(png).decode("ascii")


def _watch_recovery(monkeypatch):
    class WireEvent(str):
        pass

    live = WeakValueDictionary()
    owners = WeakSet()
    before = []
    encode = _ResponsesStreamEmitter.sse

    def watch(emitter, kind, payload):
        if emitter.delivery is not None:  # ordinary producer, not the recovery copy
            return encode(emitter, kind, payload)
        owners.add(emitter)
        before.append((kind, tuple(live)))
        event = WireEvent(encode(emitter, kind, payload))
        live[kind] = event
        return event

    monkeypatch.setattr(_ResponsesStreamEmitter, "sse", watch)
    return before, live, owners


@pytest.mark.parametrize("side", [32, 512])
@pytest.mark.parametrize("ending", ["sent", "cancel", "reject", "already-claimed"])
async def test_recovery_serializes_only_the_current_asgi_write(
    monkeypatch, side, ending
):
    expire = _arm_wire_deadline(monkeypatch)
    before, live, owners = _watch_recovery(monkeypatch)
    image = _png(side)
    text = f"\n\n![image](data:image/png;base64,{image})"
    closed = 0

    async def frames() -> AsyncGenerator[dict[str, object], None]:
        nonlocal closed
        try:
            part = {"inlineData": {"mimeType": "image/png", "data": image}}
            yield {"candidates": [{"content": {"parts": [part]}}]}
            await asyncio.Event().wait()
        finally:
            closed += 1

    async def generate(*args, **kwargs):
        return GeminiStreamResponse(frames())

    monkeypatch.setattr(routes_compat, "handle_gemini_generate_content", generate)
    monkeypatch.setitem(app.dependency_overrides, get_client, object)
    monkeypatch.setattr(settings, "request_history", False)
    monkeypatch.setattr(settings, "stream_heartbeat_interval", 10)
    client = _Client("responses", stream=True, spec_version="2.4")
    request = {
        "model": "fixture",
        "input": "A swatch.",
        "metadata": _TAGS,
        "stream": True,
    }
    client._body_parts = [json.dumps(request).encode()]
    during_finalization = []
    persist = RequestMiddleware._persist

    async def inspect_finalizer(*args):
        during_finalization.append((tuple(live), len(owners)))
        await persist(*args)

    monkeypatch.setattr(RequestMiddleware, "_persist", staticmethod(inspect_finalizer))
    blocked, resume = asyncio.Event(), asyncio.Event()
    accepted = []
    snapshots = []
    item = {}

    async def sink(message):
        if message["type"] == "http.response.start":
            assert message["status"] == 200
            return
        body = message["body"]
        more = message.get("more_body", False)
        if body == b": keepalive\n\n":
            assert more and not accepted
            return
        if not body:
            accepted.append(("", more))
            return
        header, data = body.split(b"\ndata: ", 1)
        event = json.loads(data)
        kind = event["type"]
        assert header == f"event: {kind}".encode() and data.endswith(b"\n\n")
        assert event["sequence_number"] == len(accepted)
        if "response" in event:
            response = event["response"]
            assert response["metadata"] == _TAGS and response["model"] == "fixture"
            snapshots.append((response["id"], response["created_at"]))
        if kind == _PREFIX[-1]:
            assert event["delta"] == text
            if ending == "already-claimed":
                # Discard the recovery without consuming it. The outer handler
                # must get [] on its second claim and only close the HTTP body.
                client.scope["state"]["stream_failure"]("already claimed")
            expire()
        elif kind == _CLOSE[0]:
            assert event["text"] == text
            blocked.set()
            await resume.wait()
            if ending == "reject":
                raise OSError("fixture write rejected")
        elif kind == _CLOSE[1]:
            assert event["part"] == {
                "type": "output_text",
                "text": text,
                "annotations": [],
            }
        elif kind == _CLOSE[2]:
            item.update(event["item"])
            assert item["content"][0]["text"] == text and item["status"] == "incomplete"
        elif kind == _CLOSE[3]:
            response = event["response"]
            assert response["status"] == "failed" and response["output"] == [item]
            assert response["error"] == {
                "code": "server_error",
                "message": "Request exceeded total timeout",
            }
        accepted.append((kind, more))

    async def run():
        try:
            await app(client.scope, client.receive, sink)
        except asyncio.CancelledError:
            return "cancel"
        except OSError as exc:
            assert str(exc) == "fixture write rejected"
            return "reject"
        return "sent"

    async with asyncio.timeout(5), asyncio.TaskGroup() as group:
        task = group.create_task(run())
        if ending != "already-claimed":
            await blocked.wait()
            # Only the physical bytes being written remain, not the SSE string.
            assert before == [(_CLOSE[0], ())] and not live
            if ending == "cancel":
                task.cancel()
            else:
                resume.set()

    assert closed == 1 and len(set(snapshots)) == 1
    expected = [(kind, True) for kind in _PREFIX]
    if ending == "sent":
        expected.extend((kind, kind != "response.failed") for kind in _CLOSE)
        encoded = _CLOSE
    elif ending == "already-claimed":
        expected.append(("", False))
        encoded = []
    else:
        encoded = _CLOSE[:1]
    assert accepted == expected
    assert task.result() == ("sent" if ending == "already-claimed" else ending)
    assert before == [(kind, ()) for kind in encoded]
    assert during_finalization == [((), 0)]
    gc.collect()
    assert not live and "stream_failure" not in client.scope["state"]


@pytest.mark.parametrize("accepted", [0, 5], ids=["before-created", "after-delta"])
@pytest.mark.parametrize("already_failed", [False, True])
async def test_unconsumed_claim_freezes_only_the_accepted_prefix(
    monkeypatch, accepted, already_failed
):
    before, _, _ = _watch_recovery(monkeypatch)
    cursor = ResponsesStreamDelivery()
    handlers = []
    tags = _TAGS.copy()

    async def source():
        for text in ("Blue.", " Not delivered."):
            yield {"candidates": [{"content": {"parts": [{"text": text}]}}]}
        yield {"error": {"code": 429, "message": "source busy"}}

    stream = responses_stream_adapter(
        source(),
        requested_model="fixture",
        delivery=cursor,
        register_failure=handlers.append,
        metadata=tags,
    )
    async with aclosing(stream):
        prefix = [await anext(stream) for _ in _PREFIX]
        for chunk in prefix[:accepted]:
            cursor.accept(chunk.encode())
        future = [chunk async for chunk in stream] if already_failed else []
        producer = ref(handlers[0].__self__)
        recovery = handlers[0]("deadline")
        assert before == []  # no serialization until requested, not even created
        assert handlers[0]("again") == []
        handlers.clear()
        tags.clear()
        if not already_failed:
            future = [chunk async for chunk in stream]
        assert "rate_limit_exceeded" in future[-1]
        for chunk in future:
            cursor.accept(chunk.encode())
        assert cursor.sequence == accepted - 1

    assert producer() is None
    events = [json.loads(frame.split("\ndata: ", 1)[1]) for frame in recovery]
    assert list(recovery) == []
    kinds = _CLOSE if accepted else ["response.created", "response.failed"]
    assert [e["type"] for e in events] == kinds
    assert [e["sequence_number"] for e in events] == list(
        range(accepted, accepted + len(kinds))
    )
    created = json.loads(prefix[0].split("\ndata: ", 1)[1])["response"]
    for event in events:
        if "response" in event:
            for field in ("id", "created_at", "model", "metadata"):
                assert event["response"][field] == created[field]
    failed = events[-1]["response"]
    assert failed["error"] == {"code": "server_error", "message": "deadline"}
    if accepted:
        assert events[0]["text"] == "Blue."
        assert failed["output"] == [events[-2]["item"]]
        assert failed["output"][0]["content"][0]["text"] == "Blue."
    else:
        assert failed["output"] == []
