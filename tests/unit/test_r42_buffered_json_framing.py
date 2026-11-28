"""Buffered Gemini response framing is not part of the signed JSON document."""

import json
import sys
from json import scanner
from unittest.mock import Mock

import pytest
import test_ordered_tool_routes as wire
from test_r40_buffered_error_envelope import _generate

from aistudio_api.infrastructure.gateway import client
from aistudio_api.infrastructure.utils import common


@pytest.mark.parametrize(
    ("raw", "expected"),
    [
        ("\u2028\x1d\t", []),
        (")]}'\x1c", []),
        ("\u3000)]}'\x1c null \u2029", [None]),
        ('\xa0)]}\'\n {"title":"A\u2028B"}\x1e', [{"title": "A\u2028B"}]),
        ("{} invalid tail", []),
        ("{}\u2028[]", []),  # Only an actual LF separates fallback records.
        ("{}\r[]", []),
        ("\ufeff{}\n[]", [[]]),
        (")]}'\n{bad}\n1\r\n{} trailing\n \xa0[2]\u2028\n", [1, [2]]),
        (")]}'\n[\n  null,\n  true\n]\n false", [True, False]),
    ],
)
def test_whole_document_or_lf_recovery(raw, expected):
    assert common.extract_outer_json(raw) == expected


def test_stdlib_numeric_behavior_is_not_changed():
    raw = "[NaN,Infinity,-Infinity]"
    assert json.dumps(common.extract_outer_json(")]}'\n" + raw)) == json.dumps(
        [json.loads(raw)]
    )

    limit = sys.get_int_max_str_digits()
    if 0 < limit < 20000:
        number = "1" * (limit + 1)
        with pytest.raises(ValueError) as legacy:
            json.loads(number)
        for prefix in (")]}'\n", "{bad}\n"):
            with pytest.raises(ValueError) as actual:
                common.extract_outer_json(prefix + number)
            assert actual.value.args == legacy.value.args


def test_recursion_acceptance_and_errors_match_json_loads(monkeypatch):
    # Force the stdlib Python scanner so the limit depends on Python frame depth
    # on all supported CPython versions, including those with a C stack guard.
    monkeypatch.setattr(scanner, "make_scanner", vars(scanner)["py_make_scanner"])
    decoder = json.JSONDecoder()
    monkeypatch.setattr(json, "_default_decoder", decoder)
    monkeypatch.setattr(common, "_OUTER_JSON_DECODER", decoder)

    def legacy(raw):
        return [json.loads(raw.strip().removeprefix(")]}'").lstrip())]

    def outcome(parse, depth):
        raw = ")]}'\n" + '{"key":[' * depth + "1" + "]}" * depth + "\u2028"
        try:
            parse(raw)
        except RecursionError as exc:
            return exc.args
        return None

    lo, hi = 0, sys.getrecursionlimit()
    while lo + 1 < hi:
        mid = (lo + hi) // 2
        if outcome(legacy, mid) is None:
            lo = mid
        else:
            hi = mid
    assert outcome(legacy, lo) is None and outcome(legacy, hi) is not None
    for depth in (lo, hi, hi + 1):
        assert outcome(common.extract_outer_json, depth) == outcome(legacy, depth)


@pytest.mark.parametrize("ndjson", [False, True])
async def test_buffered_client_preserves_signed_parts_and_capture(monkeypatch, ndjson):
    thought = wire.text("why", thought=True, signature="opaque-thought")
    text = wire.text("answer", signature="opaque-text")
    call = wire.call("example", {"x": False}, "fixture-id", signature="opaque-call")
    rows = [
        wire.chunk([thought, text]),
        [
            *wire.chunk([call], 1),
            None,
            [7, 8, 15],
            None,
            None,
            None,
            None,
            "r_fixture42",
        ],
    ]
    doc = "\r\n".join(map(json.dumps, rows)) if ndjson else json.dumps([rows])
    prefix = "\x1c)]}'\u00a0\n"
    raw = prefix + doc + "\u2028"
    trace = Mock()
    monkeypatch.setattr(client, "get_signature_trace", lambda: trace)
    request, source, turn = _generate(raw.encode())

    # A whole document should be decoded from the original wire buffer + offset,
    # not from a body-sized slice. No timing or allocator assumptions are needed.
    buffers = []
    original = json.JSONDecoder.raw_decode

    def record(decoder, s, idx=0):
        buffers.append((s, idx))
        return original(decoder, s, idx)

    monkeypatch.setattr(json.JSONDecoder, "raw_decode", record)
    output = await request
    assert output.raw_response == raw
    if not ndjson:
        assert len(buffers) == 1
        assert buffers[0][0] is output.raw_response and buffers[0][1] == len(prefix)
    ordered = output.candidates[0].ordered_parts
    assert ordered is not None
    assert [p.thought_signature for p in ordered] == [
        "opaque-thought",
        "opaque-text",
        "opaque-call",
    ]
    assert [p.wire_chunk for p in ordered] == [0, 0, 1]
    assert (output.thinking, output.text, output.response_id) == (
        "why",
        "answer",
        "r_fixture42",
    )
    assert output.usage["total_tokens"] == 15
    assert output.function_calls[0]["args"] == {"x": False}
    trace.record_upstream_in_parts.assert_called_once_with(ordered)
    turn.capture.return_value.add.assert_called_once_with(
        [thought, text, call], "r_fixture42"
    )
    turn.capture.return_value.finish.assert_called_once_with(1)
    source.send_request.assert_awaited_once()
