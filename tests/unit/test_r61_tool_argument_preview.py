"""Argument previews may rule out a complete object, never establish one."""

import json

import pytest
from test_ordered_tool_routes import (
    call,
    chunk,
    native_parts,
    request,
    text,
    wire,
    wire_source as wire_source,
)

from aistudio_api.application import stream_utils

ROWS = [{"day": day} for day in range(1, 13)]
ROW_SHARDS = [
    ('{"rows":[' if i == 0 else ",") + json.dumps(row, separators=(",", ":"))
    for i, row in enumerate(ROWS)
]


def _part(args, call_id=None):
    call = {"name": "preview", "args": args}
    if call_id is not None:
        call["id"] = call_id
    return {"functionCall": call}


def _feed(assembler, pieces, call_id=None):
    for piece in pieces:
        assert assembler.feed([_part(piece, call_id)]) == []


@pytest.mark.parametrize("call_id", [None, "agenda"])
def test_open_row_prefixes_do_not_redecode_the_growing_argument(monkeypatch, call_id):
    decodes = []
    decode = stream_utils._JSON_DECODER.decode

    def observed(raw):
        decodes.append(len(raw))
        return decode(raw)

    monkeypatch.setattr(stream_utils._JSON_DECODER, "decode", observed)
    assembler = stream_utils.ToolResponseAssembler()
    pieces = [*ROW_SHARDS, "]}"]
    _feed(assembler, pieces, call_id)
    if call_id is None:
        assert len(decodes) <= 3
        assert max(decodes, default=0) <= sum(map(len, pieces[:3]))
    else:
        assert decodes == []
    decodes.clear()
    assert assembler.finish("STOP") == ([_part({"rows": ROWS}, call_id)], "STOP")
    assert decodes == [sum(map(len, pieces))]


@pytest.mark.parametrize("replacement", ["cumulative", "object"])
def test_replacing_fragments_preserves_the_next_call_boundary(replacement):
    assembler = stream_utils.ToolResponseAssembler()
    _feed(assembler, ROW_SHARDS)
    if replacement == "cumulative":
        _feed(assembler, ["".join(ROW_SHARDS) + '],"day":"', "Fri", "day", '"}'])
        first = _part({"rows": ROWS, "day": "Friday"})
    else:
        # Promote to a stable ID so a new shard chain can replace the object.
        _feed(assembler, [{"rows": ROWS}, '{"day":"', "Fri", "day", '"}'], "agenda")
        first = _part({"day": "Friday"}, "agenda")
    _feed(assembler, ['{"day":', '"Monday"}'])
    assert assembler.finish("STOP") == ([first, _part({"day": "Monday"})], "STOP")


def test_balanced_invalid_preview_still_accepts_a_replacement():
    assembler = stream_utils.ToolResponseAssembler()
    _feed(assembler, [*ROW_SHARDS, '],"day":}'])
    # The braces balance but the value is missing: this is still a pending call.
    _feed(assembler, [{"day": "Monday"}], "agenda")
    assert assembler.finish("STOP") == ([_part({"day": "Monday"}, "agenda")], "STOP")


@pytest.mark.parametrize(
    ("prefix", "tail", "note"),
    [
        ("Type ", '{{{"}', "Type {{{"),
        ("Type " + "\\", '"{{{"}', 'Type "{{{'),
        ("Type ", r'{{{\"x\""}', 'Type {{{"x"'),
    ],
)
def test_tail_starting_inside_a_string_can_close_the_whole_object(prefix, tail, note):
    assembler = stream_utils.ToolResponseAssembler()
    _feed(assembler, [*ROW_SHARDS, '],"note":"' + prefix, tail])
    _feed(assembler, ['{"day":', '"Monday"}'])
    assert assembler.finish("STOP") == (
        [_part({"rows": ROWS, "note": note}), _part({"day": "Monday"})],
        "STOP",
    )


@pytest.mark.parametrize(("finish", "reason"), [(1, "STOP"), (2, "MAX_TOKENS")])
async def test_native_preview_keeps_quoted_braces_and_proofs_on_their_owners(
    wire_source, finish, reason
):
    first, second = "YWdlbmRh", "cm9vbQ=="
    note = 'Type } in "Drafts", then open C:\\工作\\'
    # Split the note at every character, including escaped quotes and backslashes.
    pieces = [*ROW_SHARDS, '],"note":', *json.dumps(note, ensure_ascii=False), "}"]
    wire_source.raw = wire(
        chunk([text("Calendar preview.")]),
        *(
            chunk([call("preview", piece, signature=first if i == 0 else None)])
            for i, piece in enumerate(pieces)
        ),
        chunk([call("preview", '{"room":', signature=second)]),
        chunk([call("preview", '"Cedar"}')], finish),
    )
    events = await request("native", True)
    assert events[-1]["candidates"][0]["finishReason"] == reason
    expected: list[dict[str, object]] = [{"text": "Calendar preview."}]
    if reason == "STOP":
        expected.extend(
            [
                {**_part({"rows": ROWS, "note": note}), "thoughtSignature": first},
                {**_part({"room": "Cedar"}), "thoughtSignature": second},
            ]
        )
    assert native_parts(events) == expected
