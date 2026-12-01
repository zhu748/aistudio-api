"""Callable Claude tools must not be loaded eagerly when deferral was requested."""

import asyncio
import json
from unittest.mock import AsyncMock

import anthropic
import pytest
from anthropic.types import ToolParam
from anthropic.types.beta import BetaToolParam
from test_compat_media_routes import _client_options
from test_ordered_tool_routes import sse_events, wire_source as wire_source
from test_r8_claude_estimator_scope import ascii_count
from test_r21_chat_file_ref import reject_before_io as reject_before_io
from test_r23_claude_opaque_history import _MEDIA, _client
from test_r65_claude_strict_tools import (
    _ORDINARY,
    _SCHEMA,
    _convert,
    _params,
    prepared as prepared,
)
from test_responses_failure_sdk import _ASGIObserver
from test_signed_part_roundtrip import MODEL, PROMPT, _claude_sdk_turn, route as route

from aistudio_api.api import routes_compat
from aistudio_api.application.compat_claude import claude_to_gemini_request
from aistudio_api.config import settings
from aistudio_api.infrastructure.gateway.wire_types import AistudioPart

_NAME = "find_swatch"
_DEFER = ToolParam(name=_NAME, input_schema=_SCHEMA, defer_loading=True)
_BETA = BetaToolParam(
    type="custom", name=_NAME, input_schema=_SCHEMA, defer_loading=True
)
_TYPED = [
    pytest.param(False, _DEFER, id="stable"),
    pytest.param(True, _BETA, id="beta"),
]


@pytest.mark.parametrize("beta,tool", _TYPED)
@pytest.mark.parametrize("delivery", ["unary", "early-stream", "committed-stream"])
async def test_sdk_refuses_deferred_tool_before_media_or_prepare(
    reject_before_io, monkeypatch, beta, tool, delivery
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
                    [_ORDINARY, tool], messages=[{"role": "user", "content": _MEDIA}]
                ),
                delivery != "unary",
            )
    body = b"".join(chunks).decode()
    if delivery == "committed-stream":
        assert observer.statuses == [200] and observer.heartbeat.is_set()
        assert [line for line in body.splitlines() if line.startswith("event:")] == [
            "event: error"
        ]
        assert body.count("data: ") == 1
        (error,) = sse_events(body)
    else:
        assert isinstance(exc.value, anthropic.BadRequestError)
        assert observer.statuses == [400] and not observer.heartbeat.is_set()
        error = json.loads(body)
    assert error == {
        "type": "error",
        "error": {
            "type": "invalid_request_error",
            "message": "tools[1].defer_loading: deferred tool loading is not supported",
        },
    }


async def test_history_then_strict_then_first_selected_deferred_tool():
    second = {**_BETA, "name": "next_swatch"}
    strict = {**_ORDINARY, "strict": True}
    opaque = {
        "role": "assistant",
        "content": [{"type": "redacted_thinking", "data": "opaque"}],
    }
    for tools, choice, messages, path in [
        (
            [_DEFER, strict],
            None,
            [PROMPT, opaque],
            "messages[1].content[0].redacted_thinking.data",
        ),
        ([_DEFER, second, strict], None, None, "tools[2].strict:"),
        ([{**_DEFER, "strict": True}], None, None, "tools[0].strict:"),
        ([_DEFER, second], {"type": "auto"}, None, "tools[0].defer_loading:"),
        (
            [{**_DEFER, "type": None}, second],
            {"type": "any"},
            None,
            "tools[0].defer_loading:",
        ),
        (
            [_DEFER, second, strict],
            {"type": "tool", "name": second["name"]},
            None,
            "tools[1].defer_loading:",
        ),
    ]:
        with pytest.raises(ValueError) as exc:
            await _convert(tools, choice, messages)
        assert str(exc.value).startswith(path)


async def test_only_exact_true_on_a_valid_ordinary_declaration_is_newly_rejected():
    for change in [
        {"defer_loading": False},
        {"defer_loading": None},
        {"defer_loading": 1},
        {"defer_loading": "true"},
        {"type": "other"},
        {"name": 3},
        {"name": " \t"},
        {"input_schema": None},
        {"input_schema": {}},
        {"input_schema": {"type": "array"}},
    ]:
        tool = {**_DEFER, **change}
        without = {k: v for k, v in tool.items() if k != "defer_loading"}
        assert await _convert([tool]) == await _convert([without])


@pytest.mark.parametrize(
    "choice,expected",
    [
        ({"type": "tool", "name": _ORDINARY["name"]}, [_ORDINARY["name"]]),
        ({"type": "tool", "name": _NAME.upper()}, []),
        ({"type": "none"}, []),
    ],
)
async def test_inactive_declaration_keeps_the_original_prepared_tools(
    route, prepared, choice, expected
):
    ordinary = {**_ORDINARY, "input_examples": [{"shade": "blue"}]}
    async with anthropic.AsyncAnthropic(
        base_url="http://fixture.invalid", **_client_options(route)
    ) as sdk:
        for tools in ([ordinary], [_DEFER, {**ordinary, "defer_loading": False}]):
            route.wire.reply(AistudioPart(text="Recorded."))
            reply = await _claude_sdk_turn(sdk, _params(tools, choice), False)
            assert reply.content[0].text == "Recorded."
    original, actual = [call.kwargs["tools"] for call in prepared]
    assert actual == original
    assert [decl[0] for group in actual or [] for decl in group[1]] == expected


@pytest.mark.parametrize("beta,tool", _TYPED)
async def test_count_still_estimates_the_whole_declaration(
    reject_before_io, monkeypatch, beta, tool
):
    convert = AsyncMock(side_effect=AssertionError("unexpected generation conversion"))
    monkeypatch.setattr(routes_compat, "claude_to_gemini_request", convert)
    async with _client(_ASGIObserver()) as sdk:
        estimate = await (sdk.beta if beta else sdk).messages.count_tokens(
            model=MODEL,
            messages=[{"role": "user", "content": PROMPT["content"]}],
            tools=[tool],
        )
    assert estimate.input_tokens == ascii_count(
        {"system": None, "messages": [PROMPT], "tools": [tool]}
    )
    convert.assert_not_awaited()
