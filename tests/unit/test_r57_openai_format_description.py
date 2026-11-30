"""OpenAI's schema-format description is guidance for the output, not a schema field."""

import json
from copy import deepcopy

import pytest
from test_r12_chat_allowed_tools import sdk as sdk
from test_signed_part_roundtrip import ENDPOINT, MODEL, route as route, turn_params

from aistudio_api.api.dependencies import get_client
from aistudio_api.api.schemas_compat import (
    OpenAIChatCompletionRequest,
    OpenAIResponsesRequest,
)
from aistudio_api.application.compat_openai import openai_to_gemini_request
from aistudio_api.application.responses_service import responses_to_gemini_request
from aistudio_api.infrastructure.gateway.client import PreparedRequest
from aistudio_api.infrastructure.gateway.wire_codec import encode_request_body
from aistudio_api.infrastructure.gateway.wire_spec import (
    GenerationConfigIndex,
    JspbArray,
    SchemaIndex,
    TopLevelIndex,
)
from aistudio_api.infrastructure.gateway.wire_types import AistudioPart

_GUIDE = "  Match the shade: 藍 / e\u0301 🌿.\n"
_LEAF = {"type": "string", "description": "A catalog shade."}
_OBJECT = {
    "type": "object",
    "properties": {"shade": _LEAF},
    "required": ["shade"],
    "additionalProperties": False,
}
_NULLABLE = {"anyOf": [_OBJECT, {"type": "null"}]}
_REF = {"$ref": "#/$defs/Card", "$defs": {"Card": _OBJECT}}
_LOSSY = {**_OBJECT, "additionalProperties": True, "default": {"shade": "teal"}}
_FAILED = {"properties": {"shade": _LEAF, "extra": {"$ref": "#/$defs/Absent"}}}
_NOTE = "The response must follow this JSON Schema: "
_ANSWER = '{"shade":"teal"}'


@pytest.fixture
def bodies(route):
    sent = []

    async def prepare(*, signature_migration, **kwargs):
        body = encode_request_body(**kwargs)
        sent.append(json.loads(body))
        return PreparedRequest(url="http://fixture.invalid", headers={}, body=body)

    route.app.dependency_overrides[get_client]().prepare_request = prepare
    route.wire.reply(AistudioPart(text=_ANSWER))
    return sent


def _format(protocol, wrapper, kind="json_schema") -> dict[str, dict[str, object]]:
    if protocol == "chat":
        return {"response_format": {"type": kind, "json_schema": wrapper}}
    return {"text": {"format": {"type": kind, **wrapper}}}


def _config(body):
    return body[TopLevelIndex.GENERATION_CONFIG]


async def _submit(sdk, protocol, stream, wrapper):
    tool = {
        "name": "choose",
        "description": "A tool only.",
        "parameters": _OBJECT,
        "strict": True,
    }
    params = {
        **turn_params(protocol),
        **_format(protocol, wrapper),
        "temperature": 0.25,
    }
    if protocol == "chat":
        params.update(
            max_completion_tokens=64, tools=[{"type": "function", "function": tool}]
        )
        if stream:
            async with sdk.chat.completions.stream(**params) as events:
                result = await events.get_final_completion()
        else:
            result = await sdk.chat.completions.create(**params)
        assert result.choices[0].finish_reason == "stop"
        return result.choices[0].message.content
    params.update(max_output_tokens=64, tools=[{"type": "function", **tool}])
    if stream:
        async with sdk.responses.stream(**params) as events:
            result = await events.get_final_response()
    else:
        result = await sdk.responses.create(**params)
    assert result.status == "completed"
    return result.output_text


@pytest.mark.parametrize("protocol", ["chat", "responses"])
@pytest.mark.parametrize("stream", [False, True], ids=["unary", "sse"])
async def test_strict_sdk_changes_only_the_prepared_root_description(
    sdk, bodies, protocol, stream
):
    # Changing the wrapper must never change the input JSON serialized in the
    # constraint note, the $ref siblings/nullable branch, or the tool declaration.
    failed_note = _NOTE + json.dumps(_FAILED, separators=(",", ":"))
    lossy_note = (
        "(default: {'shade': 'teal'})\n"
        + _NOTE
        + json.dumps(_LOSSY, separators=(",", ":"))
    )
    marker = "Card guidance. " + _NOTE + "See the instructions."
    for source, guide, old, expected in (
        (_OBJECT, _GUIDE, None, _GUIDE),
        (_REF, _GUIDE, None, _GUIDE),
        (_NULLABLE, _GUIDE, None, _GUIDE),
        ({**_OBJECT, "description": _GUIDE}, _GUIDE, _GUIDE, _GUIDE),
        ({**_OBJECT, "description": "catalog"}, "cat", "catalog", "catalog"),
        (
            {"anyOf": [{**_OBJECT, "description": "catalog"}, {"type": "null"}]},
            "cat",
            "catalog",
            "catalog",
        ),
        (_FAILED, "cat", failed_note, "cat\n" + failed_note),
        (_LOSSY, marker, lossy_note, marker + "\n" + lossy_note),
    ):
        wrapper = {"name": "Card", "strict": True, "schema": source}
        original = deepcopy(wrapper)
        for fmt in (wrapper, {**wrapper, "description": guide}):
            assert await _submit(sdk, protocol, stream, fmt) == _ANSWER
        assert wrapper == original
        baseline, actual = bodies[-2:]
        oracle = deepcopy(baseline)
        config = _config(oracle)
        root = config[GenerationConfigIndex.RESPONSE_SCHEMA]
        assert config[GenerationConfigIndex.RESPONSE_MIME_TYPE] == "application/json"
        assert root[SchemaIndex.DESCRIPTION] == old
        if source is _REF:
            assert root[SchemaIndex.ALL_OF][0][SchemaIndex.PROPERTIES] == [
                ["shade", [1, None, _LEAF["description"]]]
            ]
        if source is _NULLABLE:
            assert root[SchemaIndex.NULLABLE] is True
            assert root[SchemaIndex.REQUIRED] == ["shade"]
        assert "A tool only." in str(oracle[TopLevelIndex.TOOLS])
        root[SchemaIndex.DESCRIPTION] = expected
        assert actual == oracle


async def _post(route, protocol, options):
    # Escaped JSON lets us exercise historically ignored lone surrogates too.
    reply = await route.raw.post(
        ENDPOINT[protocol],
        content=json.dumps({**turn_params(protocol), **options}),
        headers={"content-type": "application/json"},
    )
    assert reply.status_code == 200, reply.text


@pytest.mark.parametrize("protocol", ["chat", "responses"])
async def test_only_bounded_utf8_real_guidance_and_nonempty_schema_are_forwarded(
    route, bodies, protocol
):
    wrapper = {"name": "Shade", "schema": {"type": "string"}}
    await _post(route, protocol, _format(protocol, wrapper))
    baseline = bodies[-1]
    # An identically named field one level above the format wrapper isn't
    # OpenAI output guidance, even when a schema is otherwise present.
    misplaced = _format(protocol, wrapper)
    misplaced["response_format" if protocol == "chat" else "text"]["description"] = (
        _GUIDE
    )
    await _post(route, protocol, misplaced)
    assert bodies[-1] == baseline
    for value in (
        None,
        "",
        " \t\u2003",
        False,
        12,
        {},
        ["teal"],
        "\ud800",
        "\udfff",
        "x" * 4097,
        "🌿" * 1025,
    ):
        await _post(
            route, protocol, _format(protocol, {**wrapper, "description": value})
        )
        assert bodies[-1] == baseline
    valid = "🌿" * 1024
    await _post(route, protocol, _format(protocol, {**wrapper, "description": valid}))
    oracle = deepcopy(baseline)
    root = JspbArray(_config(oracle)[GenerationConfigIndex.RESPONSE_SCHEMA])
    assert root == [1]
    root[SchemaIndex.DESCRIPTION] = valid
    _config(oracle)[GenerationConfigIndex.RESPONSE_SCHEMA] = root
    assert bodies[-1] == oracle

    for kind, options in (
        ("text", wrapper),
        ("unknown", wrapper),
        ("json_object", wrapper),
        *(
            ("json_schema", w)
            for w in (
                {},
                {"schema": {}},
                {"schema": None},
                {"schema": []},
                {"schema": True},
            )
        ),
    ):
        await _post(route, protocol, _format(protocol, options, kind))
        await _post(
            route, protocol, _format(protocol, {**options, "description": valid}, kind)
        )
        assert bodies[-2] == bodies[-1]
        assert _config(bodies[-1])[GenerationConfigIndex.RESPONSE_SCHEMA] is None


@pytest.mark.parametrize("protocol", ["chat", "responses"])
async def test_converted_request_keeps_the_original_schema_until_normalization(
    protocol,
):
    request = {
        **turn_params(protocol),
        **_format(protocol, {"name": "Card", "schema": _REF, "description": _GUIDE}),
    }
    if protocol == "chat":
        gemini, _ = await openai_to_gemini_request(
            OpenAIChatCompletionRequest.model_validate(request)
        )
    else:
        gemini, _ = await responses_to_gemini_request(
            OpenAIResponsesRequest.model_validate(request)
        )
    assert gemini.generationConfig is not None
    assert gemini.generationConfig.model_dump(exclude_none=True) == {
        "responseMimeType": "application/json",
        "responseSchema": _REF,
    }
    assert "Match the shade:" not in gemini.model_dump_json()


async def test_other_protocols_do_not_accept_openai_wrapper_guidance(route, bodies):
    native = {"responseSchema": _OBJECT, "responseMimeType": "application/json"}
    for extra in ({}, {"description": _GUIDE, "_openai_format_description": _GUIDE}):
        reply = await route.raw.post(
            f"/v1beta/models/{MODEL}:generateContent",
            json={
                "contents": [{"parts": [{"text": "Color?"}]}],
                "generationConfig": {**native, **extra},
            },
        )
        assert reply.status_code == 200
    assert bodies[-2] == bodies[-1]
    for extra in ({}, {"description": _GUIDE}):
        await _post(
            route,
            "claude",
            {
                "output_config": {
                    "format": {"type": "json_schema", "schema": _OBJECT, **extra}
                }
            },
        )
    assert bodies[-2] == bodies[-1]
