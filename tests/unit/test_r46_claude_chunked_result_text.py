"""Plain content-source document chunks belong to their own Claude tool result."""

import json

import anthropic
import pytest
from anthropic.types import DocumentBlockParam, TextBlockParam, ToolResultBlockParam
from anthropic.types.beta import (
    BetaRequestDocumentBlockParam,
    BetaTextBlockParam,
    BetaToolResultBlockParam,
)
from test_compat_media_routes import _client_options, _serialized_contents
from test_r21_chat_file_ref import no_external_client as no_external_client
from test_signed_part_roundtrip import (
    MODEL,
    PROMPT,
    _claude_sdk_turn,
    route as route,
    signature,
    thought,
)

from aistudio_api.api.schemas_compat import ClaudeMessagesRequest
from aistudio_api.application.compat_claude import claude_to_gemini_request
from aistudio_api.infrastructure.gateway.wire_types import AistudioPart


@pytest.mark.parametrize("stream", [False, True], ids=["unary", "live"])
@pytest.mark.parametrize(
    ("beta", "result", "document", "text"),
    [
        (False, ToolResultBlockParam, DocumentBlockParam, TextBlockParam),
        (
            True,
            BetaToolResultBlockParam,
            BetaRequestDocumentBlockParam,
            BetaTextBlockParam,
        ),
    ],
    ids=["standard", "beta"],
)
async def test_sdk_replays_chunked_text_in_reversed_results(
    route, stream, beta, result, document, text
):
    wire = _serialized_contents(route)
    options = _client_options(route)
    sent = []

    async def capture(request):
        sent.append(json.loads(await request.aread())["messages"])

    options["http_client"].event_hooks["request"].append(capture)
    owned = [
        thought("Read both.", "reasoning"),
        *(
            AistudioPart(
                function_call=(f"read_{key}", {"report": key}, key),
                thought_signature=signature(key),
            )
            for key in "AB"
        ),
    ]
    chunks = {"A": ("  café\n", " \t"), "B": ("https://fixture.invalid/b", "藍  ")}
    route.wire.reply(*owned)
    params = {"model": MODEL, "max_tokens": 64, "messages": [PROMPT]}
    async with anthropic.AsyncAnthropic(
        base_url="http://fixture.invalid", **options
    ) as client:
        sdk = client.beta if beta else client
        prior = await _claude_sdk_turn(sdk, params, stream)
        ids = [b.id for b in prior.content if b.type == "tool_use"]
        assert ids == ["A", "B"]
        results = [
            result(
                type="tool_result",
                tool_use_id=key,
                content=[
                    document(
                        type="document",
                        source={
                            "type": "content",
                            "content": [text(type="text", text=s) for s in chunks[key]],
                        },
                    )
                ],
            )
            for key in reversed(ids)
        ]
        route.wire.reply(AistudioPart(text="Done."))
        reply = await _claude_sdk_turn(
            sdk,
            {
                **params,
                "messages": [
                    PROMPT,
                    prior.to_param(),
                    {"role": "user", "content": results},
                ],
            },
            stream,
        )
    assert reply.stop_reason == "end_turn" and reply.content[0].text == "Done."
    assert sent[-1][-1]["content"] == results
    prompt = [[AistudioPart(text=PROMPT["content"]).to_wire()], "user"]
    model = [[part.to_wire() for part in owned], "model"]
    expected = [
        AistudioPart(
            function_response=(
                "read_B",
                {"result": "https://fixture.invalid/b\n藍  "},
                "B",
            )
        ),
        AistudioPart(function_response=("read_A", {"result": "  café\n\n \t"}, "A")),
    ]
    assert wire == [
        [prompt],
        [prompt, model, [[part.to_wire() for part in expected], "user"]],
    ]


def _document(content, **fields):
    return {
        "type": "document",
        "source": {"type": "content", "content": content},
        **fields,
    }


def _text(text):
    return {"type": "text", "text": text}


def _result(items):
    return {"type": "tool_result", "tool_use_id": "A", "content": items}


@pytest.mark.parametrize("wrap", [False, True], ids=["ordinary-text", "document-text"])
async def test_only_plain_user_result_chunks_join_the_ordinary_text(wrap):
    valid = _document([_text("direct user text")])
    image = {
        "type": "image",
        "source": {"type": "url", "url": "https://fixture.invalid/scan"},
    }
    excluded = [
        {**valid, **metadata}
        for metadata in (
            {"title": "Title"},
            {"context": ""},
            {"citations": {"enabled": False}},
            {"cache_control": {"type": "ephemeral"}},
        )
    ]
    excluded.append({**valid, "source": {**valid["source"], "extra": None}})
    for other in (
        image,
        _document("nested"),
        None,
        {"type": "text"},
        _text(12),
        {**_text("cited"), "citations": []},
        {**_text("cached"), "cache_control": {"type": "ephemeral"}},
    ):
        excluded.append(_document([_text("before"), other, _text("after")]))
    pdf = {"type": "base64", "media_type": "application/pdf", "data": "JVBERi0="}
    literal = {"type": "text", "media_type": "text/plain", "data": "  D\n"}
    middle = [_text("middle"), _text(""), _text(" \t")]
    items = [
        _text("start"),
        *excluded,
        _document("C", title="old scalar behavior"),
        _document([]),
        _document([_text("")]),
        *([_document(middle)] if wrap else middle),
        {"type": "document", "source": pdf},
        {"type": "document", "source": image["source"]},
        {"type": "document", "source": literal},
        _text("end"),
    ]
    req = ClaudeMessagesRequest.model_validate(
        {
            "model": MODEL,
            "messages": [
                {"role": "user", "content": [valid, _text("outer")]},
                {"role": "assistant", "content": [valid, _result([valid])]},
                {"role": "user", "content": [{**_result(items), "is_error": True}]},
            ],
        }
    )
    request, _ = await claude_to_gemini_request(req)
    assert [
        [p.model_dump(exclude_none=True) for p in turn.parts]
        for turn in request.contents
    ] == [
        [{"text": "direct user text"}, {"text": "outer"}],
        [{"functionResponse": {"name": "unknown", "id": "A", "response": {}}}],
        [
            {
                "functionResponse": {
                    "name": "unknown",
                    "id": "A",
                    "response": {
                        "result": "start\nC\nmiddle\n \t\n  D\n\nend",
                        "is_error": True,
                    },
                }
            },
            {"inlineData": {"mimeType": "application/pdf", "data": pdf["data"]}},
        ],
    ]
