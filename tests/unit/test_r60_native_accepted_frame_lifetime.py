"""An idle native stream owns unsent SDK Parts, not already accepted image Parts."""

import asyncio
import gc
from weakref import ref

import pytest
import test_ordered_tool_routes as wire
from test_client_disconnect import _Client
from test_compat_media_routes import _PNG

from aistudio_api.application import api_service_gemini as service
from aistudio_api.config import settings
from aistudio_api.infrastructure.gateway.wire_types import AistudioPart

wire_source = wire.wire_source


class _WatchedPart(dict[str, object]):
    __slots__ = ("__weakref__",)


@pytest.mark.parametrize("mode", ["plain", "sdk-prefix", "sdk-tail"])
@pytest.mark.parametrize("ending", ["stop", "error"])
async def test_native_image_lifetime_between_content_writes(
    monkeypatch, wire_source, mode, ending
):
    # Observe the real output Part without retaining it or copying its image.
    render = service.encode_response_part
    refs = []

    def watch(part):
        fields = render(part)
        if "inlineData" in fields:
            fields = _WatchedPart(fields)
            refs.append(ref(fields))
        return fields

    monkeypatch.setattr(service, "encode_response_part", watch)
    monkeypatch.setattr(settings, "request_history", False)
    monkeypatch.setattr(settings, "stream_heartbeat_interval", 0.01)
    image = AistudioPart(inline_data=("image/png", _PNG["A"])).to_wire()
    parts = [image, wire.text("blue pixel")]
    expected = [
        {"inlineData": {"mimeType": "image/png", "data": _PNG["A"]}},
        {"text": "blue pixel"},
    ]
    if mode == "sdk-tail":
        parts.reverse()
        expected.reverse()

    reading, finish = asyncio.Event(), asyncio.Event()
    response_id = "pixel-id"

    async def source(**_kwargs):
        yield "status", 200
        yield (
            "chunk",
            wire.wire(wire.chunk(parts), [None] * 7 + [response_id])[:-2] + b",",
        )
        # The metadata-only row has now been consumed without another content frame.
        reading.set()
        await finish.wait()
        if ending == "error":
            yield "error", "fixture closed"
        else:
            yield "chunk", wire.wire(wire.chunk([], 1))[2:]

    monkeypatch.setattr(wire_source, "send_streaming_request", source)
    client = _Client("gemini", stream=True, spec_version="2.4")
    client.scope["headers"].append((b"x-anti-truncation", b"0"))
    if mode != "plain":
        client.scope["headers"].append(
            (b"x-goog-api-client", b"google-genai-sdk/1 gl-python/3.12")
        )

    writes = []
    beats = 0
    idle = None

    async def accept(message):
        nonlocal beats, idle
        body = message.get("body", b"")
        if body.startswith(b"data: "):
            writes.append(body)
        elif body == b"\n\n" and reading.is_set():
            beats += 1
            if beats == 2:
                # The outer ASGI sink accepted the prefix and moved on. Only
                # an image held for a future SDK terminal should still be live.
                (image_part,) = refs
                gc.collect()
                idle = len(writes), image_part() is not None
                finish.set()

    async with asyncio.timeout(3):
        await wire.app(client.scope, client.receive, accept)
    assert idle == (1, mode == "sdk-tail")
    gc.collect()
    assert refs[0]() is None

    prefix, tail = (expected, []) if mode == "plain" else (expected[:-1], expected[-1:])
    model = f"models/{wire.MODEL}"
    frames = [service._content_frame(prefix, model_version=model)]
    if ending == "stop":
        frames.append(
            service._usage_payload(
                None,
                finish_reason="STOP",
                model_version=model,
                response_id=response_id,
                parts=tail,
            )
        )
    else:
        if tail:
            frames.append(service._content_frame(tail, model_version=model))
        frames.append(
            {
                "error": {
                    "code": 502,
                    "message": "Streaming request failed: fixture closed",
                    "status": "UNAVAILABLE",
                }
            }
        )
    assert writes == [service._encode_sse(frame).encode() for frame in frames]
