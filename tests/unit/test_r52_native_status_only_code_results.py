"""A completed code result can contain an outcome but no stdout or stderr."""

from __future__ import annotations

from unittest.mock import Mock

import anthropic
import openai
import pytest
from google import genai
from google.genai import types
from test_compat_media_routes import _client_options, _serialized_contents
from test_signed_part_roundtrip import (
    HEADERS,
    MODEL,
    _claude_sdk_turn,
    _native_parts,
    route as route,
    turn_params,
)

from aistudio_api.api.responses import encode_response_part
from aistudio_api.api.schemas import GeminiPart
from aistudio_api.application.chat_service import _assistant_prefix, _convert_part
from aistudio_api.domain.models import ResponsePart
from aistudio_api.infrastructure.gateway.model_turns import ModelTurnHistory
from aistudio_api.infrastructure.gateway.wire_codec import AistudioWireCodec
from aistudio_api.infrastructure.gateway.wire_spec import PartIndex
from aistudio_api.infrastructure.gateway.wire_types import AistudioContent, AistudioPart

_DEADLINE = "OUTCOME_DEADLINE_EXCEEDED"
_ID = " record-e\u0301/備忘 "
_MARKER = "bm90ZQ=="


def _wire(record: object, marker: str | None = None) -> list[object]:
    part: list[object] = [None] * PartIndex.CODE_RESULT
    part.append(record)
    if marker is not None:
        part.extend([None] * (PartIndex.THOUGHT_SIGNATURE - len(part)) + [marker])
    return part


def _sdk(route):
    return genai.Client(
        api_key="fixture",
        http_options=types.HttpOptions(
            base_url="http://fixture.invalid",
            api_version="v1beta",
            httpx_async_client=route.raw,
            headers=HEADERS,
        ),
    ).aio


async def _send(chat, message, stream):
    if stream:
        return [frame async for frame in await chat.send_message_stream(message)]
    return [await chat.send_message(message)]


@pytest.mark.parametrize("stream", [False, True], ids=["unary", "live"])
@pytest.mark.parametrize(
    ("record", "expected"),
    [
        ([3], {"outcome": _DEADLINE}),
        ([3, None, _ID], {"outcome": _DEADLINE, "id": _ID}),
        ([3, ""], {"outcome": _DEADLINE, "output": ""}),
        (
            [2, "partial", _ID],
            {"outcome": "OUTCOME_FAILED", "output": "partial", "id": _ID},
        ),
    ],
)
async def test_result_only_terminal_is_kept_by_stock_chat(
    route, monkeypatch, stream, record, expected
):
    sent = _serialized_contents(route)
    unary = Mock(wraps=route.wire.send_request)
    live = Mock(wraps=route.wire.send_streaming_request)
    monkeypatch.setattr(route.wire, "send_request", unary)
    monkeypatch.setattr(route.wire, "send_streaming_request", live)
    raw = _wire(record)
    assert encode_response_part(ResponsePart(code_execution_result=record)) == {
        "codeExecutionResult": expected
    }
    decoded = AistudioWireCodec().decode_part(raw)
    assert decoded.code_execution_result == (
        expected["outcome"],
        expected.get("output"),
    )
    assert decoded.to_wire() == raw
    route.wire.reply(AistudioPart(raw_wire=raw))
    async with _sdk(route) as sdk:
        chat = sdk.chats.create(model=MODEL)
        replies = await _send(chat, "Read the record.", stream)
        (part,) = [p for r in replies for p in _native_parts(r)]
        assert part.model_dump(mode="json", by_alias=True, exclude_none=True) == {
            "codeExecutionResult": expected
        }
        assert [
            c.finish_reason
            for r in replies
            for c in r.candidates or []
            if c.finish_reason
        ] == [types.FinishReason.STOP]
        assert chat.get_history(curated=True)[-1] == types.Content(
            role="model", parts=[part]
        )
        route.wire.reply(AistudioPart(text="Done."))
        replies = await _send(chat, "Continue.", stream)
        assert "".join(r.text or "" for r in replies) == "Done."
    assert (unary.call_count, live.call_count) == ((0, 2) if stream else (2, 0))
    assert len(sent) == 2
    assert sent[1] == [
        [[[None, "Read the record."]], "user"],
        [[raw], "model"],
        [[[None, "Continue."]], "user"],
    ]


@pytest.mark.parametrize("stream", [False, True], ids=["unary", "live"])
async def test_stock_typed_cold_history_dispatches_the_exact_records(route, stream):
    sent = _serialized_contents(route)
    results = [
        types.CodeExecutionResult(outcome=types.Outcome.OUTCOME_OK),
        types.CodeExecutionResult(outcome=types.Outcome.OUTCOME_FAILED, id=_ID),
        types.CodeExecutionResult(outcome=types.Outcome.OUTCOME_DEADLINE_EXCEEDED),
        types.CodeExecutionResult(outcome=types.Outcome.OUTCOME_OK, output=""),
    ]
    history: list[types.ContentOrDict] = [
        types.Content(role="user", parts=[types.Part(text="A note.")]),
        types.Content(
            role="model", parts=[types.Part(code_execution_result=r) for r in results]
        ),
    ]
    route.wire.reply(AistudioPart(text="Done."))
    async with _sdk(route) as sdk:
        replies = await _send(
            sdk.chats.create(model=MODEL, history=history), "Next.", stream
        )
    assert "".join(r.text or "" for r in replies) == "Done."
    (dispatched,) = sent
    assert dispatched[1] == [
        [_wire(r) for r in ([1], [2, None, _ID], [3], [1, ""])],
        "model",
    ]


async def test_invalid_absence_still_rejected_before_dispatch(route):
    sent = _serialized_contents(route)
    for fields in (
        {"codeExecutionResult": {"outcome": "OUTCOME_UNSPECIFIED"}},
        {"codeExecutionResult": {"outcome": "UNKNOWN", "output": None}},
        {"codeExecutionResult": {"id": _ID}},
        {"executableCode": {"language": "PYTHON"}},
    ):
        r = await route.raw.post(
            f"/v1beta/models/{MODEL}:generateContent",
            json={"contents": [{"parts": [fields]}]},
        )
        assert r.status_code == 422
        assert not sent


def test_only_known_actual_result_tags_allow_missing_output():
    codec = AistudioWireCodec()
    for tag in (0, 4, True, 1.0, "1", None):
        assert encode_response_part(ResponsePart(code_execution_result=[tag])) == {}
        assert codec.decode_part(_wire([tag])).code_execution_result is None
    for malformed in (
        [3, None, 17],
        [3, None, None],
        [3, None, ""],
        [3, None, _ID, "extra"],
    ):
        assert encode_response_part(ResponsePart(code_execution_result=malformed)) == {}
        assert codec.decode_part(_wire(malformed)).code_execution_result != (
            _DEADLINE,
            None,
        )
    assert encode_response_part(ResponsePart(executable_code=[1])) == {}
    # Present output still has the old unspecified/fallback rendering.
    assert encode_response_part(ResponsePart(code_execution_result=[0, ""])) == {
        "codeExecutionResult": {"outcome": "OUTCOME_UNSPECIFIED", "output": ""}
    }


def test_prefix_and_cold_marker_distinguish_absence_from_empty_text():
    for fields, marker, prefix in (
        ({}, None, ""),
        ({"output": None}, None, ""),
        ({"id": _ID}, None, ""),
        ({"output": ""}, _MARKER, "```text\n\n```\n"),
        ({"output": "", "id": _ID}, None, "```text\n\n```\n"),
    ):
        source = GeminiPart.model_validate(
            {
                "codeExecutionResult": {"outcome": _DEADLINE, **fields},
                "thoughtSignature": _MARKER,
            }
        )
        (part,) = _convert_part(source)
        assert part.thought_signature == marker
        assert _assistant_prefix([AistudioContent("model", [part])]) == prefix


@pytest.mark.parametrize(
    ("record", "echo", "match"),
    [
        ([3], {}, True),
        ([3, None, _ID], {"id": _ID}, True),
        ([3, None], {}, False),
        ([3, None, 17], {}, False),
        ([3, None, _ID, "extra"], {"id": _ID}, False),
        ([3, ""], {}, False),
        ([3, None, _ID], {"id": "different"}, False),
    ],
)
def test_only_an_exact_capture_can_restore_a_status_only_marker(record, echo, match):
    history = ModelTurnHistory()
    raw = _wire(record, _MARKER)
    before = AistudioContent.from_user_prompt("A note.")
    _, _, context = history.prepare("scope", [before])
    assert context is not None
    capture = context.capture()
    capture.add([raw])
    capture.finish(1)
    source = GeminiPart.model_validate(
        {"codeExecutionResult": {"outcome": _DEADLINE, **echo}}
    )
    model = AistudioContent("model", _convert_part(source))
    after, _, _ = history.prepare(
        "scope", [before, model, AistudioContent.from_user_prompt("Next.")]
    )
    replay = after[1].parts[0]
    assert replay.to_wire() == (raw if match else model.parts[0].to_wire())
    assert (replay.raw_wire is not None) is match
    if record == [3, None]:
        # A direct decode also drops the marker when it trims the trailing null.
        assert AistudioWireCodec().decode_part(raw).to_wire() == _wire([3])


@pytest.mark.parametrize("protocol", ["chat", "claude"])
@pytest.mark.parametrize("stream", [False, True], ids=["unary", "live"])
@pytest.mark.parametrize("text", ["", "A note."], ids=["result-only", "with-text"])
async def test_compat_only_projects_actual_text(route, protocol, stream, text):
    parts = [AistudioPart(raw_wire=_wire([3, None, _ID]))]
    if text:
        parts.append(AistudioPart(text=text))
    route.wire.reply(*parts)
    options = _client_options(route)
    params = turn_params(protocol)
    if protocol == "claude":
        async with anthropic.AsyncAnthropic(
            base_url="http://fixture.invalid", **options
        ) as client:
            reply = await _claude_sdk_turn(client, params, stream)
        assert all(b.type == "text" for b in reply.content)
        assert "".join(b.text for b in reply.content if b.type == "text") == text
        assert reply.stop_reason == "end_turn"
    else:
        async with openai.AsyncOpenAI(
            base_url="http://fixture.invalid/v1", **options
        ) as client:
            if stream:
                async with client.chat.completions.stream(**params) as response:
                    chat = await response.get_final_completion()
            else:
                chat = await client.chat.completions.create(**params)
        choice = chat.choices[0]
        assert choice.finish_reason == "stop"
        assert (choice.message.content or "") == text
        assert not choice.message.tool_calls
