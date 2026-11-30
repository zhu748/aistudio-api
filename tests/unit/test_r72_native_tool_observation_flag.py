"""An explicit request to see server tool invocations must not silently succeed."""

import base64
import json
from unittest.mock import AsyncMock

import pytest
from fastapi import HTTPException
from fastapi.exceptions import RequestValidationError
from google.genai import errors, types
from test_compat_media_routes import _serialized_contents
from test_r17_native_tool_media import _sdk
from test_r21_native_part_media_metadata import (
    reject_before_provider as reject_before_provider,
)
from test_signed_part_roundtrip import MODEL, _native_parts, route as route, signature

from aistudio_api.api import routes_gemini
from aistudio_api.api.app import http_exception_handler, validation_exception_handler
from aistudio_api.api.dependencies import get_client
from aistudio_api.infrastructure.gateway.wire_types import AistudioPart

_PATH = f"/v1beta/models/{MODEL}:"
_METHODS = ("generateContent", "streamGenerateContent")
_CAMEL = "includeServerSideToolInvocations"
_SNAKE = "include_server_side_tool_invocations"
_MESSAGE = (
    f"toolConfig.{_CAMEL}: this proxy cannot return server-side tool calls or results"
)
_PROMPT = "Private first-turn prompt."
_CONTENTS = [{"parts": [{"text": _PROMPT}]}]


async def _generate(sdk, method, config):
    if method == "streamGenerateContent":
        return [
            frame
            async for frame in await sdk.models.generate_content_stream(
                model=MODEL, contents=_PROMPT, config=config
            )
        ]
    return [
        await sdk.models.generate_content(model=MODEL, contents=_PROMPT, config=config)
    ]


@pytest.mark.parametrize("method", _METHODS)
async def test_stock_sdk_first_turn_gets_an_http_error_not_an_unobserved_answer(
    route, method
):
    route.app.add_exception_handler(HTTPException, http_exception_handler)
    route.wire.reply(AistudioPart(text="Plain fixture answer."))
    receipts = []

    async def capture(response):
        body = json.loads(response.request.content)
        receipts.append(
            (body["toolConfig"], response.status_code, response.headers["content-type"])
        )

    route.raw.event_hooks["response"].append(capture)
    config = types.GenerateContentConfig(
        tools=[
            types.Tool(google_search=types.GoogleSearch()),
            types.Tool(
                function_declarations=[types.FunctionDeclaration(name="palette")]
            ),
        ],
        tool_config=types.ToolConfig(include_server_side_tool_invocations=True),
    )
    async with _sdk(route) as sdk:
        with pytest.raises(errors.ClientError) as exc:
            await _generate(sdk, method, config)
    assert receipts == [({_CAMEL: True}, 400, "application/json")]
    assert (exc.value.code, exc.value.status, exc.value.message) == (
        400,
        "INVALID_ARGUMENT",
        _MESSAGE,
    )


@pytest.mark.parametrize("method", _METHODS)
async def test_rest_aliases_and_prior_native_errors(
    route, reject_before_provider, monkeypatch, method
):
    route.app.add_exception_handler(
        RequestValidationError, validation_exception_handler
    )
    keepalive = AsyncMock(side_effect=AssertionError("keepalive must not start"))
    monkeypatch.setattr(routes_gemini, "keepalive_response", keepalive)
    path = f"/v1beta/models/gemini-4-neon:{method}"
    generation = {"contents": _CONTENTS, "tool_config": {_SNAKE: True}}
    for extra, expected in (
        ({}, _MESSAGE),
        ({"toolConfig": {_CAMEL: True, _SNAKE: False}}, _MESSAGE),
        (
            {"toolConfig": {_SNAKE: True, "functionCallingConfig": {"mode": "NONE"}}},
            _MESSAGE,
        ),
        (
            {"contents": [{"parts": [{"tool_response": {"response": {}}}]}]},
            "server-side tool history",
        ),
        (
            {"contents": [{"parts": [{"videoMetadata": {"fps": 2}}]}]},
            "videoMetadata.fps",
        ),
        ({"generationConfig": {"topK": []}}, "topK"),
        ({"generationConfig": {"responseJsonSchema": False}}, "responseJsonSchema"),
        ({"generationConfig": {"candidateCount": 2}}, "candidateCount"),
        ({"generationConfig": {"maxOutputTokens": 0}}, "maxOutputTokens"),
        ({"cachedContent": "cachedContents/private"}, "cachedContent"),
    ):
        response = await route.raw.post(path, json={**generation, **extra})
        assert (
            response.status_code == 400
            and response.headers["content-type"] == "application/json"
        )
        error = response.json()["error"]
        assert error["status"] == "INVALID_ARGUMENT" and expected in error["message"]
    keepalive.assert_not_awaited()


@pytest.mark.parametrize("method", _METHODS)
async def test_placeholders_shadowed_aliases_and_non_config_data_keep_signed_owner(
    route, method
):
    literal = {_CAMEL: True, "tool_config": {_SNAKE: True}}
    owner = signature("client function")
    function = {"name": "palette", "id": "A"}
    call = {**function, "args": literal}
    result = {**function, "response": literal}
    contents = [
        *_CONTENTS,
        {"role": "model", "parts": [{"functionCall": call, "thoughtSignature": owner}]},
        {"parts": [{"functionResponse": result}]},
    ]
    prepared = _serialized_contents(route)
    signed = AistudioPart(
        function_call=("palette", literal, "A"), thought_signature=owner
    )
    reply = AistudioPart(function_response=("palette", literal, "A"))
    route.wire.reply(AistudioPart(text="Blue."))
    body = {
        "contents": contents,
        _CAMEL: True,
        "generationConfig": {"toolConfig": {_CAMEL: True}},
    }
    for extra in (
        {},
        {"toolConfig": None, "tool_config": {_SNAKE: True}},
        {"toolConfig": {}, "tool_config": {_CAMEL: True}},
        {"tool_config": {_CAMEL: False, _SNAKE: True}},
        {"toolConfig": {_CAMEL: None, _SNAKE: True}},
        {"toolConfig": {"functionCallingConfig": {_CAMEL: True}}},
        *(
            {"tool_config": {_SNAKE: value}}
            for value in (False, None, 1, "true", [], {})
        ),
    ):
        response = await route.raw.post(_PATH + method, json={**body, **extra})
        assert response.status_code == 200 and response.text.count("Blue.") == 1
        assert prepared[-1] == [
            [[AistudioPart(text=_PROMPT).to_wire()], "user"],
            [[signed.to_wire()], "model"],
            [[reply.to_wire()], "user"],
        ]


@pytest.mark.parametrize("method", _METHODS)
@pytest.mark.parametrize("flag", [None, False], ids=["omitted", "false"])
async def test_stock_client_tool_selection_and_signed_reply_are_unchanged(
    route, monkeypatch, method, flag
):
    prepare = AsyncMock(wraps=route.wire.prepare)
    monkeypatch.setattr(
        route.app.dependency_overrides[get_client](), "prepare_request", prepare
    )
    owner = signature("signed reply")
    route.wire.reply(AistudioPart(text="Blue.", thought_signature=owner))
    declarations = [
        types.FunctionDeclaration(name=name) for name in ("palette", "swatch")
    ]
    async with _sdk(route) as sdk:
        for mode, names, expected in (
            (types.FunctionCallingConfigMode.NONE, None, None),
            (
                types.FunctionCallingConfigMode.AUTO,
                None,
                [[None, [["palette"], ["swatch"]]]],
            ),
            (types.FunctionCallingConfigMode.ANY, ["swatch"], [[None, [["swatch"]]]]),
        ):
            config = types.GenerateContentConfig(
                tools=[types.Tool(function_declarations=declarations)],
                tool_config=types.ToolConfig(
                    include_server_side_tool_invocations=flag,
                    function_calling_config=types.FunctionCallingConfig(
                        mode=mode, allowed_function_names=names
                    ),
                ),
            )
            frames = await _generate(sdk, method, config)
            assert [p for frame in frames for p in _native_parts(frame)] == [
                types.Part(text="Blue.", thought_signature=base64.b64decode(owner))
            ]
            assert prepare.await_args and prepare.await_args.kwargs["tools"] == expected
    assert prepare.await_count == 3


async def test_count_ignores_the_flag_on_direct_and_wrapped_requests(
    route, monkeypatch
):
    count = AsyncMock(return_value=17)
    monkeypatch.setattr(
        route.app.dependency_overrides[get_client](), "count_tokens", count
    )
    generation = {
        "contents": _CONTENTS,
        "systemInstruction": {"parts": [{"text": "System."}]},
        "toolConfig": {_CAMEL: True},
    }
    async with _sdk(route) as sdk:
        for wrapper in ("", "generateContentRequest", "generate_content_request"):
            body = {"contents": [], wrapper: generation} if wrapper else generation
            counted = await sdk.models.count_tokens(
                model=MODEL,
                contents=_PROMPT,
                config=types.CountTokensConfig(
                    http_options=types.HttpOptions(extra_body=body)
                ),
            )
            assert counted.total_tokens == 17 and count.await_args
            assert [t.to_wire() for t in count.await_args.kwargs["contents"]] == [
                [[AistudioPart(text=t).to_wire()], "user"]
                for t in (["System.", _PROMPT] if wrapper else [_PROMPT])
            ]
    assert count.await_count == 3
