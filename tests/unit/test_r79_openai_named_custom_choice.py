"""An explicit free-form tool choice cannot be satisfied by ordinary JSON functions."""

import asyncio

import openai
import pytest
from fastapi.exceptions import RequestValidationError
from openai.types.chat import (
    ChatCompletionCustomToolParam,
    ChatCompletionNamedToolChoiceCustomParam,
)
from openai.types.responses import CustomToolParam, ToolChoiceCustomParam
from test_r12_chat_allowed_tools import sdk as sdk
from test_r14_responses_tool_metadata import _metadata
from test_r15_result_owners import _call, _output
from test_r74_native_declaration_return_schema import sent as sent
from test_r78_responses_function_namespace import _GROUP, _normalization_error
from test_responses_failure_sdk import _ASGIObserver
from test_signed_part_roundtrip import HEADERS, MODEL, route as route

from aistudio_api.api import routes_compat
from aistudio_api.api.app import app, validation_exception_handler
from aistudio_api.api.dependencies import get_client
from aistudio_api.config import settings
from aistudio_api.infrastructure.gateway.wire_spec import TopLevelIndex
from aistudio_api.infrastructure.gateway.wire_types import AistudioPart

_NAME = "read_palette_caption"
_USER = {"role": "user", "content": "Read this swatch."}
_CHAT = ChatCompletionNamedToolChoiceCustomParam(type="custom", custom={"name": _NAME})
_RESP = ToolChoiceCustomParam(type="custom", name=_NAME)
_CHOICES = {"chat": _CHAT, "responses": _RESP}
_DECLARATIONS = {
    "chat": [
        ChatCompletionCustomToolParam(type="custom", custom={"name": _NAME}),
        ChatCompletionCustomToolParam(
            type="custom",
            custom={"name": _NAME, "description": "", "format": {"type": "text"}},
        ),
        ChatCompletionCustomToolParam(
            type="custom",
            custom={
                "name": _NAME,
                "description": "Private fixture.",
                "format": {
                    "type": "grammar",
                    "grammar": {"syntax": "regex", "definition": "blue|green"},
                },
            },
        ),
    ],
    "responses": [
        CustomToolParam(type="custom", name=_NAME),
        CustomToolParam(
            type="custom", name=_NAME, format={"type": "text"}, allowed_callers=None
        ),
        CustomToolParam(
            type="custom",
            name=_NAME,
            description="Private fixture.",
            defer_loading=False,
            allowed_callers=["programmatic", "direct"],
            format={"type": "grammar", "syntax": "lark", "definition": 'start: "blue"'},
            **{"async": True},
        ),
    ],
}


def _function(surface, name):
    fields = {"name": name}
    return {
        "type": "function",
        **({"function": fields} if surface == "chat" else fields),
    }


def _input(surface, history=None):
    return (
        {"messages": [_USER] if history is None else history}
        if surface == "chat"
        else {"input": _USER["content"] if history is None else history}
    )


async def _turn(sdk, surface, stream, **fields):
    options = {"model": MODEL, "extra_headers": HEADERS, **_input(surface), **fields}
    if surface == "chat":
        if stream:
            async with sdk.chat.completions.stream(**options) as events:
                return await events.get_final_completion()
        return await sdk.chat.completions.create(**options)
    if stream:
        async with sdk.responses.stream(**options) as events:
            return await events.get_final_response()
    return await sdk.responses.create(**options)


async def _late_error(sdk, surface, stream, **fields):
    if surface == "responses":
        return await _normalization_error(sdk, stream, **{**_input(surface), **fields})
    with pytest.raises(openai.APIError) as exc:
        await _turn(sdk, surface, stream, **fields)
    if stream:
        assert type(exc.value) is openai.APIError  # Raised while consuming the stream.
    else:
        assert (
            isinstance(exc.value, openai.BadRequestError)
            and exc.value.status_code == 400
        )
    body = exc.value.body
    assert isinstance(body, dict) and (body["type"], body["code"]) == (
        "invalid_request_error",
        400,
    )
    return body["message"]


@pytest.mark.parametrize("surface", _CHOICES)
@pytest.mark.parametrize("stream", [False, True])
@pytest.mark.parametrize("case", ["single", "mixed", "collision"])
async def test_matching_typed_custom_choice_rejects_without_preparation(
    route, sent, monkeypatch, surface, stream, case
):
    bodies = []
    observer = _ASGIObserver(lambda msg: bodies.append(msg.get("body", b"")))
    monkeypatch.setitem(
        app.dependency_overrides, get_client, route.app.dependency_overrides[get_client]
    )
    path = "tool_choice.custom.name" if surface == "chat" else "tool_choice.name"
    only, text, grammar = _DECLARATIONS[surface]
    catalog = {
        "single": [only],
        "mixed": [
            _function(surface, "read_chip"),
            text,
            _function(surface, "read_tint"),
        ],
        "collision": [_function(surface, _NAME), grammar],
    }[case]
    if stream and case == "collision":
        # Exercise the same late diagnostic after a heartbeat commits the headers.
        key = (
            "openai_to_gemini_request"
            if surface == "chat"
            else "responses_to_gemini_request"
        )
        convert = getattr(routes_compat, key)
        monkeypatch.setattr(settings, "stream_heartbeat_interval", 0.01)

        async def after_heartbeat(req):
            await observer.heartbeat.wait()
            return await convert(req)

        monkeypatch.setattr(routes_compat, key, after_heartbeat)
    async with asyncio.timeout(5), observer.client() as client:
        message = await _late_error(
            client, surface, stream, tools=catalog, tool_choice=_CHOICES[surface]
        )
    assert message == f"{path}: this proxy cannot force a custom tool"
    assert not sent and observer.statuses == [200 if stream else 400]
    if stream and case == "collision":
        assert observer.heartbeat.is_set()
    if stream and surface == "chat":
        wire = b"".join(bodies)
        assert wire.count(b"data: [DONE]") == 1 and wire.index(b'"error"') < wire.index(
            b"data: [DONE]"
        )


@pytest.mark.parametrize("surface", _CHOICES)
async def test_unmatched_or_malformed_shapes_keep_the_original_catalog(
    route, sdk, sent, surface
):
    chat = surface == "chat"
    other = "responses" if chat else "chat"
    choice, custom = _CHOICES[surface], _DECLARATIONS[surface][0]
    ordinary = [_function(surface, _NAME), _function(surface, "read_chip")]

    def envelope(**props):
        return {"type": "custom", **({"custom": props} if chat else props)}

    mixed = {**_CHAT, **_RESP}
    wrong_choices = [
        _CHOICES[other],
        mixed,
        *(envelope(name=n) for n in ("", "  ", _NAME.upper(), _NAME + " ", 7)),
    ]
    other_grammar = _DECLARATIONS[other][2]
    wrong_format = (
        other_grammar["format"] if chat else other_grammar["custom"]["format"]
    )
    inactive = [
        _DECLARATIONS[other][0],
        mixed,
        {"type": "namespace", "tools": [custom]},
        envelope(name=_NAME, description=1),
        *(
            envelope(name=_NAME, format=v)
            for v in (
                None,
                [],
                {"type": "TEXT"},
                {"type": "grammar"},
                wrong_format,
            )
        ),
    ]
    if not chat:
        inactive.extend(
            envelope(name=_NAME, **extra)
            for extra in (
                {"allowed_callers": ["programmatic"]},
                {"allowed_callers": []},
                {"allowed_callers": ["direct", "other"]},
                {"allowed_callers": "direct"},
                {"defer_loading": True},
                {"defer_loading": 0},
                {"async": 1},
            )
        )
    # The same-named JSON function alone is not a custom declaration either.
    requests = [
        (ordinary, choice),
        *(([*ordinary, custom], c) for c in wrong_choices),
        *(([*ordinary, d], choice) for d in inactive),
    ]
    # extra_body keeps malformed JSON intact instead of asking the SDK to coerce it.
    for catalog, selection in requests:
        reply = await _turn(
            sdk, surface, False, extra_body={"tools": catalog, "tool_choice": selection}
        )
        if chat:
            assert reply.choices[0].message.content == "Blue."
        else:
            assert reply.status == "completed" and reply.output_text == "Blue."
            assert [tool.name for tool in reply.tools] == [
                _NAME,
                "read_chip",
            ] and reply.tool_choice == "auto"
    assert len(sent) == len(requests) and sent == [sent[0]] * len(sent)


@pytest.mark.parametrize("surface", _CHOICES)
@pytest.mark.parametrize("stream", [False, True])
async def test_inactive_custom_tool_preserves_signed_exact_id_and_selection(
    route, sdk, sent, surface, stream
):
    ordinary = _function(surface, _NAME)
    allowed = {"tools": [ordinary], "mode": "auto"}
    history_call, (signed,) = _call(surface, _NAME, 3, "fixture-chip")
    history_result, (owned,) = _output(
        surface, "Indigo.", _NAME, key="fixture-chip", hint="unrelated"
    )
    fields = _input(surface, [_USER, history_call, history_result])
    for choice in (
        None,
        "auto",
        "required",
        "none",
        ordinary,
        {
            "type": "allowed_tools",
            **({"allowed_tools": allowed} if surface == "chat" else allowed),
        },
    ):
        receipts = []
        selection = {} if choice is None else {"tool_choice": choice}
        for tools in ([ordinary], [ordinary, _DECLARATIONS[surface][0]]):
            result = await _turn(
                sdk, surface, stream, **fields, tools=tools, **selection
            )
            receipts.append(
                _metadata(result)
                if surface == "responses"
                else result.choices[0].message.content
            )
            assert sent[-1][TopLevelIndex.CONTENTS] == [
                [[AistudioPart(text=_USER["content"]).to_wire()], "user"],
                [[signed.to_wire()], "model"],
                [[owned.to_wire()], "user"],
            ]
        assert receipts[0] == receipts[1] and sent[-1] == sent[-2]


@pytest.mark.parametrize("surface", _CHOICES)
@pytest.mark.parametrize("stream", [False, True])
async def test_custom_choice_does_not_mask_input_or_history_errors(
    route, sdk, sent, surface, stream
):
    fields = {"tools": [_DECLARATIONS[surface][0]], "tool_choice": _CHOICES[surface]}
    route.app.add_exception_handler(
        RequestValidationError, validation_exception_handler
    )
    early = (
        [
            ({"n": 2}, "Only n=1"),
            (
                {
                    "messages": [
                        {"role": "assistant", "tool_calls": [{"type": "custom"}]}
                    ]
                },
                "messages[0].tool_calls[0].type (custom)",
            ),
        ]
        if surface == "chat"
        else [
            ({"previous_response_id": "fixture-id"}, "previous_response_id"),
            (
                {"input": [{"type": "custom_tool_call_output"}]},
                "input[0].type (custom_tool_call_output)",
            ),
        ]
    )
    early.append(
        (
            {"extra_body": {"tools": [*fields["tools"], None]}},
            "1 validation error: tools.1:",
        )
    )
    for malformed, earlier in early:
        with pytest.raises(openai.BadRequestError) as exc:
            await _turn(sdk, surface, stream, **fields, **malformed)
        assert exc.value.response.json()["error"]["message"].startswith(earlier)
    hollow = [] if surface == "chat" else [{"role": "user", "content": []}]
    assert await _late_error(
        sdk, surface, stream, **fields, **_input(surface, hollow)
    ) == ("contents is required" if surface == "chat" else "请求没有系统提示或对话内容")
    if surface == "responses":
        message = await _late_error(
            sdk, surface, stream, tools=[_GROUP, *fields["tools"]], tool_choice="auto"
        )
        assert message.startswith(
            "tools[0].tools[0]: namespaced function tools are not supported"
        )
    assert not sent
