"""Treat native code and result IDs as opaque history data, not tool invocations."""

from __future__ import annotations

import json

import pytest
from google import genai
from google.genai import types
from test_compat_media_routes import _serialized_contents
from test_signed_part_roundtrip import HEADERS, MODEL, _native_parts, route as route

from aistudio_api.api.schemas import GeminiPart
from aistudio_api.application.chat_service import _assistant_prefix, _convert_part
from aistudio_api.infrastructure.gateway.model_turns import _digest, _digest_input
from aistudio_api.infrastructure.gateway.wire_codec import AistudioWireCodec
from aistudio_api.infrastructure.gateway.wire_spec import PartIndex
from aistudio_api.infrastructure.gateway.wire_types import AistudioContent, AistudioPart

_CODE, _OUTPUT = "# note", "recorded"
_IDS = (" note-e\u0301 ", "メモ/" + "x" * 256)


def _wire_part(first_slot: PartIndex, *records: object) -> list[object]:
    return [None] * first_slot + list(records)


def _records() -> list[list[object]]:
    code, result = PartIndex.EXECUTABLE_CODE, PartIndex.CODE_RESULT
    a, b = _IDS
    return [
        _wire_part(code, [1, _CODE, a]),
        _wire_part(code, [1, _CODE, b]),
        _wire_part(result, [1, _OUTPUT, b]),
        _wire_part(result, [1, _OUTPUT, a]),
    ]


@pytest.mark.parametrize("stream", [False, True], ids=["unary", "stream"])
async def test_stock_chat_replays_exact_code_and_result_ids(route, stream):
    # Independent raw response -> stock AsyncChat -> native request -> encoded body.
    # No tools, provider, or model-turn cache are involved in this round trip.
    sent = _serialized_contents(route)
    raw = _records()
    route.wire.reply(*(AistudioPart(raw_wire=p) for p in raw))
    async with genai.Client(
        api_key="fixture",
        http_options=types.HttpOptions(
            base_url="http://fixture.invalid",
            api_version="v1beta",
            httpx_async_client=route.raw,
            headers=HEADERS,
        ),
    ).aio as sdk:
        chat = sdk.chats.create(model=MODEL)
        if stream:
            replies = [r async for r in await chat.send_message_stream("Read notes.")]
        else:
            replies = [await chat.send_message("Read notes.")]
        parts = [p for r in replies for p in _native_parts(r)]
        history = chat.get_history(curated=True)
        assert [
            p for turn in history if turn.role == "model" for p in turn.parts or []
        ] == parts
        assert [p.executable_code.id for p in parts if p.executable_code] == list(_IDS)
        assert [
            p.code_execution_result.id for p in parts if p.code_execution_result
        ] == list(reversed(_IDS))

        route.wire.reply(AistudioPart(text="Done."))
        if stream:
            replies = [r async for r in await chat.send_message_stream("Continue.")]
        else:
            replies = [await chat.send_message("Continue.")]
        assert "".join(r.text or "" for r in replies) == "Done."

    assert len(sent) == 2
    assert sent[1] == [
        [[[None, "Read notes."]], "user"],
        [raw, "model"],
        [[[None, "Continue."]], "user"],
    ]


def test_raw_codec_keeps_independent_ids_and_two_field_payloads():
    codec = AistudioWireCodec()
    digests = set()
    for code_id, result_id in (_IDS, _IDS[::-1], (_IDS[0], None), (None, _IDS[1])):
        code = [1, _CODE, code_id] if code_id else [1, _CODE]
        result = [1, _OUTPUT, result_id] if result_id else [1, _OUTPUT]
        raw = _wire_part(PartIndex.EXECUTABLE_CODE, code, result)
        part = codec.decode_part(raw)
        assert part.executable_code == ("PYTHON", _CODE)
        assert part.code_execution_result == ("OUTCOME_OK", _OUTPUT)
        assert part.to_wire() == raw
        digest, _ = _digest("prior", True, [_digest_input(part)])
        assert (
            digest
            == _digest("prior", True, [_digest_input(AistudioPart(raw_wire=raw))])[0]
        )
        digests.add(digest)
    assert len(digests) == 4

    code_part, _, result_part, _ = map(codec.decode_part, _records())
    assert _assistant_prefix([AistudioContent("model", [code_part, result_part])]) == (
        "```python\n# note\n```\n```text\nrecorded\n```\n"
    )


@pytest.mark.parametrize("suffix", [[], [None], [""], [23]])
def test_raw_missing_or_nonstring_id_keeps_old_wire_and_digest(suffix):
    raw = _wire_part(
        PartIndex.EXECUTABLE_CODE,
        [1, _CODE, *suffix],
        [1, _OUTPUT, *suffix],
    )
    part = AistudioWireCodec().decode_part(raw)
    assert json.dumps(part.to_wire(), separators=(",", ":")) == (
        '[null,null,null,null,null,null,null,null,[1,"# note"],[1,"recorded"]]'
    )
    assert _digest("prior", True, [_digest_input(part)])[0] == (
        "2079773d083e19d47a919579a2ceb9defa3c54908fa21726a8fd97dfe8cf0d82"
    )


@pytest.mark.parametrize("record_id", ["", "note-A"])
@pytest.mark.parametrize(
    ("key", "fields", "index", "text"),
    [
        (
            "executableCode",
            {"language": "PYTHON", "code": _CODE},
            PartIndex.EXECUTABLE_CODE,
            _CODE,
        ),
        (
            "codeExecutionResult",
            {"outcome": "OUTCOME_OK", "output": _OUTPUT},
            PartIndex.CODE_RESULT,
            _OUTPUT,
        ),
    ],
)
def test_id_does_not_change_existing_marker_clear_rule(
    key, fields, index, text, record_id
):
    source = GeminiPart.model_validate(
        {key: {**fields, "id": record_id}, "thoughtSignature": "bm90ZQ=="}
    )
    (part,) = _convert_part(source)
    assert part.thought_signature is None
    expected = [1, text, record_id] if record_id else [1, text]
    assert part.to_wire() == _wire_part(index, expected)
