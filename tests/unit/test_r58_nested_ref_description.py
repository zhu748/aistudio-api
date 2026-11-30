"""A description on a Pydantic enum field is guidance, not an object constraint."""

import json
from copy import deepcopy
from enum import StrEnum
from typing import Any

import anthropic
import pytest
from pydantic import BaseModel, ConfigDict, Field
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
from test_r51_native_typed_schema_refs import (
    _declaration,
    _response_schema,
    captured as captured,
)

from aistudio_api.application import schema_wire_codec as codec
from aistudio_api.infrastructure.gateway.wire_spec import SchemaIndex

_GUIDE = "  Choose a shade: 藍 / e\u0301.\n"
_ENUM = {"type": "string", "enum": ["teal", "plum"]}
_REF = {"$ref": "#/$defs/Shade", "description": _GUIDE}


class Shade(StrEnum):
    TEAL = "teal"
    PLUM = "plum"


class Card(BaseModel):
    model_config = ConfigDict(extra="forbid")
    shade: Shade = Field(description=_GUIDE)
    row: int


def _schema(field, definitions=None) -> dict[str, object]:
    return {
        "$defs": {"Shade": _ENUM} if definitions is None else definitions,
        "properties": {"shade": field},
    }


def _note(schema):
    return json.dumps(schema, ensure_ascii=False, separators=(",", ":"))


@pytest.mark.parametrize("stream", [False, True], ids=["unary", "sse"])
async def test_sdk_described_enum_matches_typed_parse_wire(
    captured, wire_source, stream
):
    _, sent = captured
    card = Card(shade=Shade.TEAL, row=2)
    wire_source.raw = wire(chunk([text(card.model_dump_json())], 1))
    source = Card.model_json_schema()
    assert source["properties"]["shade"] == _REF
    before = deepcopy(source)

    # Only the stock helper's JSON declaration leaves this function. No runner
    # or callable is registered, and the simulated response contains just text.
    @anthropic.beta_tool(name="choose", description="Read a card.", input_schema=Card)
    def choose(shade: Shade, row: int) -> str:
        raise AssertionError("schema-only declaration")

    tool = choose.to_dict()
    assert tool["input_schema"] == source
    async with claude_sdk(app) as client:
        options: dict[str, Any] = {
            "model": MODEL,
            "max_tokens": 48,
            "messages": [{"role": "user", "content": "Read this card."}],
            "tools": [tool],
        }
        if stream:
            async with client.beta.messages.stream(**options) as events:
                message = await events.get_final_message()
        else:
            message = await client.beta.messages.create(**options)
        assert message.stop_reason == "end_turn"
        (block,) = message.content
        assert block.type == "text" and Card.model_validate_json(block.text) == card

    async with openai_sdk(app) as client:
        base: dict[str, Any] = {"model": MODEL, "input": "Read this card."}
        explicit: dict[str, Any] = {
            **base,
            "text": {
                "format": {
                    "type": "json_schema",
                    "name": "Card",
                    "strict": True,
                    "schema": source,
                }
            },
            "tools": [
                {
                    "type": "function",
                    "name": "choose",
                    "description": "Read a card.",
                    "strict": True,
                    "parameters": source,
                }
            ],
        }
        if stream:
            async with client.responses.stream(**explicit) as events:
                response = await events.get_final_response()
            async with client.responses.stream(**base, text_format=Card) as events:
                parsed = await events.get_final_response()
        else:
            response = await client.responses.create(**explicit)
            parsed = await client.responses.parse(**base, text_format=Card)
        assert response.status == parsed.status == "completed"
        assert (
            Card.model_validate_json(response.output_text)
            == parsed.output_parsed
            == card
        )

    claude, responses, typed = sent
    oracle = _response_schema(typed)
    names = ["shade", "row"]
    assert oracle[SchemaIndex.PROPERTIES] == [
        ["shade", [1, None, _GUIDE, None, ["teal", "plum"]]],
        ["row", [3]],
    ]
    assert (
        oracle[SchemaIndex.REQUIRED] == oracle[SchemaIndex.PROPERTY_ORDERING] == names
    )
    assert _response_schema(responses) == oracle
    assert (
        _declaration(claude)
        == _declaration(responses)
        == [
            "choose",
            "Read a card.\nArguments must follow this JSON Schema: " + _note(before),
            oracle,
        ]
    )
    assert source == before and tool["input_schema"] == before


@pytest.mark.parametrize("matching_description", [False, True])
def test_escaped_definition_and_enum_values_keep_exact_spelling(matching_description):
    values = ["blue", " ", "é", "e\u0301"]
    target = {"type": "string", "title": "A shade", "enum": values}
    if matching_description:
        target["description"] = _GUIDE
    source = _schema(
        {"description": _GUIDE, "$ref": "#/$defs/Shade~1~0"}, {"Shade/~": target}
    )
    before = deepcopy(source)
    result = codec.encode_schema_to_wire(source)
    assert result[SchemaIndex.PROPERTIES] == [
        ["shade", [1, None, _GUIDE, None, values]]
    ]
    assert source == before


def test_two_fields_cannot_change_each_others_or_the_formats_description():
    bare = {"$ref": _REF["$ref"]}
    source = {
        "$defs": {"Shade": _ENUM},
        "properties": {
            "first": _REF,
            "second": {**bare, "description": "Other."},
            "bare": bare,
        },
    }
    before = deepcopy(source)
    root = codec.encode_response_schema_to_wire(source, format_description="Root.")
    assert root[SchemaIndex.DESCRIPTION] == "Root."
    assert root[SchemaIndex.PROPERTIES] == [
        [name, [1, None, desc, None, ["teal", "plum"]]]
        for name, desc in (("first", _GUIDE), ("second", "Other."), ("bare", None))
    ]
    assert source == before


@pytest.mark.parametrize(
    "target",
    [
        True,
        {},
        {"type": "string"},
        {"enum": ["teal"]},
        {**_ENUM, "type": "STRING"},
        {**_ENUM, "type": ["string"]},
        {"type": "integer", "enum": [1, 2]},
        {**_ENUM, "enum": []},
        {**_ENUM, "enum": ["", "teal"]},
        {**_ENUM, "enum": ["blue", 1]},
        {**_ENUM, "enum": ["blue", {}]},
        {**_ENUM, "enum": ["blue", "blue"]},
        {**_ENUM, "enum": ["blue", "\ud800"]},
        {**_ENUM, "title": 1},
        {**_ENUM, "title": "\udfff"},
        {**_ENUM, "description": None},
        {**_ENUM, "description": _GUIDE.strip()},
        {**_ENUM, "minLength": 3},
        {**_ENUM, "default": "teal"},
        {**_ENUM, "$defs": {}},
        {"$ref": "#/$defs/Other"},
        {"anyOf": [_ENUM, {"type": "null"}]},
    ],
)
def test_original_target_must_be_a_plain_unambiguous_string_enum(target):
    defs = {"Shade": target, "Other": _ENUM}
    legacy = {"allOf": [{"$ref": _REF["$ref"]}, {"description": _GUIDE}]}
    assert codec.encode_schema_to_wire(
        _schema(_REF, defs)
    ) == codec.encode_schema_to_wire(_schema(legacy, defs))


@pytest.mark.parametrize("size", [256, 257])
def test_large_enum_stays_intact_without_an_unbounded_projection(size):
    enum = {"type": "string", "enum": [str(i) for i in range(size)]}
    defs = {"Shade": enum}
    guide = {"description": _GUIDE}
    expected = {**enum, **guide} if size == 256 else {"allOf": [enum, guide]}
    assert codec.encode_schema_to_wire(
        _schema(_REF, defs)
    ) == codec.encode_schema_to_wire(_schema(expected, defs))


@pytest.mark.parametrize(
    "sibling",
    [
        {"description": value}
        for value in (None, 3, True, {}, [], "", "  \t\u2003", "\udfff")
    ]
    + [
        {"title": "Shade"},
        {"description": _GUIDE, "title": "Shade"},
        {"description": _GUIDE, "minLength": 4},
        {"description": _GUIDE, "type": "object"},
        {"description": _GUIDE, "$comment": "metadata"},
        {"description": _GUIDE, "$defs": {}},
        {"description": _GUIDE, "ref": "#/defs/Native"},
    ],
)
def test_other_siblings_keep_their_original_intersection(sibling):
    reference = {"$ref": _REF["$ref"]}
    assert codec.encode_schema_to_wire(
        _schema({**reference, **sibling})
    ) == codec.encode_schema_to_wire(_schema({"allOf": [reference, sibling]}))


@pytest.mark.parametrize(
    ("reference", "extra"),
    [
        ("#/definitions/Shade", {"definitions": {"Shade": _ENUM}}),
        ("#/other", {"other": _ENUM}),
        ("#/$defs/Outer/foo", {"$defs": {"Outer": {"foo": _ENUM}}}),
        ("#/$defs/~2", {"$defs": {"~2": _ENUM}}),
        ("#/$defs/", {"$defs": {"": _ENUM}}),
        ("#/$defs/A%20B", {"$defs": {"A%20B": _ENUM, "A B": {"type": "integer"}}}),
        ("#/$defs/\ud800", {"$defs": {"\ud800": _ENUM}}),
    ],
)
def test_reference_must_name_one_canonical_root_definition(reference, extra):
    ref = {"$ref": reference}
    guide = {"description": _GUIDE}
    old = _schema({"allOf": [ref, guide]})
    assert codec.encode_schema_to_wire(
        {**_schema({**ref, **guide}), **extra}
    ) == codec.encode_schema_to_wire({**old, **extra})


def test_only_named_properties_in_ordinary_schema_positions_are_lifted():
    obj = {"properties": {"shade": _REF}}
    ref = {"$ref": "#/$defs/Card"}
    legacy_field = {"allOf": [{"$ref": _REF["$ref"]}, {"description": _GUIDE}]}
    old_obj = {"properties": {"shade": legacy_field}}
    props = {
        "": _REF,
        "object": obj,
        "array": {"items": obj},
        "item": {"items": _REF},
        "alternative": {"anyOf": [obj, _REF, {"type": "null"}]},
        "referenced": ref,
        "ref_siblings": {**ref, **obj},
        "literal": {"type": "string", "default": obj},
    }
    base = {"$defs": {"Shade": _ENUM, "Card": obj}}
    expected = {
        **props,
        "": legacy_field,
        "object": {"properties": {"shade": {**_ENUM, "description": _GUIDE}}},
        "array": {"items": {"properties": {"shade": {**_ENUM, "description": _GUIDE}}}},
        "item": {"items": legacy_field},
        "alternative": {"anyOf": [old_obj, legacy_field, {"type": "null"}]},
        "referenced": {"properties": {"shade": {**_ENUM, "description": _GUIDE}}},
        "ref_siblings": {"allOf": [old_obj, old_obj]},
    }
    assert codec.encode_schema_to_wire(
        {**base, "properties": props}
    ) == codec.encode_schema_to_wire({**base, "properties": expected})
    root: dict[str, object] = {**base, **ref, "description": _GUIDE}
    assert codec.encode_schema_to_wire(root) == codec.encode_schema_to_wire(
        {**base, "allOf": [old_obj, {"description": _GUIDE}]}
    )


@pytest.mark.parametrize("native_first", [False, True])
def test_dialect_caches_keep_source_note_and_isolate_their_results(
    monkeypatch, native_first
):
    monkeypatch.setattr(codec, "_declaration_cache", {})
    source = _schema(_REF)
    decl = {"name": "choose", "parameters": source, "strict": True}
    before = deepcopy(decl)
    inline = codec.encode_schema_to_wire(_schema({**_ENUM, "description": _GUIDE}))
    old = codec.encode_schema_to_wire(
        _schema({"allOf": [_ENUM, {"description": _GUIDE}]})
    )
    for native in (native_first, not native_first) * 2:
        actual = codec.encode_function_declaration_to_wire(decl, native_schema=native)
        assert actual == [
            "choose",
            "\nArguments must follow this JSON Schema: " + _note(source),
            old if native else inline,
        ]
        parameters = actual[2]
        assert isinstance(parameters, list)
        parameters.clear()
    assert decl == before


@pytest.mark.parametrize(
    "bad_ref", ["#/$defs/Missing", "#/$defs/Cycle", "urn:example:missing"]
)
def test_failed_resolution_keeps_old_shape_and_original_source_note(bad_ref):
    source = _schema(_REF, {"Shade": _ENUM, "Cycle": {"$ref": "#/$defs/Cycle"}})
    fields = source["properties"]
    assert isinstance(fields, dict)
    fields["other"] = {"$ref": bad_ref}
    expected = [["shade", [6, None, _GUIDE]], ["other", [6]]]
    response = codec.encode_response_schema_to_wire(source)
    assert response[SchemaIndex.PROPERTIES] == expected
    assert response[
        SchemaIndex.DESCRIPTION
    ] == "The response must follow this JSON Schema: " + _note(source)
    declaration = codec.encode_function_declaration_to_wire(
        {"name": "choose", "parameters": source}
    )
    assert declaration[1] == "\nArguments must follow this JSON Schema: " + _note(
        source
    )
    assert (
        isinstance(declaration[2], list)
        and declaration[2][SchemaIndex.PROPERTIES] == expected
    )


def test_expansion_charges_ref_target_and_sibling_once():
    props = {str(i): _REF for i in range(3333)}
    source = {"$defs": {"Shade": _ENUM}, "properties": props}
    leaves = codec.encode_schema_to_wire(source)[SchemaIndex.PROPERTIES]
    assert isinstance(leaves, list) and len(leaves) == 3333
    props["next"] = _REF
    with pytest.raises(ValueError, match="complexity limit"):
        codec.encode_schema_to_wire(source)
