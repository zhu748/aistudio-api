"""A Responses item boundary retains its snapshot, not its previous SSE string."""

from unittest.mock import AsyncMock
from weakref import ref

import httpx
import pytest
import test_ordered_tool_routes as wire
from test_anti_truncation_variants import variant_config as variant_config

from aistudio_api.application.responses_service import _ResponsesStreamEmitter
from aistudio_api.config import settings
from aistudio_api.infrastructure.request_context import active_requests

wire_source = wire.wire_source


class _WireEvent(str):
    """Weak-referenceable copy of the actual encoded frame."""


def _item_events(thought):
    text, part = (
        ("reasoning_summary_text", "reasoning_summary_part")
        if thought
        else ("output_text", "content_part")
    )
    return [
        "response.output_item.added",
        f"response.{part}.added",
        f"response.{text}.delta",
        f"response.{text}.done",
        f"response.{part}.done",
        "response.output_item.done",
    ]


@pytest.mark.parametrize(
    "thought_first", [False, True], ids=["text-first", "thought-first"]
)
async def test_previous_boundary_encoding_released_before_next_encode(
    monkeypatch, variant_config, wire_source, thought_first
):
    first, second = "A green leaf 🌿.\n" * 320, "The leaf is green."
    parts = [
        wire.text(first, thought=thought_first),
        wire.text(second, thought=not thought_first),
    ]
    send = AsyncMock(return_value=(200, wire.wire(wire.chunk(parts, 1))))
    monkeypatch.setattr(wire_source, "send_request", send)
    monkeypatch.setattr(settings, "request_history", False)

    encode = _ResponsesStreamEmitter.sse
    previous: ref[_WireEvent] | None = None
    observations = []
    encoded_bytes = []

    def watch(emitter, kind, payload):
        nonlocal previous
        if previous is not None:
            # The inner sender consumed the string; its bytes may still be in flight.
            observations.append((kind, previous() is not None))
            previous = None
        event = encode(emitter, kind, payload)
        encoded_bytes.append(event.encode())
        if payload.get("output_index") == 0 and kind.endswith(".done"):
            event = _WireEvent(event)
            previous = ref(event)
        return event

    monkeypatch.setattr(_ResponsesStreamEmitter, "sse", watch)
    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app=wire.app), base_url="http://fixture.invalid"
    ) as client:
        response = await client.post(
            "/v1/responses",
            json={
                "model": "gemini-3.7-flash-at",
                "input": "Describe the leaf.",
                "stream": True,
            },
            headers={"x-anti-truncation": "0"},
        )

    send.assert_awaited_once()  # The -at route used the in-memory buffered response.
    assert response.status_code == 200
    assert response.content.replace(b": keepalive\n\n", b"") == b"".join(encoded_bytes)
    events = wire.sse_events(response.text)
    first_events, second_events = (
        _item_events(thought_first),
        _item_events(not thought_first),
    )
    assert [e["type"] for e in events] == [
        "response.created",
        "response.in_progress",
        *first_events,
        *second_events,
        "response.completed",
    ]
    assert [e["sequence_number"] for e in events] == list(range(len(events)))
    output = events[-1]["response"]["output"]
    assert output == [
        e["item"] for e in events if e["type"] == "response.output_item.done"
    ]
    for item, text, thought in zip(
        output, (first, second), (thought_first, not thought_first), strict=True
    ):
        assert item["summary" if thought else "content"][0]["text"] == text
    assert observations == [
        (kind, False) for kind in [*first_events[-2:], second_events[0]]
    ]
    assert not active_requests()
