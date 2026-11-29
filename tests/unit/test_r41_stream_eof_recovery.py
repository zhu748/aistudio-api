"""Truncated text is cheap to recover, but repaired chunks are never terminal."""

import json
from unittest.mock import Mock

import pytest
import test_ordered_tool_routes as routes

from aistudio_api.config import settings
from aistudio_api.infrastructure.gateway import stream_parser as parser_module
from aistudio_api.infrastructure.gateway.model_turns import (
    ModelTurnContext,
    ModelTurnHistory,
)
from aistudio_api.infrastructure.gateway.wire_parser import parse_response_chunk

wire_source = routes.wire_source


def _open_text(text: str) -> str:
    wire = routes.wire(routes.chunk([routes.text(text + "END_MARKER")])).decode()
    return wire[: wire.index("END_MARKER")]


def test_normal_open_string_skips_per_character_repair(monkeypatch):
    def no_repair(_fragment):
        pytest.fail("ordinary open string unexpectedly needed generic repair")

    monkeypatch.setattr(parser_module, "_repair_truncated_json", no_repair)
    text = '中🙂"\\\n' * 8192 + "tail"
    wire = _open_text(text)
    parser = parser_module.IncrementalJSONStreamParser()
    for offset in range(0, len(wire), 257):
        assert not list(parser.feed(wire[offset : offset + 257]))
    (chunk,) = parser.finish()
    assert parse_response_chunk(chunk).text == text
    assert not list(parser.finish())


@pytest.mark.parametrize(
    ("outer", "tail", "expected"),
    [
        ("[[", "\\", "prefix"),
        ("[[", r"\u12", "prefix"),
        ("[[", "\ttext", "prefix\ttext"),
        ('[{"other":[', "text", "prefixtext"),
    ],
)
def test_ambiguous_or_nonstandard_shape_still_uses_exact_fragment(
    monkeypatch, outer, tail, expected
):
    fragment = _open_text("prefix")[2:] + tail
    repair = Mock(wraps=parser_module._repair_truncated_json)
    monkeypatch.setattr(parser_module, "_repair_truncated_json", repair)
    parser = parser_module.IncrementalJSONStreamParser()
    assert not list(parser.feed(outer + fragment))
    (chunk,) = parser.finish()
    repair.assert_called_once_with(fragment)
    assert parse_response_chunk(chunk).text == expected


@pytest.mark.parametrize("protocol", routes.PROTOCOLS)
@pytest.mark.parametrize("cut_after", [b"Valu", b"Rml4dHVy", b"Trai", None])
async def test_truncated_tool_is_neither_published_nor_stored(
    wire_source, monkeypatch, protocol, cut_after
):
    monkeypatch.setattr(settings, "request_history", False)
    history = ModelTurnHistory()
    store = Mock()
    monkeypatch.setattr(history, "store", store)
    prepared = routes.app.dependency_overrides[routes.get_client]().prepare_request
    prepared.return_value.model_turn = ModelTurnContext(history, "scope", "prefix")
    signature = "Rml4dHVyZS1zaWduYXR1cmU="
    raw = routes.wire(
        routes.chunk(
            [
                routes.text("Kept text."),
                routes.call(
                    "lookup", {"key": "Value"}, "call-fixture", signature=signature
                ),
                routes.text("Trailing."),
            ],
            1,
        )
    )
    wire_source.raw = (
        raw if cut_after is None else raw[: raw.index(cut_after) + len(cut_after)]
    )
    events = await routes.request(protocol, True)
    assert "Kept text." in str(events)
    calls = routes.tool_calls(protocol, True, events)
    if cut_after is None:
        assert [call["id"] for call in calls] == ["call-fixture"]
        assert signature in json.dumps(events)
        store.assert_called_once()
        return
    assert not calls
    assert "Rml4dHVy" not in json.dumps(events)
    store.assert_not_called()
    if protocol == "native":
        assert [
            c["finishReason"]
            for e in events
            for c in e["candidates"]
            if "finishReason" in c
        ] == ["OTHER"]
    elif protocol == "responses":
        assert events[-1]["response"]["status"] == "incomplete"
    elif protocol == "chat":
        assert events[-1]["choices"][0]["finish_reason"] == "length"
    else:
        assert [
            e["delta"]["stop_reason"] for e in events if e["type"] == "message_delta"
        ] == ["max_tokens"]
