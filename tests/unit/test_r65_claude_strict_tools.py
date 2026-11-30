"""Reject unsupported strict input guarantees only for callable, ordinary tools."""

import asyncio
import json
from unittest.mock import AsyncMock

import anthropic
import pytest
from anthropic.types import ToolParam
from anthropic.types.beta import BetaToolParam
from test_compat_media_routes import _PNG, _client_options
from test_ordered_tool_routes import sse_events, wire_source as wire_source
from test_r8_claude_estimator_scope import ascii_count
from test_r21_chat_file_ref import reject_before_io as reject_before_io
from test_r23_claude_opaque_history import _MEDIA, _URL, _client
from test_responses_failure_sdk import _ASGIObserver
from test_signed_part_roundtrip import (
    MODEL,
    PROMPT,
    _claude_sdk_turn,
    route as route,
    signature,
    thought,
)

from aistudio_api.api import routes_compat
from aistudio_api.api.dependencies import get_client
from aistudio_api.api.schemas_compat import ClaudeMessagesRequest
from aistudio_api.application.compat_claude import claude_to_gemini_request
from aistudio_api.config import settings
from aistudio_api.infrastructure.gateway.wire_types import AistudioPart

_STRICT = "lookup_swatch"
_PLAIN = "read_label"
_DESCRIPTION = "Read the painted catalogue entry."
_SCHEMA: dict[str, object] = {
    "type": "object",
    "properties": {"shade": {"type": "string"}},
    "required": ["shade"],
    "additionalProperties": False,
}
_ORDINARY = ToolParam(name=_PLAIN, input_schema=_SCHEMA, strict=False)


def _strict(beta=False):
    if beta:
        return BetaToolParam(
            type="custom",
            name=_STRICT,
            description=_DESCRIPTION,
            input_schema=_SCHEMA,
            strict=True,
        )
    return ToolParam(
        name=_STRICT, description=_DESCRIPTION, input_schema=_SCHEMA, strict=True
    )


def _params(tools, choice=None, messages=None):
    return {
        "model": MODEL,
        "max_tokens": 32,
        "messages": messages or [PROMPT],
        "tools": tools,
        **({"tool_choice": choice} if choice is not None else {}),
    }


async def _convert(tools, choice=None, messages=None):
    req = ClaudeMessagesRequest.model_validate(_params(tools, choice, messages))
    return (await claude_to_gemini_request(req))[0]


@pytest.fixture
def prepared(route, monkeypatch):
    gateway = route.app.dependency_overrides[get_client]()
    prepare = AsyncMock(wraps=gateway.prepare_request)
    monkeypatch.setattr(gateway, "prepare_request", prepare)
    return prepare.await_args_list


@pytest.mark.parametrize("beta", [False, True], ids=["stable", "beta"])
@pytest.mark.parametrize("delivery", ["unary", "early-stream", "committed-stream"])
async def test_strict_declaration_fails_before_media_or_dispatch(
    reject_before_io, monkeypatch, beta, delivery
):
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
                _params(
                    [_ORDINARY, _strict(beta)],
                    messages=[{"role": "user", "content": _MEDIA}],
                ),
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
            "message": "tools[1].strict: strict tool input validation is not supported",
        },
    }
    assert all(
        value not in body
        for value in (_STRICT, _PLAIN, _DESCRIPTION, "shade", _URL, _PNG["A"])
    )


async def test_only_first_eligible_selected_declaration_is_reported():
    decls = [
        _ORDINARY,
        {**_strict(), "type": None},
        {**_strict(True), "name": "next_label"},
    ]
    for choice, index in [
        (None, 1),
        ({"type": "auto"}, 1),
        ({"type": "any"}, 1),
        ({"type": "tool", "name": _STRICT}, 1),
        ({"type": "tool", "name": "next_label"}, 2),
        ({"type": "unrecognized", "name": _PLAIN}, 1),
        ({"type": "tool"}, 1),
        ({"type": "tool", "name": ""}, 1),
        ({"type": "tool", "name": 7}, 1),
    ]:
        with pytest.raises(ValueError) as exc:
            await _convert(decls, choice)
        assert str(exc.value).startswith(f"tools[{index}].strict:")


async def test_history_errors_retain_precedence_over_strict_declarations():
    citation = {
        "type": "page_location",
        "document_index": 0,
        "document_title": None,
        "cited_text": "Blue.",
        "start_page_number": 1,
        "end_page_number": 2,
    }
    for message, path in [
        ({"role": "system", "content": "Blue."}, "role"),
        (
            {
                "role": "assistant",
                "content": [{"type": "redacted_thinking", "data": "opaque"}],
            },
            "content[0].redacted_thinking.data",
        ),
        (
            {
                "role": "assistant",
                "content": [{"type": "text", "text": "Blue.", "citations": [citation]}],
            },
            "content[0].citations[0]",
        ),
        (
            {
                "role": "user",
                "content": [
                    {"type": "image", "source": {"type": "file", "file_id": "card"}}
                ],
            },
            "content[0].source.file_id",
        ),
    ]:
        with pytest.raises(ValueError) as exc:
            await _convert([_strict()], messages=[PROMPT, message])
        assert str(exc.value).startswith(f"messages[1].{path}")


async def test_malformed_unsupported_and_false_flags_preserve_ordinary_conversion():
    base = _strict()
    for change in [
        {"strict": False},
        {"strict": 1},
        {"strict": "true"},
        {"strict": None},
        {"type": "other"},
        {"name": None},
        {"name": ""},
        {"name": "   "},
        {"input_schema": None},
        {"input_schema": {}},
        {"input_schema": {"type": "array"}},
        {"input_schema": "object"},
    ]:
        tool = {**base, **change}
        without = {k: v for k, v in tool.items() if k != "strict"}
        assert await _convert([tool]) == await _convert([without])


@pytest.mark.parametrize(
    "choice,expected",
    [
        ({"type": "none"}, []),
        ({"type": "tool", "name": _PLAIN}, [_PLAIN]),
        ({"type": "tool", "name": _STRICT.upper()}, []),
        ({"type": "tool", "name": " "}, []),
    ],
)
async def test_disabled_or_unselected_strict_declaration_is_not_sent_to_model(
    route, prepared, choice, expected
):
    route.wire.reply(AistudioPart(text="Recorded."))
    async with anthropic.AsyncAnthropic(
        base_url="http://fixture.invalid", **_client_options(route)
    ) as sdk:
        reply = await _claude_sdk_turn(
            sdk,
            _params([_strict(), _ORDINARY], choice),
            False,
        )
    assert reply.content[0].text == "Recorded."
    assert [
        decl[0] for group in prepared[-1].kwargs["tools"] or [] for decl in group[1]
    ] == expected


async def test_selected_ordinary_tool_replays_exact_signed_owners_and_result(
    route, prepared
):
    params = _params([_strict(), _ORDINARY], {"type": "tool", "name": _PLAIN})
    owners = [
        thought("Read the label.", "card"),
        AistudioPart(
            function_call=(_PLAIN, {"shade": "blue"}, "card-A"),
            thought_signature=signature("selection"),
        ),
    ]
    route.wire.reply(*owners)
    async with anthropic.AsyncAnthropic(
        base_url="http://fixture.invalid", **_client_options(route)
    ) as sdk:
        prior = await _claude_sdk_turn(sdk, params, True)
        assert prior.stop_reason == "tool_use"
        route.wire.reply(AistudioPart(text="Recorded."))
        result = {
            "role": "user",
            "content": [
                {
                    "type": "tool_result",
                    "tool_use_id": prior.content[1].id,
                    "content": "Shelf B.",
                }
            ],
        }
        reply = await _claude_sdk_turn(
            sdk, {**params, "messages": [PROMPT, prior.to_param(), result]}, False
        )
    assert reply.content[0].text == "Recorded."
    _, model, user = prepared[-1].kwargs["contents"]
    assert model.to_wire() == [[p.to_wire() for p in owners], "model"]
    response = AistudioPart(
        function_response=(_PLAIN, {"result": "Shelf B."}, "card-A")
    )
    assert user.to_wire() == [[response.to_wire()], "user"]


@pytest.mark.parametrize("beta", [False, True], ids=["stable", "beta"])
async def test_count_tokens_estimates_strict_declaration_without_generation(
    reject_before_io, monkeypatch, beta
):
    convert = AsyncMock(side_effect=AssertionError("unexpected generation conversion"))
    monkeypatch.setattr(routes_compat, "claude_to_gemini_request", convert)
    tools = [_strict(beta)]
    async with _client(_ASGIObserver()) as sdk:
        estimate = await (sdk.beta if beta else sdk).messages.count_tokens(
            model=MODEL,
            messages=[{"role": "user", "content": PROMPT["content"]}],
            tools=tools,
        )
    assert estimate.input_tokens == ascii_count(
        {"system": None, "messages": [PROMPT], "tools": tools}
    )
    convert.assert_not_awaited()
