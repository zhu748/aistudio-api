"""A selected native function's return schema is not its parameters or model output."""

import json
from unittest.mock import AsyncMock

import pytest
from fastapi import HTTPException
from google.genai import errors, types
from test_ordered_tool_routes import sse_events
from test_r17_native_tool_media import _sdk
from test_r72_native_tool_observation_flag import _generate
from test_signed_part_roundtrip import MODEL, route as route

from aistudio_api.api.app import http_exception_handler
from aistudio_api.api.dependencies import get_client
from aistudio_api.api.schemas import GeminiGenerateContentRequest
from aistudio_api.application.chat_service import normalize_gemini_request
from aistudio_api.infrastructure.gateway.client import PreparedRequest
from aistudio_api.infrastructure.gateway.wire_codec import AistudioWireCodec
from aistudio_api.infrastructure.gateway.wire_spec import (
    GenerationConfigIndex,
    SchemaIndex,
    TopLevelIndex,
)
from aistudio_api.infrastructure.gateway.wire_types import (
    AistudioPart,
    wire_function_name,
)

_METHODS = ("generateContent", "streamGenerateContent")
_PATH = f"/v1beta/models/{MODEL}:"
_CONTENTS = [{"parts": [{"text": "Private prompt."}]}]
_SCHEMA = {"type": "STRING", "enum": ["private return label"]}
_INPUT = {"type": "OBJECT", "properties": {"response": {"type": "INTEGER"}}}
_PLAIN = {"name": "swatch", "description": "Private description.", "parameters": _INPUT}
_MESSAGE = ": this proxy cannot forward the function's return schema"


@pytest.fixture
def sent(route):
    route.app.add_exception_handler(HTTPException, http_exception_handler)
    route.wire.reply(AistudioPart(text="Blue."))
    bodies = []
    codec = AistudioWireCodec()

    async def prepare(
        *, model, contents, tools, tool_config, generation_config_overrides, **kwargs
    ):
        body = codec.encode(
            codec.build_request(
                model=model,
                contents=contents,
                tools=tools,
                tool_config=tool_config,
                generation_config_overrides=generation_config_overrides,
            )
        )
        bodies.append(json.loads(body))
        return PreparedRequest(url="http://fixture.invalid", headers={}, body=body)

    route.app.dependency_overrides[get_client]().prepare_request = prepare
    return bodies


def _request(*declarations, config=None):
    return {
        "contents": _CONTENTS,
        "tools": [{"functionDeclarations": list(declarations)}],
        "generationConfig": {"responseSchema": {"type": "STRING", "enum": ["Blue."]}},
        "toolConfig": config,
    }


def _choice(mode, names=None):
    return {"functionCallingConfig": {"mode": mode, "allowedFunctionNames": names}}


def _error(response):
    if response.headers["content-type"].startswith("text/event-stream"):
        assert response.status_code == 200
        return sse_events(response.text)[-1]["error"]
    assert response.status_code == 400
    return response.json()["error"]


@pytest.mark.parametrize("method", _METHODS)
async def test_stock_sdk_reports_selected_return_schema_without_preparing(
    route, sent, method
):
    receipts = []

    async def receipt(response):
        decl = json.loads(response.request.content)["tools"][0]["functionDeclarations"][
            1
        ]
        receipts.append((decl, response.status_code))

    route.raw.event_hooks["response"].append(receipt)
    async with _sdk(route) as sdk:
        for field, value in (
            ("response", types.Schema.model_validate(_SCHEMA)),
            ("response_json_schema", {"const": "private return label"}),
            ("response_json_schema", False),
        ):
            target = types.FunctionDeclaration.model_validate(
                {"name": "swatch", field: value}
            )
            config = types.GenerateContentConfig(
                tools=[
                    types.Tool(
                        function_declarations=[
                            types.FunctionDeclaration(name="plain"),
                            target,
                        ]
                    ),
                ],
                tool_config=types.ToolConfig(
                    function_calling_config=types.FunctionCallingConfig(
                        mode=types.FunctionCallingConfigMode.ANY,
                        allowed_function_names=["swatch"],
                    )
                ),
                automatic_function_calling=types.AutomaticFunctionCallingConfig(
                    disable=True
                ),
            )
            with pytest.raises(errors.APIError) as exc:
                await _generate(sdk, method, config)
            assert receipts[-1] == (
                {"name": "swatch", field: _SCHEMA if field == "response" else value},
                400 if method == "generateContent" else 200,
            )
            assert (exc.value.code, exc.value.status, exc.value.message) == (
                400,
                "INVALID_ARGUMENT",
                f"tools[0].functionDeclarations[1].{field}{_MESSAGE}",
            )
    assert not sent


@pytest.mark.parametrize("method", _METHODS)
async def test_raw_selection_aliases_and_first_path(route, sent, method):
    name = "long_name_" * 8
    for tool_key, field, extra in (
        (
            "functionDeclaration",
            "response",
            {"response": _SCHEMA, "responseJsonSchema": False},
        ),
        ("function_declarations", "responseJsonSchema", {"responseJsonSchema": False}),
        (
            "function_declaration",
            "response_json_schema",
            {"response_json_schema": {"$ref": "#/$defs/shade"}},
        ),
    ):
        body = _request(config=_choice("AUTO", [name, "also_active"]))
        body["tools"] = [
            {"functionDeclarations": [{"name": "filtered", "response": _SCHEMA}]},
            {tool_key: {"name": name, **extra}},
            {"functionDeclarations": [{"name": "also_active", "response": _SCHEMA}]},
        ]
        response = await route.raw.post(_PATH + method, json=body)
        assert _error(response) == {
            "code": 400,
            "status": "INVALID_ARGUMENT",
            "message": f"tools[1].functionDeclarations[0].{field}{_MESSAGE}",
        }
    assert not sent


@pytest.mark.parametrize("method", _METHODS)
async def test_noops_shadowed_wrappers_inert_names_and_independent_schemas(
    route, sent, method
):
    for extra in (
        {},
        {"response": {}},
        {"response": {"notSchema": 1}},
        {"response": {"type": False}},
        {"response": {"type": "NOT_A_TYPE"}},
        {"response": {"properties": 1, "description": False, "maxLength": "junk"}},
        {"response": False},
        {"response": [_SCHEMA]},
        {"response_json_schema": None},
        {"response_json_schema": True},
        {"responseJsonSchema": {}},
        {"response_json_schema": 0},
        {"response_json_schema": [_SCHEMA]},
        {"responseJsonSchema": None, "response_json_schema": False},
        {"function": _PLAIN, "response": _SCHEMA},
        {"function": {**_PLAIN, "response": _SCHEMA}},
    ):
        response = await route.raw.post(
            _PATH + method, json=_request({**_PLAIN, **extra})
        )
        assert response.status_code == 200 and "Blue." in response.text
        assert sent[-1] == sent[0]
    body = sent[0]
    ((_, (declaration,)),) = body[TopLevelIndex.TOOLS]
    assert declaration[:2] == ["swatch", "Private description."]
    assert declaration[2][SchemaIndex.PROPERTIES] == [["response", [3]]]
    assert body[TopLevelIndex.GENERATION_CONFIG][
        GenerationConfigIndex.RESPONSE_SCHEMA
    ] == [1, None, None, None, ["Blue."]]
    long_name = "original_" * 10
    for config, plain_name, expected in (
        (_choice(3), long_name, None),
        (_choice(" none "), long_name, None),
        (_choice("ANY", ["swatch"]), long_name, [declaration]),
        (_choice("ANY", [wire_function_name(long_name)]), long_name, None),
        (None, 7, [declaration, ["7"]]),
        (None, " \t", [declaration, [" \t"]]),
    ):
        marked = {"name": plain_name, "responseJsonSchema": False}
        response = await route.raw.post(
            _PATH + method, json=_request(_PLAIN, marked, config=config)
        )
        assert response.status_code == 200 and "Blue." in response.text
        body = sent[-1]
        tools = body[TopLevelIndex.TOOLS] if len(body) > TopLevelIndex.TOOLS else None
        assert tools == ([[None, expected]] if expected else None)


@pytest.mark.parametrize("method", _METHODS)
async def test_check_does_not_mask_earlier_failures(route, sent, method):
    marked = {**_PLAIN, "responseJsonSchema": False}
    long = "long_" * 16
    alias = wire_function_name(long)
    for extra, old_error in (
        ({"contents": []}, "contents is required"),
        (
            {"toolConfig": {"includeServerSideToolInvocations": True}},
            "includeServerSideToolInvocations",
        ),
        (
            {"generationConfig": {"responseJsonSchema": False}},
            "generationConfig.responseJsonSchema",
        ),
        *[
            (
                _request(marked, {"description": "no name"}, config=config),
                "functionDeclarations[].name is required",
            )
            for config in (None, _choice("NONE"), _choice("ANY", ["swatch"]))
        ],
        (
            _request(
                marked,
                {"name": long},
                {"name": alias},
                config=_choice("ANY", ["swatch", long, alias]),
            ),
            "same wire name",
        ),
        (
            {"safetySettings": [{"category": "bad", "threshold": "bad"}]},
            "Unsupported safety category",
        ),
    ):
        response = await route.raw.post(
            _PATH + method, json={**_request(marked), **extra}
        )
        assert old_error in _error(response)["message"]
    assert not sent


def test_typed_root_can_describe_a_result_without_a_type():
    for schema in (
        {"description": "Private label."},
        {"ref": "#/defs/Label"},
        {"TYPE": "ignored", "anyOf": [{"type": "STRING"}]},
        {"type": "TYPE_UNSPECIFIED", "properties": {"foo": {"type": "STRING"}}},
        {"max_properties": 0},
        {"maxItems": "1"},
        {"maximum": 0.5},
        {"additionalProperties": False},
        {"nullable": False},
        {"example": {}},
    ):
        request = GeminiGenerateContentRequest.model_validate(
            _request({**_PLAIN, "response": schema})
        )
        with pytest.raises(ValueError) as exc:
            normalize_gemini_request(request, MODEL, native_schema=True)
        assert str(exc.value) == f"tools[0].functionDeclarations[0].response{_MESSAGE}"


async def test_non_native_normalization_and_count_semantics_are_unchanged(
    route, sent, monkeypatch
):
    marked = {**_PLAIN, "response": _SCHEMA}
    assert normalize_gemini_request(
        GeminiGenerateContentRequest.model_validate(_request(marked)), MODEL
    ) == normalize_gemini_request(
        GeminiGenerateContentRequest.model_validate(_request(_PLAIN)), MODEL
    )
    count = AsyncMock(return_value=11)
    monkeypatch.setattr(
        route.app.dependency_overrides[get_client](), "count_tokens", count
    )
    request = _request(marked)
    direct = await route.raw.post(_PATH + "countTokens", json=request)
    assert direct.json() == {"totalTokens": 11}
    for wrapper in ("generateContentRequest", "generate_content_request"):
        response = await route.raw.post(_PATH + "countTokens", json={wrapper: request})
        assert (
            "cannot count generateContentRequest.tools.functionDeclarations"
            in _error(response)["message"]
        )
    count.assert_awaited_once()
    assert not sent
