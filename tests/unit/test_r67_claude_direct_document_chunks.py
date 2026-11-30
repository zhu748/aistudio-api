"""Direct plain Claude content-source documents preserve their text part boundaries."""

import json

import anthropic
import pytest
from anthropic.types import DocumentBlockParam, TextBlockParam
from anthropic.types.beta import BetaRequestDocumentBlockParam, BetaTextBlockParam
from test_compat_media_routes import _client_options, _serialized_contents
from test_r21_chat_file_ref import no_external_client as no_external_client
from test_r46_claude_chunked_result_text import _document, _text
from test_signed_part_roundtrip import (
    MODEL,
    _claude_sdk_turn,
    route as route,
    signature,
    thought,
)

from aistudio_api.api.schemas_compat import ClaudeMessagesRequest
from aistudio_api.application.compat_claude import claude_to_gemini_request
from aistudio_api.infrastructure.gateway.wire_types import AistudioPart

_CHUNKS = ("  藍\r\n", "", 'e\u0301 "📘"\\\x00', " \t")


@pytest.mark.parametrize("stream", [False, True], ids=["unary", "stream"])
@pytest.mark.parametrize(
    ("beta", "document", "text"),
    [
        (False, DocumentBlockParam, TextBlockParam),
        (True, BetaRequestDocumentBlockParam, BetaTextBlockParam),
    ],
    ids=["stable", "beta"],
)
async def test_sdk_document_alone_and_in_a_signed_continuation(
    route, beta, document, text, stream
):
    def doc(chunks):
        return document(
            type="document",
            source={
                "type": "content",
                "content": [text(type="text", text=s) for s in chunks],
            },
        )

    first = {"role": "user", "content": [doc(_CHUNKS)]}
    owned = [
        thought("Check both labels.", "reasoning"),
        *(
            AistudioPart(
                function_call=(f"read_{key}", {"label": key}, key),
                thought_signature=signature(key),
            )
            for key in "AB"
        ),
    ]
    wire = _serialized_contents(route)
    options = _client_options(route)
    sent = []

    async def capture(request):
        sent.append(json.loads(await request.aread())["messages"])

    options["http_client"].event_hooks["request"].append(capture)
    route.wire.reply(*owned)
    params = {"model": MODEL, "max_tokens": 64, "messages": [first]}
    async with anthropic.AsyncAnthropic(
        base_url="http://fixture.invalid", **options
    ) as client:
        sdk = client.beta if beta else client
        prior = await _claude_sdk_turn(sdk, params, stream)
        ids = [b.id for b in prior.content if b.type == "tool_use"]
        assert ids == ["A", "B"]
        last = {
            "role": "user",
            "content": [
                *(
                    {"type": "tool_result", "tool_use_id": key, "content": key}
                    for key in reversed(ids)
                ),
                text(type="text", text="Before"),
                doc(reversed(_CHUNKS)),
                text(type="text", text="After"),
            ],
        }
        route.wire.reply(AistudioPart(text="Done."))
        reply = await _claude_sdk_turn(
            sdk, {**params, "messages": [first, prior.to_param(), last]}, stream
        )
    assert reply.content[0].text == "Done."
    assert sent[0] == [first] and sent[1][0] == first and sent[1][-1] == last
    initial = [[AistudioPart(text=s).to_wire() for s in _CHUNKS], "user"]
    results = [
        AistudioPart(function_response=(f"read_{key}", {"result": key}, key))
        for key in "BA"
    ]
    end = [AistudioPart(text=s) for s in ("Before", *reversed(_CHUNKS), "After")]
    assert wire == [
        [initial],
        [
            initial,
            [[p.to_wire() for p in owned], "model"],
            [[p.to_wire() for p in (*results, *end)], "user"],
        ],
    ]


async def test_do_not_flatten_mixed_metadata_or_nonuser_documents():
    plain = _document([_text("document")])
    chunks = plain["source"]["content"]
    excluded = [
        {**plain, **fields}
        for fields in (
            {"title": "title"},
            {"context": ""},
            {"cache_control": {"type": "ephemeral"}},
            {"citations": {"enabled": False}},
            {"citations": {"enabled": True}},
        )
    ]
    excluded.extend(
        {"type": "document", "source": source}
        for source in (
            {"content": chunks},
            {"type": "other", "content": chunks},
            {**plain["source"], "extra": None},
            {"type": "content", "content": {"text": "not an array"}},
        )
    )
    excluded.extend(
        _document([_text("no partial prefix"), middle, _text("no partial suffix")])
        for middle in (
            None,
            {"type": "text"},
            _text(False),
            {**_text("annotated"), "citations": []},
            {**_text("cached"), "cache_control": {"type": "ephemeral"}},
            {
                "type": "image",
                "source": {"type": "url", "url": "https://fixture.invalid/i"},
            },
            plain,
        )
    )
    legacy = _document("literal", title="metadata allowed on scalar source")
    req = ClaudeMessagesRequest.model_validate(
        {
            "model": MODEL,
            "system": [plain, _text("instruction")],
            "messages": [
                {"role": "assistant", "content": [plain, _text("assistant")]},
                {"role": "other", "content": [plain, _text("other")]},
                {
                    "role": "user",
                    "content": [*excluded, _document([]), legacy, _text("user")],
                },
            ],
        }
    )
    converted, _ = await claude_to_gemini_request(req)
    assert converted.systemInstruction is not None
    assert [p.text for p in converted.systemInstruction.parts] == ["instruction"]
    assert [[p.text for p in turn.parts] for turn in converted.contents] == [
        ["assistant"],
        ["other"],
        ["literal", "user"],
    ]
