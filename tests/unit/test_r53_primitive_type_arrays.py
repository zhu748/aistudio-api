"""Pydantic's two spellings of a plain primitive union describe the same values."""

import json
from copy import deepcopy

import pytest
from google import genai
from google.genai import types
from pydantic import BaseModel, Field
from test_ordered_tool_routes import (
    MODEL,
    app,
    chunk,
    text,
    wire,
    wire_source as wire_source,
)
from test_r14_chat_detail_owners import _sdk as openai_sdk
from test_r14_claude_input_owners import _sdk as claude_sdk
from test_r15_result_owners import _call, _output
from test_r51_native_typed_schema_refs import (
    _HEADERS,
    _URL,
    _declaration,
    _response_schema,
    captured as captured,
)

from aistudio_api.application import schema_wire_codec as codec
from aistudio_api.infrastructure.gateway.wire_spec import SchemaIndex, TopLevelIndex


class Criteria(BaseModel):
    n: str | int = Field(description="A label or row number.")


def _sdk(protocol, http):
    if protocol == "native":
        return genai.Client(
            api_key="fixture",
            http_options=types.HttpOptions(
                base_url=_URL,
                api_version="v1beta",
                httpx_async_client=http,
                headers=_HEADERS,
            ),
        ).aio
    return claude_sdk(app) if protocol == "claude" else openai_sdk(app)


async def _submit(sdk, protocol, schema):
    if protocol == "native":
        reply = await sdk.models.generate_content(
            model=MODEL,
            contents="Read the row.",
            config=types.GenerateContentConfig(
                tools=[
                    types.Tool(
                        function_declarations=[
                            types.FunctionDeclaration(
                                name="lookup", parameters_json_schema=schema
                            )
                        ]
                    )
                ],
                automatic_function_calling=types.AutomaticFunctionCallingConfig(
                    disable=True
                ),
            ),
        )
        return reply.text
    call, _ = _call(protocol, "lookup", 7)
    result, _ = _output(protocol, "Seven.", "lookup")
    history = [{"role": "user", "content": "Read the row."}, call, result]
    function = {"name": "lookup", "parameters": schema}
    fmt = {"name": "Criteria", "schema": schema}
    if protocol == "chat":
        reply = await sdk.chat.completions.create(
            model=MODEL,
            messages=history,
            tools=[{"type": "function", "function": function}],
            response_format={"type": "json_schema", "json_schema": fmt},
        )
        return reply.choices[0].message.content
    if protocol == "responses":
        reply = await sdk.responses.create(
            model=MODEL,
            input=history,
            tools=[{"type": "function", **function}],
            text={"format": {"type": "json_schema", **fmt}},
        )
        return reply.output_text
    reply = await sdk.messages.create(
        model=MODEL,
        max_tokens=32,
        messages=history,
        tools=[{"name": "lookup", "input_schema": schema}],
    )
    return reply.content[0].text


@pytest.mark.parametrize("protocol", ["native", "chat", "responses", "claude"])
async def test_stock_clients_preserve_both_union_branches(
    captured, wire_source, protocol
):
    http, sent = captured
    wire_source.raw = wire(chunk([text('{"n":7}')], 1))
    plain = Criteria.model_json_schema()
    compact = Criteria.model_json_schema(union_format="primitive_type_array")
    assert compact["properties"]["n"]["type"] == ["string", "integer"]
    before = deepcopy(compact)
    async with _sdk(protocol, http) as sdk:
        for schema in (plain, compact):
            assert (
                Criteria.model_validate_json(await _submit(sdk, protocol, schema)).n
                == 7
            )
    assert compact == before
    explicit, actual = sent
    if protocol != "native":
        _, [call] = _call(protocol, "lookup", 7)
        _, [result] = _output(protocol, "Seven.", "lookup")
        contents = actual[TopLevelIndex.CONTENTS]
        assert contents[1][0] == [call.to_wire()]
        assert contents[2][0] == [result.to_wire()]
    assert actual == explicit
    parameters = _declaration(actual)[2]
    (prop,) = parameters[SchemaIndex.PROPERTIES]
    key, leaf = prop
    assert key == "n" and parameters[SchemaIndex.REQUIRED] == ["n"]
    assert leaf[SchemaIndex.TYPE] == 1 and leaf[SchemaIndex.ANY_OF] == [[1], [3]]
    assert leaf[SchemaIndex.DESCRIPTION] == "A label or row number."
    if protocol in ("chat", "responses"):
        assert _response_schema(actual) == parameters
    else:
        assert _response_schema(actual) is None


@pytest.mark.parametrize(
    "types_",
    [
        ["integer", "string"],
        ["boolean", "number", "integer", "string"],
    ],
)
def test_primitive_unions_keep_all_branches_in_input_order(types_):
    compact = {"type": types_, "title": "N", "description": "Record."}
    ordinary = {
        "anyOf": [{"type": t} for t in types_],
        "title": "N",
        "description": "Record.",
    }
    expected = codec.encode_schema_to_wire(ordinary)
    assert codec.encode_schema_to_wire(compact) == expected
    assert expected[SchemaIndex.ANY_OF] == [
        [codec.SCHEMA_TYPE_CODES[t]] for t in types_
    ]


@pytest.mark.parametrize(
    ("types_", "old"),
    [
        (["integer", "null"], {"type": "integer", "nullable": True}),
        (["null", "boolean", "string"], {"type": "boolean", "nullable": True}),
        (["string", "string"], {"type": "string"}),
        (["string", "object"], {"type": "string"}),
        (["array", "integer"], {"type": "array"}),
        (["string", "INTEGER"], {"type": "string"}),
        (["bool", "integer"], {"type": "boolean"}),
        (["string", {"type": "integer"}], {"type": "string"}),
        (["string"], {"type": "string"}),
        ([], {"type": "string"}),
    ],
)
def test_other_type_arrays_keep_existing_encoding(types_, old):
    assert codec.encode_schema_to_wire({"type": types_}) == codec.encode_schema_to_wire(
        old
    )


@pytest.mark.parametrize(
    "extra",
    [
        {"minLength": 2},
        {"minimum": 5},
        {"enum": ["7"]},
        {"format": "label"},
        {"anyOf": [{"type": "boolean"}]},
        {"one_of": [{"type": "number"}]},
        {"allOf": [{"type": "string"}]},
        {"ref": "#/defs/Missing"},
        {"default": {"type": ["boolean", "string"]}},
        {"examples": ["7"]},
        {"title": 17},
        {"description": None},
        {"extra": True},
    ],
)
def test_siblings_other_than_string_annotations_keep_existing_encoding(extra):
    compact = {"type": ["string", "integer"], **extra}
    assert codec.encode_schema_to_wire(compact) == codec.encode_schema_to_wire(
        {**compact, "type": "string"}
    )


def test_ref_targets_but_not_ref_siblings_or_literal_values_are_schemas():
    compact = {"type": ["integer", "boolean"]}
    literal = {"type": ["boolean", "number"]}
    schema = {
        "properties": {
            "type": {"$ref": "#/$defs/V"},
            "default": {"$ref": "#/$defs/V", "type": ["string", "integer"]},
            "example": {"type": "string", "default": literal, "examples": [literal]},
        },
        "$defs": {"V": compact},
    }
    before = deepcopy(schema)
    result = codec.encode_schema_to_wire(schema)
    target = codec.encode_schema_to_wire(
        {"anyOf": [{"type": "integer"}, {"type": "boolean"}]}
    )
    entries = result[SchemaIndex.PROPERTIES]
    assert isinstance(entries, list)
    props = dict(entries)
    assert props["type"] == target
    assert props["default"][SchemaIndex.TYPE] == 6
    assert props["default"][SchemaIndex.ALL_OF] == [target, [1]]
    assert result[SchemaIndex.PROPERTY_ORDERING] == ["type", "default", "example"]
    assert props["example"][SchemaIndex.DESCRIPTION] == f"(default: {literal})"
    assert schema == before


def test_native_scalar_type_is_not_reinterpreted_or_shared_through_the_cache(
    monkeypatch,
):
    monkeypatch.setattr(codec, "_declaration_cache", {})
    compact = {"type": ["string", "integer"]}
    declaration = {"name": "lookup", "parameters": compact}
    ordinary = codec.encode_schema_to_wire(
        {"anyOf": [{"type": "string"}, {"type": "integer"}]}
    )
    for native in (True, False, True, False):
        assert codec.encode_function_declaration_to_wire(
            declaration, native_schema=native
        )[2] == ([1] if native else ordinary)
    typed_ref = {"ref": "#/defs/V", "defs": {"V": compact}}
    assert codec.encode_schema_to_wire(typed_ref, native_schema=True) == [1]


def test_json_only_combiner_does_not_change_the_enclosing_native_dialect():
    # An unsupported extension in a typed schema was already tolerated. It
    # must not turn its children into an explicit parametersJsonSchema input.
    native = {"type": "object", "allOf": [{"type": ["string", "integer"]}]}
    old_wire = codec.encode_schema_to_wire(
        {"type": "object", "allOf": [{"type": "string"}]}
    )
    assert codec.encode_response_schema_to_wire(native, native_schema=True) == old_wire
    assert (
        codec.encode_function_declaration_to_wire(
            {"name": "lookup", "parameters": native}, native_schema=True
        )[2]
        == old_wire
    )


def test_strict_declaration_embeds_the_original_compact_schema():
    schema = Criteria.model_json_schema(union_format="primitive_type_array")
    note = json.dumps(schema, separators=(",", ":"))
    tool = codec.encode_function_declaration_to_wire(
        {
            "name": "lookup",
            "description": "Read a row.",
            "parameters": schema,
            "strict": True,
        }
    )
    assert tool == [
        "lookup",
        f"Read a row.\nArguments must follow this JSON Schema: {note}",
        codec.encode_schema_to_wire(Criteria.model_json_schema()),
    ]
    assert json.dumps(schema, separators=(",", ":")) == note


def test_fallback_does_not_make_a_stripped_constraint_eligible():
    schema = {"type": ["string", "integer"], "$ref": "#/$defs/Missing"}
    note = json.dumps(schema, separators=(",", ":"))
    tool = codec.encode_function_declaration_to_wire(
        {"name": "lookup", "parameters": schema}
    )
    assert tool == ["lookup", f"\nArguments must follow this JSON Schema: {note}", [1]]
    response = codec.encode_response_schema_to_wire(schema)
    assert response == [1, None, f"The response must follow this JSON Schema: {note}"]


@pytest.mark.parametrize("budget", ["depth", "nodes"])
def test_synthetic_anyof_uses_the_same_expansion_budget_as_explicit_anyof(budget):
    leaves: tuple[dict[str, object], ...] = (
        {"anyOf": [{"type": "string"}, {"type": "integer"}]},
        {"type": ["string", "integer"]},
    )
    for leaf in leaves:
        schema: dict[str, object] = leaf
        if budget == "depth":
            for _ in range(63):
                schema = {"items": schema}
        else:
            schema = {"properties": {str(i): leaf for i in range(2500)}}
        with pytest.raises(ValueError, match="complexity limit"):
            codec.encode_schema_to_wire(schema)
