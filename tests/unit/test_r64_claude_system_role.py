"""A caller's in-conversation system entry cannot be represented as a user turn."""

import asyncio
import json
from unittest.mock import AsyncMock

import anthropic
import pytest
from anthropic.types import SystemMessageParam, TextBlockParam
from anthropic.types.beta import BetaSystemMessageParam, BetaTextBlockParam
from test_compat_media_routes import _PNG, _client_options
from test_ordered_tool_routes import sse_events, wire_source as wire_source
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
from aistudio_api.config import settings
from aistudio_api.infrastructure.gateway.wire_types import AistudioPart

_NOTE = "Catalogue note: this shelf holds blue boxes."
_TOP = "Inventory for room sixteen."
_LITERAL = 'The printed label reads {"role":"system"}.'
_URL = "https://fixture.invalid/inventory/shelf.png"


def _entry(beta, blocks):
    if beta:
        return BetaSystemMessageParam(
            role="system",
            content=[BetaTextBlockParam(type="text", text=_NOTE)] if blocks else _NOTE,
        )
    return SystemMessageParam(
        role="system",
        content=[TextBlockParam(type="text", text=_NOTE)] if blocks else _NOTE,
    )


@pytest.mark.parametrize("beta", [False, True], ids=["stable", "beta"])
@pytest.mark.parametrize("blocks", [False, True], ids=["string", "text-block"])
@pytest.mark.parametrize("delivery", ["unary", "stream", "committed-stream"])
async def test_sdk_system_entry_refused_before_media_or_preparation(
    reject_before_io, monkeypatch, beta, blocks, delivery
):
    media = [
        {"type": "image", "source": {"type": "url", "url": _URL}},
        {
            "type": "image",
            "source": {"type": "base64", "media_type": "image/png", "data": _PNG["A"]},
        },
    ]
    messages = [{"role": "user", "content": media}, _entry(beta, blocks)]
    chunks = []
    observer = _ASGIObserver(lambda msg: chunks.append(msg.get("body", b"")))
    if delivery == "committed-stream":
        monkeypatch.setattr(settings, "stream_heartbeat_interval", 0.01)

        async def after_commit(req):
            await observer.heartbeat.wait()
            return await claude_to_gemini_request(req)

        monkeypatch.setattr(routes_compat, "claude_to_gemini_request", after_commit)

    async with asyncio.timeout(5), _client(observer) as sdk:
        with pytest.raises(anthropic.APIStatusError) as exc:
            await _claude_sdk_turn(
                sdk.beta if beta else sdk,
                {
                    "model": MODEL,
                    "max_tokens": 32,
                    "messages": messages,
                    "system": _TOP,
                },
                delivery != "unary",
            )
    body = b"".join(chunks).decode()
    if delivery == "committed-stream":
        assert observer.statuses == [200] and observer.heartbeat.is_set()
        assert "event: error\n" in body
        (error,) = sse_events(body)
    else:
        assert isinstance(exc.value, anthropic.BadRequestError)
        assert observer.statuses == [400] and not observer.heartbeat.is_set()
        error = json.loads(body)
    assert error == {
        "type": "error",
        "error": {
            "type": "invalid_request_error",
            "message": "messages[1].role: in-conversation system messages are not supported",
        },
    }
    assert all(value not in body for value in (_NOTE, _TOP, _URL, _PNG["A"]))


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


async def test_only_the_exact_role_is_newly_rejected_in_message_order():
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
        ([entry, earlier], "messages[0].role:"),
    ]:
        with pytest.raises(ValueError) as exc:
            await convert(messages)
        assert str(exc.value).startswith(path)
    roles = ["System", " system ", "other"]
    accepted = await convert([{"role": role, "content": _LITERAL} for role in roles])
    assert [(t.role, t.parts[0].text) for t in accepted.contents] == [
        ("user", _LITERAL)
    ] * len(roles)


@pytest.mark.parametrize("beta", [False, True], ids=["stable", "beta"])
async def test_count_tokens_stays_a_local_estimate(reject_before_io, monkeypatch, beta):
    convert = AsyncMock(side_effect=AssertionError("unexpected generation conversion"))
    monkeypatch.setattr(routes_compat, "claude_to_gemini_request", convert)
    messages = [FOLLOWUP, _entry(beta, True)]
    async with _client(_ASGIObserver()) as sdk:
        api = (sdk.beta if beta else sdk).messages
        estimate = await api.count_tokens(model=MODEL, system=_TOP, messages=messages)
    assert estimate.input_tokens == ascii_count(
        {"system": _TOP, "tools": None, "messages": messages}
    )
    convert.assert_not_awaited()
