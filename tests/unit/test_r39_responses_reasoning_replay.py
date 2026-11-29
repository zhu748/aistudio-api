"""Completed Responses reasoning must not appear to replay after losing its only text."""

import asyncio
from typing import cast
from unittest.mock import Mock

import openai
import pytest
from openai.types.responses import (
    ResponseFailedEvent,
    ResponseInputParam,
    ResponseReasoningItem,
)
from test_compat_media_routes import (
    _client_options,
    _responses_turn,
    _serialized_contents,
)
from test_ordered_tool_routes import wire_source as wire_source
from test_r20_responses_file_refs import (
    no_media_client as no_media_client,
    reject_before_io as reject_before_io,
)
from test_r23_responses_state_refs import _PAST, _turn
from test_responses_failure_sdk import _ASGIObserver
from test_signed_part_roundtrip import MODEL, route as route, thought

from aistudio_api.api import routes_compat
from aistudio_api.application import responses_service
from aistudio_api.application.media_session import MediaSession
from aistudio_api.config import settings
from aistudio_api.infrastructure.gateway.wire_types import AistudioPart

_ID, _TEXT, _CIPHER = (
    "rs_private_fixture",
    "private reasoning fixture",
    "private-opaque-fixture",
)
_BASE = {"type": "reasoning", "status": "completed", "summary": [], "id": _ID}
_BLOCK = {"type": "reasoning_text", "text": _TEXT}
_CALL = {
    "type": "function_call",
    "call_id": "call_436",
    "name": "swatch",
    "arguments": '{"n":2}',
}
_RESULT = {"type": "function_call_output", "call_id": "call_436", "output": "Jade."}


def _typed(**fields):
    return ResponseReasoningItem.model_validate({**_BASE, **fields}, strict=True)


@pytest.mark.parametrize(
    "encrypted", [False, True], ids=["visible-only", "with-cipher"]
)
@pytest.mark.parametrize("delivery", ["unary", "early-stream", "committed-stream"])
async def test_reasoning_text_fails_before_media_proof_or_prepare(
    monkeypatch, reject_before_io, encrypted, delivery
):
    body = bytearray()
    observer = _ASGIObserver(lambda frame: body.extend(frame.get("body", b"")))
    unexpected = Mock(
        side_effect=AssertionError("unexpected media or signature handling")
    )
    monkeypatch.setattr(MediaSession, "account_bytes", unexpected)
    monkeypatch.setattr(responses_service, "_read_signature_with_source", unexpected)
    monkeypatch.setattr(settings, "stream_heartbeat_interval", 5)
    if delivery == "committed-stream":
        monkeypatch.setattr(settings, "stream_heartbeat_interval", 0.01)
        convert = routes_compat.responses_to_gemini_request

        async def after_commit(request):
            await observer.heartbeat.wait()
            return await convert(request)

        monkeypatch.setattr(routes_compat, "responses_to_gemini_request", after_commit)

    item = _typed(
        content=[{"type": "reasoning_text", "text": "\t"}, _BLOCK],
        **({"encrypted_content": _CIPHER} if encrypted else {}),
    )
    history = cast("ResponseInputParam", [_PAST, _CALL, item, _RESULT])
    async with asyncio.timeout(5), observer.client() as client:
        if delivery == "committed-stream":
            async with client.responses.stream(model=MODEL, input=history) as stream:
                events = [event async for event in stream]
            assert observer.statuses == [200] and observer.heartbeat.is_set()
            created, failed = events
            assert created.type == "response.created" and isinstance(
                failed, ResponseFailedEvent
            )
            assert [created.sequence_number, failed.sequence_number] == [0, 1]
            assert created.response.id == failed.response.id
            assert failed.response.status == "failed" and failed.response.output == []
            error = failed.response.error
            assert error is not None and error.code == "invalid_prompt"
            message = error.message
        else:
            with pytest.raises(openai.BadRequestError) as exc:
                await _responses_turn(client, history, delivery == "early-stream")
            assert observer.statuses == [400] and not observer.heartbeat.is_set()
            assert exc.value.type == "invalid_request_error"
            message = exc.value.message
    assert "input[2].content[1].text" in message and "reasoning_text" in message
    assert "original provider" in message and "omit" in message and "losing" in message
    assert all(value.encode() not in body for value in (_ID, _TEXT, _CIPHER))
    unexpected.assert_not_called()


@pytest.mark.parametrize(
    ("state", "prior", "field"),
    [
        ({"previous_response_id": _ID}, [], "previous_response_id"),
        ({"conversation": {"id": _ID}}, [], "conversation.id"),
        ({"prompt": {"id": _ID}}, [], "prompt.id"),
        ({}, [{"id": _ID}], "input[0].id (item_reference)"),
    ],
)
async def test_earlier_state_errors_keep_priority(
    reject_before_io, state, prior, field
):
    async with _ASGIObserver().client() as client:
        with pytest.raises(openai.BadRequestError) as exc:
            await _turn(
                client, False, input=[*prior, _typed(content=[_BLOCK])], **state
            )
    assert field + " is not supported" in exc.value.message
    assert "reasoning_text" not in exc.value.message


@pytest.mark.parametrize("stream", [False, True])
async def test_supported_summaries_and_inert_placeholders_keep_their_wire_owners(
    route, stream
):
    wire = _serialized_contents(route)
    empty = thought("", "owner of explicit empty summary")
    call = AistudioPart(function_call=("swatch", {"n": 2}, "call_436"))
    route.wire.reply(empty, call)
    prompt = {"role": "user", "content": "Compare swatches."}
    summary = [{"type": "summary_text", "text": "First."}]
    mixed = [{"type": "summary_text", "text": "Second."}]
    content_only = {**_BASE, "content": [_BLOCK]}
    # These don't prove the stock completed content-only shape. In particular
    # an opaque item alone is not a signed empty thought.
    placeholders = [
        _typed(encrypted_content=_CIPHER),
        _typed(
            content=[
                {"type": "reasoning_text", "text": ""},
                {"type": "reasoning_text", "text": " \t"},
            ]
        ),
        *(
            {**content_only, "status": status}
            for status in (None, "in_progress", "incomplete")
        ),
        {k: v for k, v in content_only.items() if k != "summary"},
        {**content_only, "summary": None},
        {**content_only, "summary": [{}]},
        {**content_only, "type": "unknown"},
        {**_BASE, "content": _BLOCK},
        {
            **_BASE,
            "content": [
                None,
                "text",
                [_BLOCK],
                {"content": [_BLOCK]},
                {"type": "text", "text": _TEXT},
                {"type": "reasoning_text", "text": 17},
            ],
        },
    ]
    async with openai.AsyncOpenAI(
        base_url="http://fixture.invalid/v1", **_client_options(route)
    ) as client:
        first = await _turn(client, stream, input=prompt["content"])
        signed, tool_call = first.output
        assert signed.type == "reasoning" and signed.summary[0].text == ""
        assert (
            tool_call.type == "function_call" and tool_call.call_id == _CALL["call_id"]
        )
        history = [
            prompt,
            *placeholders,
            _typed(summary=summary),
            _typed(summary=mixed, content=[_BLOCK]),
            _typed(**{**signed.model_dump(exclude_none=True), "content": [_BLOCK]}),
            tool_call,
            _RESULT,
        ]
        route.wire.reply(AistudioPart(text="Noted."))
        reply = await _responses_turn(
            client, cast("ResponseInputParam", history), stream
        )
    assert reply.status == "completed" and reply.output_text == "Noted."
    assert wire[-1] == [
        [[AistudioPart(text=prompt["content"]).to_wire()], "user"],
        [
            [
                part.to_wire()
                for part in (
                    AistudioPart(text="First.", thought=True),
                    AistudioPart(text="Second.", thought=True),
                    empty,
                    call,
                )
            ],
            "model",
        ],
        [
            [
                AistudioPart(
                    function_response=("swatch", {"result": "Jade."}, "call_436")
                ).to_wire()
            ],
            "user",
        ],
    ]
