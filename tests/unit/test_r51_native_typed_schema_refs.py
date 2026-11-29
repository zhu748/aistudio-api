"""GenAI Schema.ref belongs to typed native schemas, not JSON Schema inputs."""

import json
from unittest.mock import AsyncMock

import httpx
import pytest
from google import genai
from google.genai import types
from test_ordered_tool_routes import (
    MODEL,
    app,
    chunk,
    input_request,
    text,
    wire,
    wire_source as wire_source,
)

from aistudio_api.api.dependencies import get_client
from aistudio_api.application import schema_wire_codec as codec
from aistudio_api.infrastructure.gateway.client import PreparedRequest
from aistudio_api.infrastructure.gateway.wire_codec import AistudioWireCodec
from aistudio_api.infrastructure.gateway.wire_spec import (
    GenerationConfigIndex,
    SchemaIndex,
    TopLevelIndex,
)

_URL = "http://fixture.invalid"
_HEADERS = {"x-anti-truncation": "0"}
_SHADE = {"type": "STRING", "description": "A cool shade.", "enum": ["teal", "navy"]}
_REF = {"ref": "#/defs/Palette", "defs": {"Palette": _SHADE}}
_SHADE_WIRE = [1, None, "A cool shade.", None, ["teal", "navy"]]


@pytest.fixture
async def captured(wire_source, monkeypatch):
    # Production app, request translation and wire codec; only transport is local.
    sent = []
    encoder = AistudioWireCodec()
    gateway = app.dependency_overrides[get_client]()

    async def prepare(*, model, contents, tools, generation_config_overrides, **kwargs):
        body = encoder.encode(
            encoder.build_request(
                model=model,
                contents=contents,
                tools=tools,
                generation_config_overrides=generation_config_overrides,
            )
        )
        sent.append(json.loads(body))
        return PreparedRequest(url=_URL, headers={}, body=body)

    monkeypatch.setattr(gateway, "prepare_request", prepare)
    wire_source.raw = wire(
        [*chunk([text('{"shade":"teal"}', signature="bm90ZQ==")], 1), None, [8, 3, 11]]
    )
    async with httpx.AsyncClient(
        base_url=_URL, transport=httpx.ASGITransport(app), headers=_HEADERS
    ) as http:
        yield http, sent


def _declaration(body):
    (container,) = body[TopLevelIndex.TOOLS]
    (declaration,) = container[1]
    return declaration


def _response_schema(body):
    return body[TopLevelIndex.GENERATION_CONFIG][GenerationConfigIndex.RESPONSE_SCHEMA]


@pytest.mark.parametrize("stream", [False, True], ids=["unary", "sse"])
@pytest.mark.parametrize("position", ["parameters", "response_schema"])
async def test_stock_typed_root_and_nested_ref_match_inline_wire(
    captured, position, stream
):
    http, sent = captured
    shade = types.Schema.model_validate(_SHADE)

    def palette(leaf):
        return types.Schema(
            type=types.Type.OBJECT,
            description="Palette.",
            required=["shade"],
            properties={"shade": leaf},
        )

    reference = types.Schema(
        ref="#/defs/Palette",
        defs={
            "Palette": palette(types.Schema(ref="#/defs/Shade~1~0")),
            "Shade/~": shade,
        },
    )
    options = types.HttpOptions(
        base_url=_URL, api_version="v1beta", httpx_async_client=http, headers=_HEADERS
    )
    async with genai.Client(api_key="fixture", http_options=options).aio as sdk:
        for schema in (palette(shade), reference):
            config = types.GenerateContentConfig(stop_sequences=["<END>"])
            if position == "parameters":
                config.tools = [
                    types.Tool(
                        function_declarations=[
                            types.FunctionDeclaration(name="choose", parameters=schema)
                        ]
                    )
                ]
            else:
                config.response_mime_type = "application/json"
                config.response_schema = schema
            if stream:
                replies = [
                    r
                    async for r in await sdk.models.generate_content_stream(
                        model=MODEL, contents="Choose a shade.", config=config
                    )
                ]
            else:
                replies = [
                    await sdk.models.generate_content(
                        model=MODEL, contents="Choose a shade.", config=config
                    )
                ]
            terminal = replies[-1]
            assert (
                terminal.candidates
                and terminal.candidates[0].finish_reason == types.FinishReason.STOP
            )
            assert (
                terminal.usage_metadata
                and terminal.usage_metadata.total_token_count == 11
            )
            parts = [
                p
                for r in replies
                for c in r.candidates or []
                if c.content
                for p in c.content.parts or []
            ]
            assert [(p.text, p.thought_signature) for p in parts] == [
                ('{"shade":"teal"}', b"note")
            ]
    inline, referenced = sent
    assert referenced == inline
    schema = (
        _declaration(referenced)[2]
        if position == "parameters"
        else _response_schema(referenced)
    )
    assert schema[SchemaIndex.PROPERTIES] == [["shade", _SHADE_WIRE]]
    assert schema[SchemaIndex.REQUIRED] == ["shade"]
    assert schema[SchemaIndex.DESCRIPTION] == "Palette."
    assert referenced[TopLevelIndex.GENERATION_CONFIG][
        GenerationConfigIndex.STOP_SEQUENCES
    ] == ["<END>"]


@pytest.mark.parametrize("native_first", [False, True])
async def test_same_bytes_keep_route_dialect_in_both_cache_orders(
    captured, monkeypatch, native_first
):
    http, sent = captured
    monkeypatch.setattr(codec, "_declaration_cache", {})
    decl = {"name": "choose", "parameters": _REF}
    fmt = {"name": "Palette", "schema": _REF}
    native = {
        "tools": [{"functionDeclarations": [decl]}],
        "generationConfig": {"responseSchema": _REF},
    }
    options = {
        "native": native,
        "chat": {
            "tools": [{"type": "function", "function": decl}],
            "response_format": {"type": "json_schema", "json_schema": fmt},
        },
        "responses": {
            "tools": [{"type": "function", **decl}],
            "text": {"format": {"type": "json_schema", **fmt}},
        },
        "claude": {"tools": [{"name": "choose", "input_schema": _REF}]},
    }
    order = ["chat", "responses", "claude", "native"]
    if native_first:
        order.reverse()
    for protocol in [*order, *reversed(order)]:
        path, body = input_request(protocol, False)
        response = await http.post(path, json={**body, **options[protocol]})
        assert response.status_code == 200, response.text
        expected = _SHADE_WIRE if protocol == "native" else [6]
        assert _declaration(sent[-1]) == ["choose", None, expected]
        assert _response_schema(sent[-1]) == (
            None if protocol == "claude" else expected
        )

    count = AsyncMock(return_value=9)
    monkeypatch.setattr(app.dependency_overrides[get_client](), "count_tokens", count)
    path, base = input_request("native", False)
    count_path = path.replace(":generateContent", ":countTokens")
    rejected = await http.post(
        count_path, json={"generateContentRequest": {**base, **native}}
    )
    assert rejected.status_code == 400 and "functionDeclarations" in rejected.text
    count.assert_not_awaited()
    counted = await http.post(
        count_path,
        json={
            "generateContentRequest": {
                **base,
                "generationConfig": native["generationConfig"],
            }
        },
    )
    assert counted.json() == {"totalTokens": 9}
    count.assert_awaited_once()


def _tool(schema, *, native=True):
    return codec.encode_function_declaration_to_wire(
        {"name": "choose", "parameters": schema}, native_schema=native
    )


def test_only_selected_direct_parameters_use_typed_dialect():
    direct = {"name": "choose", "parameters": _REF}
    for declaration, expected in [
        ({"function": direct, **direct}, [6]),
        ({"name": "choose", "parameters": {}, "parametersJsonSchema": _REF}, [6]),
        ({"name": "choose", "parameters_json_schema": _REF}, [6]),
        ({"name": "choose", "input_schema": _REF}, [6]),
        ({"name": "choose", "parameters_schema": _REF}, [6]),
        ({**direct, "parametersJsonSchema": {"type": "INTEGER"}}, _SHADE_WIRE),
        ({**direct, "parameters": [3]}, [3]),
    ]:
        assert codec.encode_function_declaration_to_wire(
            declaration, native_schema=True
        ) == ["choose", None, expected]


def test_standard_ref_wins_without_reinterpreting_its_shadow_or_changing_siblings():
    sibling = {"description": "Local description."}
    both = {
        "properties": {
            "shade": {"$ref": "#/$defs/Standard", "ref": "#/defs/Absent", **sibling}
        },
        "$defs": {"Standard": _SHADE},
    }
    assert _tool(both) == _tool(both, native=False)
    assert codec.encode_response_schema_to_wire(
        both, native_schema=True
    ) == codec.encode_response_schema_to_wire(both)
    assert codec.encode_schema_to_wire(both, native_schema=True) == (
        codec.encode_schema_to_wire(
            {"properties": {"shade": {"allOf": [_SHADE, sibling]}}}
        )
    )


@pytest.mark.parametrize("root", [True, False], ids=["root", "nested"])
@pytest.mark.parametrize(
    "sibling", [{"description": "Local description."}, {"minLength": 4}]
)
def test_typed_refs_with_siblings_fall_back_without_synthesizing_allof(
    root: bool, sibling: dict[str, object]
):
    shape: dict[str, object]
    if root:
        schema = {**_REF, **sibling}
        shape = sibling
    else:
        schema = {
            "properties": {"shade": {"ref": _REF["ref"], **sibling}},
            "defs": _REF["defs"],
        }
        shape = {"properties": {"shade": sibling}}
    note = json.dumps(schema, separators=(",", ":"))
    expected = codec.encode_schema_to_wire(shape)
    assert _tool(schema) == [
        "choose",
        f"\nArguments must follow this JSON Schema: {note}",
        expected,
    ]
    description = sibling.get("description", "") if root else ""
    expected[SchemaIndex.DESCRIPTION] = (
        f"{description}\nThe response must follow this JSON Schema: {note}".strip()
    )
    assert codec.encode_response_schema_to_wire(schema, native_schema=True) == expected


def test_referenced_tool_required_completion_and_literal_data_match_inline():
    literal = {"ref": "#/defs/Absent", "defs": {"value": 3}}

    def object_schema(leaf):
        return {
            "type": "OBJECT",
            "properties": {
                "ref": {"type": "ARRAY", "items": {"anyOf": [leaf]}},
                "defs": {"type": "STRING", "example": literal, "default": literal},
            },
            "required": ["ref", "missing"],
            "examples": [literal],
            "other": {"properties": {"literal": literal}},
        }

    typed = {
        "ref": "#/defs/Object",
        "defs": {
            "Object": object_schema({"ref": "#/defs/Palette"}),
            "Palette": _SHADE,
            "Unused": literal,
        },
    }
    before = json.dumps(typed)
    inline = object_schema(_SHADE)
    assert _tool(typed) == _tool(inline, native=False)
    assert codec.encode_response_schema_to_wire(
        typed, native_schema=True
    ) == codec.encode_response_schema_to_wire(inline)
    assert json.dumps(typed) == before


@pytest.mark.parametrize(
    ("reference", "defs"),
    [
        ("#/defs/Missing", {}),
        ("#/defs/S", {"S": {"ref": "#/defs/S"}}),
        ("#/other", {"S": _SHADE}),
        ("https://fixture.invalid/schema", {"S": _SHADE}),
        ("#/defs/S/properties/p", {"S": {"properties": {"p": _SHADE}}}),
        ("#/defs/~2", {"~2": _SHADE}),
        ("#/defs/S", {"S": [_SHADE]}),
        (
            "#/defs/0",
            {**{str(i): {"ref": f"#/defs/{i + 1}"} for i in range(65)}, "65": _SHADE},
        ),
    ],
)
def test_unrepresentable_native_refs_take_shape_and_original_note_fallback(
    reference, defs
):
    schema = {"ref": reference, "defs": defs}
    note = json.dumps(schema, separators=(",", ":"))
    assert _tool(schema) == [
        "choose",
        f"\nArguments must follow this JSON Schema: {note}",
        [6],
    ]
    assert codec.encode_response_schema_to_wire(schema, native_schema=True) == [
        6,
        None,
        f"The response must follow this JSON Schema: {note}",
    ]
