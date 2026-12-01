"""Deferred Claude tool declarations load eagerly as ordinary declarations.

Claude Code 2.1.x marks tools with ``defer_loading: true`` in fresh
conversations. The upstream has no tool-search concept, so the gateway
declares them like any ordinary tool instead of rejecting the request.
"""

import json
from unittest.mock import AsyncMock

import anthropic
import pytest
from anthropic.types import ToolParam
from anthropic.types.beta import BetaToolParam
from test_compat_media_routes import _client_options
from test_ordered_tool_routes import wire_source as wire_source
from test_r8_claude_estimator_scope import ascii_count
from test_r21_chat_file_ref import reject_before_io as reject_before_io
from test_r23_claude_opaque_history import _client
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
async def test_sdk_declares_deferred_tool_as_an_ordinary_declaration(
    route, prepared, beta, tool
):
    route.wire.reply(AistudioPart(text="Recorded."))
    async with anthropic.AsyncAnthropic(
        base_url="http://fixture.invalid", **_client_options(route)
    ) as sdk:
        reply = await _claude_sdk_turn(
            sdk.beta if beta else sdk, _params([_ORDINARY, tool]), False
        )
    assert reply.content[0].text == "Recorded."
    assert prepared
    (call,) = prepared
    assert [decl[0] for group in call.kwargs["tools"] or [] for decl in group[1]] == [
        _ORDINARY["name"],
        _NAME,
    ]
    assert "defer_loading" not in json.dumps(call.kwargs["tools"])


async def test_history_and_strict_errors_keep_precedence_over_deferred_tools():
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
    ]:
        with pytest.raises(ValueError) as exc:
            await _convert(tools, choice, messages)
        assert str(exc.value).startswith(path)
    for tools, choice in [
        ([_DEFER, second], {"type": "auto"}),
        ([{**_DEFER, "type": None}, second], {"type": "any"}),
        ([_DEFER, second, strict], {"type": "tool", "name": second["name"]}),
    ]:
        assert await _convert(tools, choice) is not None


async def test_every_defer_loading_value_converts_like_an_ordinary_declaration():
    for change in [
        {"defer_loading": True},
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


async def test_selected_deferred_tool_is_declared_for_the_forced_choice(
    route, prepared
):
    ordinary = {**_ORDINARY, "input_examples": [{"shade": "blue"}]}
    async with anthropic.AsyncAnthropic(
        base_url="http://fixture.invalid", **_client_options(route)
    ) as sdk:
        for tools in (
            [_DEFER, ordinary],
            [_DEFER, {**ordinary, "defer_loading": False}],
        ):
            route.wire.reply(AistudioPart(text="Recorded."))
            reply = await _claude_sdk_turn(
                sdk, _params(tools, {"type": "tool", "name": _NAME}), False
            )
            assert reply.content[0].text == "Recorded."
    first, second = [call.kwargs["tools"] for call in prepared]
    assert second == first
    assert [decl[0] for group in first or [] for decl in group[1]] == [_NAME]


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
