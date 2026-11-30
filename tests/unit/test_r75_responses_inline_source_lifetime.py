"""The streaming Markdown snapshot survives an idle gap; its raw image need not."""

import asyncio
import gc
import json
from unittest.mock import Mock
from weakref import ref

import pytest
import test_ordered_tool_routes as wire
from test_client_disconnect import _Client
from test_r57_lazy_responses_timeout import _png
from test_responses_failure_sdk import _arm_wire_deadline

from aistudio_api.application import api_service_gemini, responses_service
from aistudio_api.config import settings
from aistudio_api.infrastructure.gateway.wire_types import AistudioPart
from aistudio_api.infrastructure.request_context import active_requests

wire_source = wire.wire_source


class _Source(str):
    """Weak-referenceable stand-in for the decoded inlineData.data string."""


@pytest.mark.parametrize(
    "ending", ["stop", "error", "deadline", "disconnect", "text-only"]
)
async def test_only_markdown_is_needed_through_later_text_frames(
    monkeypatch, wire_source, ending
):
    monkeypatch.setattr(settings, "request_history", False)
    monkeypatch.setattr(settings, "stream_heartbeat_interval", 0.01)
    expire = _arm_wire_deadline(monkeypatch)
    trace = Mock()
    if ending == "stop":
        monkeypatch.setattr(responses_service, "get_signature_trace", lambda: trace)

    sources = []
    encode = api_service_gemini.encode_response_part

    def mark_source(part):
        fields = encode(part)
        if isinstance(inline := fields.get("inlineData"), dict):
            value = _Source(inline["data"])
            inline["data"] = value
            sources.append(ref(value))
        return fields

    monkeypatch.setattr(api_service_gemini, "encode_response_part", mark_source)
    words = ["Blue.", " 青."]
    deltas, rows = [], []
    signature = "c3dhdGNo"
    if ending != "text-only":
        png = _png(32)
        image = AistudioPart(
            inline_data=("image/png", png), thought_signature=signature
        )
        rows.append(wire.chunk([image.to_wire()]))
        deltas.append(f"\n\n![image](data:image/png;base64,{png})")
    rows.extend(wire.chunk([wire.text(word)]) for word in words)
    deltas.extend(words)
    parked, release, idle = asyncio.Event(), asyncio.Event(), asyncio.Event()
    closed = 0

    async def stream(**_kwargs):
        nonlocal closed
        try:
            yield "status", 200
            # Complete each wire row but keep the outer response open.
            yield "chunk", wire.wire(*rows)[:-2] + b","
            parked.set()
            await release.wait()
            if ending == "error":
                yield "error", "local palette source stopped"
            else:
                tail = [*wire.chunk([], 1), None, [6, 3, 9, 2]]
                yield "chunk", wire.wire(tail)[2:]
        finally:
            closed += 1

    monkeypatch.setattr(wire_source, "send_streaming_request", stream)
    client = _Client("responses", stream=True, spec_version="2.4")
    client.scope["headers"].append((b"x-anti-truncation", b"0"))
    accepted = []

    async def send(message):
        await client.send(message)
        body = message.get("body", b"")
        if body.startswith(b"event: response.output_text.delta\n"):
            accepted.append(json.loads(body.split(b"\ndata: ", 1)[1])["delta"])
        elif (
            body == b": keepalive\n\n"
            and parked.is_set()
            and accepted[-1:] == words[-1:]
        ):
            idle.set()

    async with asyncio.timeout(5), asyncio.TaskGroup() as group:
        task = group.create_task(wire.app(client.scope, client.receive, send))
        await idle.wait()
        assert not task.done() and closed == 0 and accepted == deltas
        cursor = client.scope["state"]["responses_accept_event"].__self__
        assert cursor.characters == len("".join(deltas))
        gc.collect()
        live_at_idle = [source() is not None for source in sources]
        if ending == "disconnect":
            client.disconnect.set()
        elif ending == "deadline":
            expire()
        else:
            release.set()

    assert closed == 1 and not active_requests()
    gc.collect()
    assert all(source() is None for source in sources)
    if ending == "stop":
        trace.record_client_out_drop.assert_called_once_with(
            carrier="inline_data",
            signature=signature,
            reason="inline_data_unrepresentable",
        )
    start, *bodies = client.messages
    assert start["status"] == 200
    events = wire.sse_events(b"".join(m["body"] for m in bodies).decode())
    assert [e["sequence_number"] for e in events] == list(range(len(events)))
    kinds = [
        "response.created",
        "response.in_progress",
        "response.output_item.added",
        "response.content_part.added",
        *(["response.output_text.delta"] * len(deltas)),
    ]
    if ending != "disconnect":
        status = "failed" if ending in ("error", "deadline") else "completed"
        kinds.extend(
            [
                "response.output_text.done",
                "response.content_part.done",
                "response.output_item.done",
                f"response.{status}",
            ]
        )
        done, part, item, terminal = events[-4:]
        assert done["text"] == "".join(deltas)
        assert part["part"] == {
            "type": "output_text",
            "text": done["text"],
            "annotations": [],
        }
        assert item["item"]["content"] == [part["part"]]
        assert "extra_content" not in item["item"]
        assert item["item"]["status"] == (
            "completed" if status == "completed" else "incomplete"
        )
        result = terminal["response"]
        assert result["status"] == status and result["output"] == [item["item"]]
        if status == "completed":
            assert result["usage"]["total_tokens"] == 9
            assert result["usage"]["input_tokens_details"]["cached_tokens"] == 2
        else:
            assert result["error"] == {
                "code": "server_error",
                "message": "Request exceeded total timeout"
                if ending == "deadline"
                else "Streaming request failed: local palette source stopped",
            }
    assert [e["type"] for e in events] == kinds
    assert [m.get("more_body", False) for m in bodies].count(False) == (
        ending != "disconnect"
    )
    assert live_at_idle == ([] if ending == "text-only" else [False])
