"""Do not advertise a custom tool for direct calls if only hosted callers may use it."""

import asyncio
import json
from unittest.mock import AsyncMock

import anthropic
import pytest
from anthropic.types import ToolParam
from anthropic.types.beta import BetaToolParam
from fastapi import HTTPException
from test_compat_media_routes import _client_options
from test_ordered_tool_routes import sse_events, wire_source as wire_source
from test_r8_claude_estimator_scope import ascii_count
from test_r21_chat_file_ref import reject_before_io as reject_before_io
from test_r23_claude_opaque_history import _MEDIA, _client, _imported
from test_r65_claude_strict_tools import _ORDINARY, _SCHEMA, _convert, _params
from test_responses_failure_sdk import _ASGIObserver
from test_signed_part_roundtrip import (
    FOLLOWUP,
    MODEL,
    PROMPT,
    _claude_sdk_turn,
    route as route,
    thought,
)

from aistudio_api.api import routes_compat
from aistudio_api.api.app import http_exception_handler
from aistudio_api.api.dependencies import get_client
from aistudio_api.application.compat_claude import claude_to_gemini_request
from aistudio_api.application.compat_shared import encode_signature_envelope
from aistudio_api.config import settings
from aistudio_api.infrastructure.gateway.client import PreparedRequest
from aistudio_api.infrastructure.gateway.wire_codec import AistudioWireCodec
from aistudio_api.infrastructure.gateway.wire_types import AistudioPart

_A = "code_execution_20250825"
_B = "code_execution_20260120"
_C = "code_execution_20260521"
_NAME = "find_swatch"
_TOOL = ToolParam(name=_NAME, input_schema=_SCHEMA, allowed_callers=[_A])
_BETA = BetaToolParam(
    type="custom", name=_NAME, input_schema=_SCHEMA, allowed_callers=[_B, _C]
)
_TYPED = [pytest.param(False, _TOOL, id="stable"), pytest.param(True, _BETA, id="beta")]
_ERROR = {
    "type": "error",
    "error": {
        "type": "invalid_request_error",
        "message": "tools[1].allowed_callers: only direct calls to custom tools are supported",
    },
}


@pytest.fixture
def encoded(route):
    calls = []
    codec = AistudioWireCodec()
    route.app.add_exception_handler(HTTPException, http_exception_handler)

    async def prepare(*, model, contents, tools, tool_config, **kwargs):
        body = codec.encode(
            codec.build_request(
                model=model, contents=contents, tools=tools, tool_config=tool_config
            )
        )
        calls.append(codec.decode(body))
        return PreparedRequest(url="http://fixture.invalid", headers={}, body=body)

    route.app.dependency_overrides[get_client]().prepare_request = prepare
    return calls


@pytest.mark.parametrize("beta,tool", _TYPED)
async def test_stock_sdk_restriction_does_not_become_a_direct_declaration(
    route, encoded, beta, tool
):
    route.wire.reply(AistudioPart(text="Recorded."))
    async with anthropic.AsyncAnthropic(
        base_url="http://fixture.invalid", **_client_options(route)
    ) as sdk:
        with pytest.raises(anthropic.BadRequestError) as exc:
            await _claude_sdk_turn(
                sdk.beta if beta else sdk, _params([_ORDINARY, tool]), False
            )
    assert exc.value.response.json() == _ERROR
    assert not encoded


@pytest.mark.parametrize("beta,tool", _TYPED)
@pytest.mark.parametrize("delivery", ["unary", "early-stream", "committed-stream"])
async def test_rejection_precedes_media_and_dispatch(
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
        assert sse_events(body) == [_ERROR]
    else:
        assert isinstance(exc.value, anthropic.BadRequestError)
        assert observer.statuses == [400] and not observer.heartbeat.is_set()
        assert json.loads(body) == _ERROR


async def test_history_then_strict_then_deferred_then_first_enabled_caller_error():
    second = {**_BETA, "name": "next_swatch"}
    strict = {**_ORDINARY, "strict": True}
    deferred = {**_ORDINARY, "defer_loading": True}
    opaque = {
        "role": "assistant",
        "content": [{"type": "redacted_thinking", "data": "opaque"}],
    }
    for tools, choice, messages, path in [
        (
            [_TOOL, deferred, strict],
            None,
            [PROMPT, opaque],
            "messages[1].content[0].redacted_thinking.data",
        ),
        ([_TOOL, deferred, strict], None, None, "tools[2].strict:"),
        ([strict, deferred, _TOOL], None, None, "tools[0].strict:"),
        ([_TOOL, deferred], None, None, "tools[1].defer_loading:"),
        ([deferred, _TOOL], None, None, "tools[0].defer_loading:"),
        ([{**_TOOL, "defer_loading": True}], None, None, "tools[0].defer_loading:"),
        ([_TOOL, second], {"type": "any"}, None, "tools[0].allowed_callers:"),
        (
            [_TOOL, second, strict],
            {"type": "tool", "name": "next_swatch"},
            None,
            "tools[1].allowed_callers:",
        ),
    ]:
        with pytest.raises(ValueError) as exc:
            await _convert(tools, choice, messages)
        assert str(exc.value).startswith(path)


async def test_only_exact_known_caller_lists_on_valid_custom_tools_are_rejected():
    for callers in ([_A], [_B], [_C], [_A, _B, _C, _A]):
        with pytest.raises(ValueError, match=r"^tools\[0\]\.allowed_callers:"):
            await _convert([{**_TOOL, "type": None, "allowed_callers": callers}])
    for callers in (
        None,
        [],
        _A,
        {},
        [None],
        [_A, {}],
        [_B, [_C]],
        [_A, "code_execution_20990101"],
        [f" {_A}"],
        [_C.upper()],
    ):
        assert await _convert(
            [{**_ORDINARY, "allowed_callers": callers}]
        ) == await _convert([_ORDINARY])
    for change in (
        {"type": "other"},
        {"name": 1},
        {"name": " \t"},
        {"input_schema": None},
        {"input_schema": {}},
        {"input_schema": {"type": "array"}},
    ):
        plain = {**_ORDINARY, **change}
        assert await _convert([{**plain, "allowed_callers": [_A]}]) == await _convert(
            [plain]
        )


@pytest.mark.parametrize(
    "callers,choice,expected",
    [
        (["direct"], None, [_NAME, _ORDINARY["name"]]),
        ([_A, "direct"], {"type": "auto"}, [_NAME, _ORDINARY["name"]]),
        ([_A], {"type": "none"}, []),
        ([_A], {"type": "tool", "name": _ORDINARY["name"]}, [_ORDINARY["name"]]),
    ],
)
async def test_permitted_wire_and_signed_history_match_ordinary_tool(
    route, encoded, callers, choice, expected
):
    signed = thought("Read the label.", "card")
    plain = AistudioPart(text="Noted.")
    history = _imported(
        [
            {
                "type": "thinking",
                "thinking": signed.text,
                "signature": encode_signature_envelope(signed.thought_signature),
            },
            {"type": "text", "text": plain.text},
        ]
    )
    tool = ToolParam(name=_NAME, input_schema=_SCHEMA)
    route.wire.reply(AistudioPart(text="Recorded."))
    async with anthropic.AsyncAnthropic(
        base_url="http://fixture.invalid", **_client_options(route)
    ) as sdk:
        for declaration in (tool, {**tool, "allowed_callers": callers}):
            reply = await _claude_sdk_turn(
                sdk,
                _params([declaration, _ORDINARY], choice, [PROMPT, history, FOLLOWUP]),
                False,
            )
            assert reply.content[0].text == "Recorded."
    baseline, actual = encoded
    assert actual.raw_body == baseline.raw_body
    assert [decl[0] for _, decls in actual.tools or [] for decl in decls] == expected
    assert actual.contents[1].to_wire() == [
        [signed.to_wire(), plain.to_wire()],
        "model",
    ]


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
