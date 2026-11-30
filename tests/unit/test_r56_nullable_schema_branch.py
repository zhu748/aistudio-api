"""Optional Pydantic fields have the same wire constraints in either SDK."""

import json
from copy import deepcopy
from typing import Annotated, Any

import openai
import pytest
from google import genai
from google.genai import types
from pydantic import BaseModel, Field
from test_ordered_tool_routes import (
    MODEL,
    app,
    call,
    chunk,
    text,
    wire,
    wire_source as wire_source,
)
from test_r14_chat_detail_owners import _sdk as openai_sdk
from test_r51_native_typed_schema_refs import (
    _HEADERS,
    _URL,
    _declaration,
    _response_schema,
    captured as captured,
)

from aistudio_api.application import schema_wire_codec as codec
from aistudio_api.infrastructure.gateway.wire_spec import SchemaIndex


class Detail(BaseModel):
    tag: str


class Bounds(BaseModel):
    rank: Annotated[int, Field(ge=0, le=11)] | None = Field(description="Card rank.")
    code: Annotated[str, Field(min_length=2, max_length=6, pattern="^[a-z]+$")] | None
    detail: Detail | None


@pytest.mark.parametrize("protocol", ["chat", "responses"])
@pytest.mark.parametrize("stream", [False, True], ids=["unary", "sse"])
async def test_stock_parse_helpers_preserve_nullable_field_constraints(
    captured, wire_source, protocol, stream
):
    http, sent = captured
    empty = Bounds(rank=None, code=None, detail=None)
    filled = Bounds(rank=7, code="row", detail=Detail(tag="card"))
    wire_source.raw = wire(chunk([text(empty.model_dump_json())], 1))
    options = types.HttpOptions(
        base_url=_URL, api_version="v1beta", httpx_async_client=http, headers=_HEADERS
    )
    async with genai.Client(api_key="fixture", http_options=options).aio as sdk:
        reply = await sdk.models.generate_content(
            model=MODEL,
            contents="Read the card.",
            config=types.GenerateContentConfig(
                response_schema=Bounds,
                response_mime_type="application/json",
                automatic_function_calling=types.AutomaticFunctionCallingConfig(
                    disable=True
                ),
            ),
        )
        assert reply.parsed == empty

    # These are simulated output bytes, not a registered/executed function.
    wire_source.raw = wire(
        chunk(
            [text(empty.model_dump_json()), call("record", filled.model_dump(), "A")], 1
        )
    )
    params: dict[str, Any] = {"model": MODEL}
    async with openai_sdk(app) as sdk:
        if protocol == "chat":
            tool = openai.pydantic_function_tool(Bounds, name="record")
            strict_source = tool["function"].get("parameters")
            params.update(
                messages=[{"role": "user", "content": "Read the card."}],
                tools=[tool],
                response_format=Bounds,
            )
            if stream:
                async with sdk.chat.completions.stream(**params) as events:
                    chat = await events.get_final_completion()
            else:
                chat = await sdk.chat.completions.parse(**params)
            message = chat.choices[0].message
            assert message.parsed == empty and message.tool_calls
            fn = message.tool_calls[0]
            assert fn.type == "function" and fn.function.parsed_arguments == filled
        else:
            tool = openai.pydantic_responses_function_tool(Bounds, name="record")
            strict_source = tool["parameters"]
            params.update(input="Read the card.", tools=[tool], text_format=Bounds)
            if stream:
                async with sdk.responses.stream(**params) as events:
                    response = await events.get_final_response()
            else:
                response = await sdk.responses.parse(**params)
            assert response.output_parsed == empty
            assert [
                item.parsed_arguments
                for item in response.output
                if item.type == "function_call"
            ] == [filled]

    native, actual = sent
    oracle = _response_schema(native)
    leaves = dict(oracle[SchemaIndex.PROPERTIES])
    assert all(value[SchemaIndex.NULLABLE] is True for value in leaves.values())
    assert leaves["rank"][SchemaIndex.DESCRIPTION] == "Card rank."
    assert leaves["rank"][SchemaIndex.MINIMUM : SchemaIndex.MAXIMUM + 1] == [0, 11]
    assert leaves["code"][SchemaIndex.MIN_LENGTH : SchemaIndex.PATTERN + 1] == [
        2,
        6,
        "^[a-z]+$",
    ]
    assert leaves["detail"][SchemaIndex.REQUIRED] == ["tag"]
    assert leaves["detail"][SchemaIndex.PROPERTIES] == [["tag", [1]]]
    assert _response_schema(actual) == oracle
    assert isinstance(strict_source, dict)
    fields = strict_source["properties"]
    assert isinstance(fields, dict)
    assert fields["rank"]["anyOf"] == [
        {"maximum": 11, "minimum": 0, "type": "integer"},
        {"type": "null"},
    ]
    assert fields["detail"]["anyOf"] == [{"$ref": "#/$defs/Detail"}, {"type": "null"}]
    note = json.dumps(strict_source, separators=(",", ":"))
    assert _declaration(actual) == [
        "record",
        f"\nArguments must follow this JSON Schema: {note}",
        oracle,
    ]


_INT: dict[str, object] = {"type": "integer", "minimum": -2, "maximum": 9}
_NULL: dict[str, object] = {"type": "null"}
_PAIR: dict[str, object] = {"anyOf": [_INT, _NULL]}


@pytest.mark.parametrize("null_first", [False, True])
@pytest.mark.parametrize(
    "concrete",
    [
        {"type": "boolean"},
        {"type": "number", "minimum": 0.5},
        {"type": "string", "minLength": 1, "maxLength": 3, "pattern": "^a"},
        {"type": "array", "minItems": 1, "maxItems": 2, "items": _INT},
        {
            "type": "object",
            "minProperties": 1,
            "maxProperties": 2,
            "properties": {"n": _INT},
            "required": ["n"],
            "additionalProperties": False,
        },
    ],
)
def test_nullable_wire_preserves_concrete_constraints_and_matching_annotations(
    concrete, null_first
):
    leaf = {**concrete, "title": "Record", "description": "Record."}
    members = [_NULL, leaf] if null_first else [leaf, _NULL]
    wrapper = {"anyOf": members, "title": "Record", "description": "Record."}
    assert codec.encode_schema_to_wire(wrapper) == codec.encode_schema_to_wire(
        {**leaf, "nullable": True}
    )


@pytest.mark.parametrize(
    "schema",
    [
        {"anyOf": [_NULL, _NULL]},
        {"anyOf": [_NULL, _INT, {"type": "boolean"}]},
        {"anyOf": [_NULL, {}]},
        {"anyOf": [_NULL, True]},
        {"anyOf": [_INT, {"type": "NULL"}]},
        {"anyOf": [_INT, {**_NULL, "title": "Null"}]},
        {"anyOf": [_INT, {**_NULL, "$defs": {}}]},
        {"anyOf": [_NULL, {"type": "int"}]},
        {"anyOf": [_NULL, {"type": ["string", "integer"]}]},
        {"anyOf": [_NULL, {**_INT, "const": 2}]},
        {"anyOf": [_NULL, {**_INT, "enum": [1, 4]}]},
        {"anyOf": [_NULL, {**_INT, "enum": [1, None]}]},
        {"anyOf": [_NULL, {**_INT, "anyOf": [{"type": "number"}]}]},
        {"anyOf": [_NULL, {**_INT, "nullable": False}]},
        {"anyOf": [_NULL, {**_INT, "format": "tag"}]},
        {"anyOf": [_NULL, {**_INT, "minLength": 2}]},
        {"anyOf": [_NULL, {**_INT, "maximum": float("inf")}]},
        {"anyOf": [_NULL, {"type": "object", "additionalProperties": True}]},
        {"anyOf": [_NULL, {"type": "object", "properties": {"blocked": False}}]},
        {"anyOf": [_NULL, {"type": "object", "properties": {"x": 7}}]},
        {"anyOf": [_NULL, {"type": "object", "properties": {"x": {"type": "object"}}}]},
        {"anyOf": [_NULL, {"type": "array", "items": {"type": 7}}]},
        {"anyOf": [_NULL, {"type": "array", "items": {**_INT, "enum": [1, 4]}}]},
        {
            "anyOf": [
                _NULL,
                {
                    "type": "object",
                    "properties": {"a": _INT, "b": _INT},
                    "required": ["a", "a"],
                },
            ]
        },
        {
            "anyOf": [
                _NULL,
                {"type": "object", "properties": {"a": _INT}, "required": ["b"]},
            ]
        },
        {
            "anyOf": [
                _NULL,
                {"type": "object", "properties": {"": _INT}, "required": [""]},
            ]
        },
        {"anyOf": [_NULL, {"type": "string", "maxLength": True}]},
        {"anyOf": [_NULL, {**_INT, "title": 1}]},
        {"anyOf": [_NULL, {**_INT, "title": "B"}], "title": "A"},
        {"anyOf": [_NULL, {**_INT, "description": "B"}], "description": "A"},
        {**_PAIR, "nullable": True},
        {**_PAIR, "default": None},
        {**_PAIR, "enum": [3]},
        {**_PAIR, "const": None},
        {**_PAIR, "minimum": 0},
        {**_PAIR, "extra": True},
        {**_PAIR, "title": None},
        {"anyOf": [{"$ref": "#/$defs/N"}, _NULL], "$defs": {"N": _INT}},
    ],
)
def test_only_an_unambiguous_pair_is_collapsed(schema):
    # The existing any_of alias writes the same wire alternatives; it is not
    # an ordinary JSON Schema anyOf and must not start the new projection.
    legacy = {**schema, "any_of": schema["anyOf"]}
    del legacy["anyOf"]
    actual = codec.encode_schema_to_wire(schema)
    assert actual == codec.encode_schema_to_wire(legacy)
    assert actual[SchemaIndex.ANY_OF]


def test_reference_may_supply_the_type_but_not_the_original_bare_null():
    props = {
        "target": {"$ref": "#/$defs/Optional"},
        "ref_to_null": {"anyOf": [_INT, {"$ref": "#/$defs/Null"}]},
        "ref_sibling": {"$ref": "#/$defs/N", **_PAIR},
        "ref_branch_sibling": {"anyOf": [{"$ref": "#/$defs/N", "title": "N"}, _NULL]},
    }
    schema: dict[str, object] = {
        "properties": props,
        "$defs": {"N": _INT, "Null": _NULL, "Optional": _PAIR},
    }
    entries = codec.encode_schema_to_wire(schema)[SchemaIndex.PROPERTIES]
    assert isinstance(entries, list)
    values = dict(entries)
    compact = codec.encode_schema_to_wire({**_INT, "nullable": True})
    legacy = codec.encode_schema_to_wire({"any_of": [_INT, _NULL]})
    assert values["target"] == compact
    assert values["ref_to_null"] == legacy
    assert values["ref_sibling"][SchemaIndex.ALL_OF] == [
        codec.encode_schema_to_wire(_INT),
        legacy,
    ]
    assert values["ref_branch_sibling"][SchemaIndex.ANY_OF][-1] == [6]


def test_non_anyof_spellings_and_literal_values_keep_their_wire():
    for name, slot in (("oneOf", SchemaIndex.ONE_OF), ("allOf", SchemaIndex.ALL_OF)):
        assert codec.encode_schema_to_wire({name: [_NULL, _INT]})[slot] == [
            [6],
            codec.encode_schema_to_wire(_INT),
        ]
    assert codec.encode_schema_to_wire(_NULL) == [6]
    assert codec.encode_schema_to_wire({"type": ["integer", "null"]}) == [
        3,
        None,
        None,
        True,
    ]
    schema = {"type": "string", "default": _PAIR, "examples": [_PAIR]}
    assert codec.encode_schema_to_wire(schema) == [1, None, f"(default: {_PAIR})"]


def test_native_scope_original_strict_note_and_cache_isolation(monkeypatch):
    monkeypatch.setattr(codec, "_declaration_cache", {})
    source = {"type": "object", "allOf": [_PAIR]}  # JSON-only child of a native root
    decl = {"name": "record", "parameters": source, "strict": True}
    before = deepcopy(decl)
    note = json.dumps(source, separators=(",", ":"))
    compact = codec.encode_schema_to_wire({**_INT, "nullable": True})
    legacy = codec.encode_schema_to_wire({"any_of": [_INT, _NULL]})
    for native in (True, False, True, False):
        result = codec.encode_function_declaration_to_wire(decl, native_schema=native)
        assert result[1] == f"\nArguments must follow this JSON Schema: {note}"
        root = result[2]
        assert isinstance(root, list) and root[SchemaIndex.ALL_OF] == [
            legacy if native else compact
        ]
        root.clear()  # A caller must not change subsequent cache results.
    assert codec.encode_function_declaration_to_wire(
        {"name": "record", "parametersJsonSchema": _PAIR}, native_schema=True
    ) == ["record", None, compact]
    assert decl == before


def test_failed_resolution_keeps_the_old_shape_and_source_note():
    source: dict[str, object] = {
        "properties": {"ok": _PAIR, "missing": {"$ref": "#/$defs/Missing"}}
    }
    note = json.dumps(source, separators=(",", ":"))
    response = codec.encode_response_schema_to_wire(source)
    assert (
        response[SchemaIndex.DESCRIPTION]
        == f"The response must follow this JSON Schema: {note}"
    )
    null_shape = {
        "type": "string",
        "description": "The value must be JSON null",
        "nullable": True,
    }
    fallback = codec.encode_schema_to_wire({"any_of": [_INT, null_shape]})
    assert response[SchemaIndex.PROPERTIES] == [["ok", fallback], ["missing", [6]]]
    decl = codec.encode_function_declaration_to_wire(
        {"name": "record", "parameters": source}
    )
    assert decl[1] == f"\nArguments must follow this JSON Schema: {note}"
    assert (
        isinstance(decl[2], list)
        and decl[2][SchemaIndex.PROPERTIES] == response[SchemaIndex.PROPERTIES]
    )


@pytest.mark.parametrize("budget", ["depth", "nodes"])
def test_original_alternatives_still_consume_the_expansion_budget(budget):
    source: dict[str, object]
    if budget == "depth":
        source = _PAIR
        for _ in range(63):
            source = {"items": source}
    else:
        source = {"properties": {str(i): _PAIR for i in range(2500)}}
    with pytest.raises(ValueError, match="complexity limit"):
        codec.encode_schema_to_wire(source)
