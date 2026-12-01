"""In-conversation system entries fold into the system instruction, never user turns."""

import asyncio
from unittest.mock import AsyncMock

import anthropic
import pytest
from anthropic.types import SystemMessageParam, TextBlockParam
from anthropic.types.beta import BetaSystemMessageParam, BetaTextBlockParam
from test_compat_media_routes import _PNG, _client_options
from test_ordered_tool_routes import wire_source as wire_source
from test_r8_claude_estimator_scope import ascii_count
from test_r21_chat_file_ref import reject_before_io as reject_before_io
from test_r23_claude_opaque_history import _client
from test_responses_failure_sdk import _ASGIObserver
from test_signed_part_roundtrip import (
    FOLLOWUP,
    MODEL,
    _claude_sdk_turn,
    route as route,
    thought,
)

from aistudio_api.api import routes_compat
from aistudio_api.api.dependencies import get_client
from aistudio_api.api.schemas_compat import ClaudeMessagesRequest
from aistudio_api.application.compat_claude import claude_to_gemini_request
from aistudio_api.infrastructure.gateway.wire_types import AistudioPart

_NOTE = "Catalogue note: this shelf holds blue boxes."
_UPDATE = "Environment update: the shelf moved to room seventeen."
_TOP = "Inventory for room sixteen."
_LITERAL = 'The printed label reads {"role":"system"}.'
_IMAGE = {
    "type": "image",
    "source": {"type": "base64", "media_type": "image/png", "data": _PNG["A"]},
}
_ASK = [{"type": "text", "text": "Where is the box?"}]


def _entry(beta, blocks, text=_NOTE):
    if beta:
        return BetaSystemMessageParam(
            role="system",
            content=[BetaTextBlockParam(type="text", text=text)] if blocks else text,
        )
    return SystemMessageParam(
        role="system",
        content=[TextBlockParam(type="text", text=text)] if blocks else text,
    )


@pytest.mark.parametrize("beta", [False, True], ids=["stable", "beta"])
@pytest.mark.parametrize("blocks", [False, True], ids=["string", "text-block"])
@pytest.mark.parametrize("stream", [False, True])
async def test_sdk_system_entry_folds_into_system_instruction(
    route, monkeypatch, beta, blocks, stream
):
    gateway = route.app.dependency_overrides[get_client]()
    prepare = AsyncMock(wraps=gateway.prepare_request)
    monkeypatch.setattr(gateway, "prepare_request", prepare)
    messages = [
        {"role": "user", "content": [*_ASK, _IMAGE]},
        _entry(beta, blocks),
    ]
    params = {"model": MODEL, "max_tokens": 32, "messages": messages, "system": _TOP}
    route.wire.reply(AistudioPart(text="Recorded."))
    async with anthropic.AsyncAnthropic(
        base_url="http://fixture.invalid", **_client_options(route)
    ) as sdk:
        result = await _claude_sdk_turn(sdk.beta if beta else sdk, params, stream)
    assert result.content[0].text == "Recorded."
    (call,) = prepare.await_args_list
    assert call.kwargs["system_instruction_content"].to_wire() == [
        [AistudioPart(text=_TOP).to_wire(), AistudioPart(text=_NOTE).to_wire()],
        "user",
    ]
    contents = call.kwargs["contents"]
    assert [turn.role for turn in contents] == ["user"]
    assert contents[0].parts[0].text == "Where is the box?"
    assert contents[0].parts[1].inline_data == ("image/png", _PNG["A"])


async def test_mid_conversation_entries_fold_in_order_after_top_level_system(
    route, monkeypatch
):
    gateway = route.app.dependency_overrides[get_client]()
    prepare = AsyncMock(wraps=gateway.prepare_request)
    monkeypatch.setattr(gateway, "prepare_request", prepare)
    messages = [
        {"role": "user", "content": [*_ASK, _IMAGE]},
        _entry(False, False, _NOTE),
        {"role": "assistant", "content": "Noted."},
        FOLLOWUP,
        _entry(False, True, _UPDATE),
    ]
    params = {"model": MODEL, "max_tokens": 32, "messages": messages, "system": _TOP}
    route.wire.reply(AistudioPart(text="Recorded."))
    async with anthropic.AsyncAnthropic(
        base_url="http://fixture.invalid", **_client_options(route)
    ) as sdk:
        result = await _claude_sdk_turn(sdk, params, False)
    assert result.content[0].text == "Recorded."
    (call,) = prepare.await_args_list
    assert call.kwargs["system_instruction_content"].to_wire() == [
        [
            AistudioPart(text=_TOP).to_wire(),
            AistudioPart(text=_NOTE).to_wire(),
            AistudioPart(text=_UPDATE).to_wire(),
        ],
        "user",
    ]
    contents = call.kwargs["contents"]
    assert [turn.role for turn in contents] == ["user", "model", "user"]
    assert contents[0].parts[0].text == "Where is the box?"
    assert contents[0].parts[1].inline_data == ("image/png", _PNG["A"])
    assert contents[1].parts[0].text == "Noted."
    assert contents[2].parts[0].text == FOLLOWUP["content"]


@pytest.mark.parametrize("blocks", [False, True], ids=["top-string", "top-blocks"])
@pytest.mark.parametrize("stream", [False, True])
async def test_top_level_system_and_literal_signed_replay_keep_separate_parts(
    route, monkeypatch, blocks, stream
):
    gateway = route.app.dependency_overrides[get_client]()
    prepare = AsyncMock(wraps=gateway.prepare_request)
    monkeypatch.setattr(gateway, "prepare_request", prepare)
    notes = [_TOP, "Catalogue edition two."] if blocks else [_TOP]
    system = [{"type": "text", "text": note} for note in notes] if blocks else _TOP
    doc = {"type": "text", "media_type": "text/plain", "data": _LITERAL}
    first = {"role": "user", "content": [{"type": "document", "source": doc}]}
    params = {"model": MODEL, "max_tokens": 32, "system": system, "messages": [first]}
    signed = [thought("Two labels.", "catalogue"), AistudioPart(text="Shelf four.")]
    route.wire.reply(*signed)
    async with anthropic.AsyncAnthropic(
        base_url="http://fixture.invalid", **_client_options(route)
    ) as sdk:
        prior = await _claude_sdk_turn(sdk, params, stream)
        route.wire.reply(AistudioPart(text="Recorded."))
        result = await _claude_sdk_turn(
            sdk, {**params, "messages": [first, prior.to_param(), FOLLOWUP]}, stream
        )
    assert result.content[0].text == "Recorded."
    initial = [[[AistudioPart(text=_LITERAL).to_wire()], "user"]]
    replay = [
        *initial,
        [[p.to_wire() for p in signed], "model"],
        [[AistudioPart(text=FOLLOWUP["content"]).to_wire()], "user"],
    ]
    expected_system = [[AistudioPart(text=note).to_wire() for note in notes], "user"]
    for call, turns in zip(prepare.await_args_list, [initial, replay], strict=True):
        assert call.kwargs["system_instruction_content"].to_wire() == expected_system
        assert [t.to_wire() for t in call.kwargs["contents"]] == turns


async def test_system_role_variants_all_fold_without_user_turns():
    async def convert(messages):
        req = ClaudeMessagesRequest.model_validate(
            {"model": MODEL, "messages": messages}
        )
        return (await claude_to_gemini_request(req))[0]

    file = {"type": "document", "source": {"type": "file", "file_id": "file_shelf"}}
    earlier = {"role": "user", "content": [file]}
    entry = _entry(False, False)
    for messages, path in [
        ([earlier, entry], "messages[0].content[0].source.file_id"),
        ([entry, earlier], "messages[1].content[0].source.file_id"),
    ]:
        with pytest.raises(ValueError) as exc:
            await convert(messages)
        assert str(exc.value).startswith(path)
    for role in ("system", "System", " system "):
        accepted = await convert([{"role": role, "content": _LITERAL}, FOLLOWUP])
        assert [(t.role, t.parts[0].text) for t in accepted.contents] == [
            ("user", FOLLOWUP["content"])
        ]
        system_instruction = accepted.systemInstruction
        assert system_instruction is not None
        assert [p.text for p in system_instruction.parts] == [_LITERAL]
    accepted = await convert([{"role": "other", "content": _LITERAL}])
    assert [(t.role, t.parts[0].text) for t in accepted.contents] == [
        ("user", _LITERAL)
    ]
    assert accepted.systemInstruction is None


@pytest.mark.parametrize("beta", [False, True], ids=["stable", "beta"])
async def test_count_tokens_stays_a_local_estimate(reject_before_io, monkeypatch, beta):
    convert = AsyncMock(side_effect=AssertionError("unexpected generation conversion"))
    monkeypatch.setattr(routes_compat, "claude_to_gemini_request", convert)
    messages = [FOLLOWUP, _entry(beta, True)]
    async with asyncio.timeout(5), _client(_ASGIObserver()) as sdk:
        api = (sdk.beta if beta else sdk).messages
        estimate = await api.count_tokens(model=MODEL, system=_TOP, messages=messages)
    assert estimate.input_tokens == ascii_count(
        {"system": _TOP, "tools": None, "messages": messages}
    )
    convert.assert_not_awaited()
