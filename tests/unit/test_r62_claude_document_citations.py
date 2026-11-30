"""Reject document citation requests and imported anchors without dropping evidence."""

import asyncio
import base64
import json
import logging
from unittest.mock import AsyncMock

import anthropic
import pytest
from anthropic import types
from anthropic.types import beta as beta_types
from test_compat_media_routes import _PNG, _client_options, _serialized_contents
from test_ordered_tool_routes import sse_events, wire_source as wire_source
from test_r8_claude_estimator_scope import ascii_count
from test_r21_chat_file_ref import reject_before_io as reject_before_io
from test_r23_claude_opaque_history import _client
from test_responses_failure_sdk import _ASGIObserver
from test_signed_part_roundtrip import (
    FOLLOWUP,
    MODEL,
    _claude_sdk_turn,
    route as route,
    thought,
)

from aistudio_api.api import routes_compat
from aistudio_api.api.schemas_compat import ClaudeMessagesRequest
from aistudio_api.application import compat_claude, compat_shared
from aistudio_api.config import settings
from aistudio_api.infrastructure.gateway.wire_types import AistudioPart

_QUOTE = "The blue box is on shelf four."
_TEXT = f"{_QUOTE}\n{_QUOTE}"
_TITLE = "private/blue-inventory.pdf"
_ANSWER = "Look on the fourth shelf."
_URL = "https://fixture.invalid/private/label.png"
_EARLIER_MEDIA = [
    {"type": "image", "source": {"type": "url", "url": _URL}},
    {
        "type": "image",
        "source": {"type": "base64", "media_type": "image/png", "data": _PNG["B"]},
    },
]


def _two_page_pdf():
    # Both actual pages print the same sentence. Two different page ranges
    # therefore support exactly the same visible answer and quote.
    page = (
        "<</Type/Page/Parent 2 0 R/MediaBox[0 0 300 80]/Contents 5 0 R"
        "/Resources<</Font<</F1 6 0 R>>>>>>"
    )
    stream = f"BT /F1 12 Tf 10 40 Td ({_QUOTE}) Tj ET"
    objects = [
        "<</Type/Catalog/Pages 2 0 R>>",
        "<</Type/Pages/Count 2/Kids[3 0 R 4 0 R]>>",
        page,
        page,
        f"<</Length {len(stream)}>>\nstream\n{stream}\nendstream",
        "<</Type/Font/Subtype/Type1/BaseFont/Helvetica>>",
    ]
    data = bytearray(b"%PDF-1.4\n")
    offsets = []
    for number, body in enumerate(objects, 1):
        offsets.append(len(data))
        data.extend(f"{number} 0 obj\n{body}\nendobj\n".encode())
    xref = len(data)
    data.extend(b"xref\n0 7\n0000000000 65535 f \n")
    for offset in offsets:
        data.extend(f"{offset:010} 00000 n \n".encode())
    data.extend(f"trailer\n<</Size 7/Root 1 0 R>>\nstartxref\n{xref}\n%%EOF\n".encode())
    return base64.b64encode(data).decode()


_PDF = _two_page_pdf()


def _document(pdf, beta=False, *, enabled=None):
    kind = (
        beta_types.BetaRequestDocumentBlockParam if beta else types.DocumentBlockParam
    )
    doc = kind(
        type="document",
        title=_TITLE,
        source=(
            {"type": "base64", "media_type": "application/pdf", "data": _PDF}
            if pdf
            else {"type": "text", "media_type": "text/plain", "data": _TEXT}
        ),
    )
    if enabled is not None:
        config = (
            beta_types.BetaCitationsConfigParamParam
            if beta
            else types.CitationsConfigParam
        )
        doc["citations"] = config(enabled=enabled)
    return doc


def _anchor(pdf, second=False, beta=False):
    if pdf:
        page = (
            beta_types.BetaCitationPageLocationParam
            if beta
            else types.CitationPageLocationParam
        )
        start = 1 + int(second)
        return page(
            type="page_location",
            cited_text=_QUOTE,
            document_title=_TITLE,
            document_index=0,
            start_page_number=start,
            end_page_number=start + 1,
        )
    char = (
        beta_types.BetaCitationCharLocationParam
        if beta
        else types.CitationCharLocationParam
    )
    start = len(_QUOTE) + 1 if second else 0
    return char(
        type="char_location",
        cited_text=_QUOTE,
        document_title=_TITLE,
        document_index=0,
        start_char_index=start,
        end_char_index=start + len(_QUOTE),
    )


def _turns(kind, pdf, second, beta):
    earlier = {"role": "user", "content": _EARLIER_MEDIA}
    if kind == "opt-in":
        return [
            earlier,
            {"role": "assistant", "content": "Noted."},
            {
                "role": "user",
                "content": [
                    {"type": "text", "text": "Locate the box."},
                    _document(pdf, beta, enabled=True),
                ],
            },
        ], "messages[2].content[1].citations.enabled"
    # Use the stock SDK's text/citation response types and actual replay method.
    message = beta_types.BetaMessage if beta else types.Message
    prior = message.model_validate(
        {
            "id": "msg_blue",
            "type": "message",
            "role": "assistant",
            "model": MODEL,
            "content": [
                {"type": "text", "text": "Noted."},
                {
                    "type": "text",
                    "text": _ANSWER,
                    "citations": [_anchor(pdf, second, beta)],
                },
            ],
            "stop_reason": "end_turn",
            "stop_sequence": None,
            "usage": {"input_tokens": 12, "output_tokens": 8},
        },
        strict=True,
    )
    return [
        {**earlier, "content": [*_EARLIER_MEDIA, _document(pdf, beta)]},
        prior.to_param(),
        FOLLOWUP,
    ], "messages[1].content[1].citations[0]"


@pytest.mark.parametrize(
    ("kind", "pdf", "second"),
    [
        ("opt-in", False, False),
        ("opt-in", True, False),
        ("replay", False, False),
        ("replay", False, True),
        ("replay", True, False),
        ("replay", True, True),
    ],
    ids=[
        "text-opt-in",
        "pdf-opt-in",
        "first-quote",
        "second-quote",
        "page-one",
        "page-two",
    ],
)
@pytest.mark.parametrize("beta", [False, True], ids=["standard", "beta"])
@pytest.mark.parametrize("delivery", ["unary", "stream", "committed-stream"])
async def test_sdk_citations_rejected_before_media_or_preparation(
    reject_before_io, monkeypatch, caplog, kind, pdf, second, beta, delivery
):
    chunks = []
    observer = _ASGIObserver(lambda msg: chunks.append(msg.get("body", b"")))
    monkeypatch.setattr(compat_claude.logger, "handlers", [caplog.handler])
    caplog.set_level(logging.DEBUG, logger=compat_claude.logger.name)
    if delivery == "committed-stream":
        monkeypatch.setattr(settings, "stream_heartbeat_interval", 0.01)

        async def after_commit(req):
            await observer.heartbeat.wait()
            return await compat_claude.claude_to_gemini_request(req)

        monkeypatch.setattr(routes_compat, "claude_to_gemini_request", after_commit)
    messages, path = _turns(kind, pdf, second, beta)
    async with asyncio.timeout(5), _client(observer) as sdk:
        with pytest.raises(anthropic.APIStatusError) as exc:
            await _claude_sdk_turn(
                sdk.beta if beta else sdk,
                {"model": MODEL, "max_tokens": 32, "messages": messages},
                delivery != "unary",
            )
    wire = b"".join(chunks).decode()
    if delivery == "committed-stream":
        assert observer.statuses == [200] and observer.heartbeat.is_set()
        (error,) = sse_events(wire)
    else:
        assert isinstance(exc.value, anthropic.BadRequestError)
        assert observer.statuses == [400] and not observer.heartbeat.is_set()
        error = json.loads(wire)
    assert (
        error["type"] == "error" and error["error"]["type"] == "invalid_request_error"
    )
    assert error["error"]["message"].startswith(path + ":")
    assert "source locations" in error["error"]["message"]
    for private in (_QUOTE, _TITLE, _PDF, _ANSWER, _URL, _PNG["B"]):
        assert private not in wire and private not in caplog.text


@pytest.mark.parametrize("stream", [False, True])
async def test_ordinary_documents_and_signed_text_replay_are_unchanged(route, stream):
    wire = _serialized_contents(route)
    first = {
        "role": "user",
        "content": [
            _document(False, enabled=False if stream else None),
            _document(True, enabled=None if stream else False),
        ],
    }
    owned = [
        thought("Compare the shelves.", "blue thought"),
        AistudioPart(text=_ANSWER),
    ]
    route.wire.reply(*owned)
    args = {"model": MODEL, "max_tokens": 32, "messages": [first]}
    async with anthropic.AsyncAnthropic(
        base_url="http://fixture.invalid", **_client_options(route)
    ) as sdk:
        prior = await _claude_sdk_turn(sdk, args, stream)
        assert prior.content[1].text == _ANSWER and not prior.content[1].citations
        route.wire.reply(AistudioPart(text="Done."))
        reply = await _claude_sdk_turn(
            sdk, {**args, "messages": [first, prior.to_param(), FOLLOWUP]}, stream
        )
    assert reply.content[0].text == "Done."
    initial = [
        [
            [
                AistudioPart(text=_TEXT).to_wire(),
                AistudioPart(inline_data=("application/pdf", _PDF)).to_wire(),
            ],
            "user",
        ]
    ]
    assert wire == [
        initial,
        [
            *initial,
            [[p.to_wire() for p in owned], "model"],
            [[AistudioPart(text=FOLLOWUP["content"]).to_wire()], "user"],
        ],
    ]


async def _convert(messages, **params):
    req = ClaudeMessagesRequest.model_validate(
        {"model": MODEL, "messages": messages, **params}
    )
    return (await compat_claude.claude_to_gemini_request(req))[0].contents


async def test_placeholders_and_lookalikes_do_not_trigger_citation_checks():
    doc = _document(False, enabled=True)
    answer = {"type": "text", "text": _ANSWER, "citations": [_anchor(False)]}
    configs = [
        None,
        False,
        1,
        True,
        [],
        {},
        {"enabled": False},
        {"enabled": 1},
        {"enabled": "true"},
    ]
    sources = [
        {"type": "text", "media_type": "text/plain", "data": ""},
        {"type": "text", "media_type": "text/plain", "data": 42},
        {"type": "content", "content": _TEXT},
        {"type": "url"},
        {"type": "file", "file_id": " "},
        {"type": "base64", "media_type": "image/png", "data": _PNG["B"]},
        {"type": "base64", "media_type": "application/pdf", "data": _PNG["B"]},
        {"type": "base64", "media_type": "application/pdf", "data": "not base64! "},
    ]
    anchor = _anchor(False)
    malformed = [
        None,
        {},
        {"type": "char_location"},
        {**anchor, "type": "custom"},
        *({**anchor, "document_index": v} for v in [None, False, -1, "0", 0.0]),
        *({**anchor, "start_char_index": v} for v in [True, -1, 1.0]),
        *({**anchor, "end_char_index": v} for v in [True, 0, -1]),
        {**anchor, "cited_text": " "},
        {**anchor, "document_title": {}},
        {**_anchor(True), "start_page_number": 0},
    ]
    user = [
        *({**doc, "citations": cfg} for cfg in configs),
        *({**doc, "source": source} for source in sources),
        answer,
        {"type": "tool_result", "tool_use_id": "A", "content": [doc, answer]},
    ]
    assistant = [
        doc,
        {
            "type": "tool_use",
            "id": "A",
            "name": "lookup",
            "input": {"example": [doc, answer]},
        },
        *({**answer, "citations": value} for value in [None, {}, True, [], malformed]),
        {**answer, "text": None},
        {"type": "text", "text": _ANSWER, "metadata": answer},
    ]
    turns = await _convert(
        [
            {"role": "user", "content": user},
            {"role": "assistant", "content": assistant},
            {"role": "other", "content": [doc, answer]},
        ],
        system=[doc, answer],
    )
    assert [p.text for p in turns[0].parts[: len(configs)]] == [_TEXT] * len(configs)
    result = turns[0].parts[-1].functionResponse
    call = turns[1].parts[0].functionCall
    assert result is not None and result.response == {"result": f"{_TEXT}\n{_ANSWER}"}
    assert call is not None and call.args == {"example": [doc, answer]}
    assert [p.text for p in turns[1].parts[1:]] == [_ANSWER] * 5 + ["", _ANSWER]
    assert [p.text for p in turns[2].parts] == [_ANSWER]


async def test_first_recognized_citation_or_existing_error_keeps_its_position():
    anchor = _anchor(False)
    answer = {
        "type": "text",
        "text": _ANSWER,
        "citations": [None, {"type": "char_location"}, anchor],
    }
    doc = _document(False, enabled=True)
    file_ref = {**doc, "source": {"type": "file", "file_id": "file_fixture"}}
    for role, blocks, expected in [
        ("user", [file_ref, doc], ".source.file_id"),
        ("user", [{"type": "search_result"}, doc], ": search_result"),
        ("user", [doc, file_ref], ".citations.enabled"),
        ("assistant", [answer], ".citations[2]"),
        # SDK replay may send an untitled document's nullable title or omit it.
        (
            "assistant",
            [{**answer, "citations": [{**anchor, "document_title": None}]}],
            ".citations[0]",
        ),
        (
            "assistant",
            [
                {
                    **answer,
                    "citations": [
                        {k: v for k, v in anchor.items() if k != "document_title"}
                    ],
                }
            ],
            ".citations[0]",
        ),
        (
            "assistant",
            [{"type": "redacted_thinking", "data": "fixture"}, answer],
            ".redacted_thinking.data",
        ),
    ]:
        with pytest.raises(ValueError) as exc:
            await _convert([{"role": role, "content": blocks}])
        assert str(exc.value).startswith("messages[0].content[0]" + expected)


@pytest.mark.parametrize("enabled", [None, False])
async def test_ordinary_oversized_pdf_keeps_its_media_error(monkeypatch, enabled):
    monkeypatch.setattr(compat_shared, "_MAX_MEDIA_BYTES", 128)
    with pytest.raises(ValueError, match=r"^document media exceeds 128 bytes limit"):
        await _convert(
            [{"role": "user", "content": [_document(True, enabled=enabled)]}]
        )


@pytest.mark.parametrize("beta", [False, True])
async def test_count_tokens_still_estimates_citing_documents_and_replay(
    reject_before_io, monkeypatch, beta
):
    messages = [
        {"role": "user", "content": [_document(False, beta, enabled=True)]},
        {
            "role": "assistant",
            "content": [
                {
                    "type": "text",
                    "text": _ANSWER,
                    "citations": [_anchor(False, True, beta)],
                },
            ],
        },
        FOLLOWUP,
    ]
    convert = AsyncMock(
        side_effect=AssertionError("count_tokens must not prepare a request")
    )
    monkeypatch.setattr(routes_compat, "claude_to_gemini_request", convert)
    async with _client(_ASGIObserver()) as sdk:
        api = (sdk.beta if beta else sdk).messages
        estimate = await api.count_tokens(model=MODEL, messages=messages)
    assert estimate.input_tokens == ascii_count(
        {"system": None, "tools": None, "messages": messages}
    )
    convert.assert_not_awaited()
