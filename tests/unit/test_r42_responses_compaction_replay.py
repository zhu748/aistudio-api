"""Imported Responses compaction is opaque history, not a Gemini thought signature."""

import asyncio
from typing import cast
from unittest.mock import Mock

import openai
import pytest
from openai.types.responses import (
    ResponseCompactionItem,
    ResponseCompactionItemParam,
    ResponseFailedEvent,
    ResponseInputParam,
)
from test_compat_media_routes import _client_options, _serialized_contents
from test_ordered_tool_routes import wire_source as wire_source
from test_r20_responses_file_refs import (
    no_media_client as no_media_client,
    reject_before_io as reject_before_io,
)
from test_r23_responses_state_refs import _PAST, _turn
from test_responses_failure_sdk import _ASGIObserver
from test_signed_part_roundtrip import MODEL, route as route, signature, thought

from aistudio_api.api import routes_compat
from aistudio_api.application import responses_service
from aistudio_api.application.media_session import MediaSession
from aistudio_api.config import settings
from aistudio_api.domain import tool_signatures
from aistudio_api.infrastructure.gateway.wire_types import AistudioPart

_ID = "cmp_private_fixture"
_CIPHER = "private-compacted-history-fixture"
_IMPORTED = ResponseCompactionItem(id=_ID, type="compaction", encrypted_content=_CIPHER)
_IDLESS = ResponseCompactionItemParam(
    type="compaction", encrypted_content=" " + _CIPHER + "\n"
)
_CALL = {"type": "function_call", "call_id": "A", "name": "card", "arguments": "{}"}


@pytest.mark.parametrize(
    "item", [_IMPORTED, _IDLESS], ids=["sdk-output", "idless-input"]
)
@pytest.mark.parametrize("delivery", ["unary", "early-stream", "committed-stream"])
async def test_opaque_compaction_stops_the_whole_replay(
    monkeypatch, reject_before_io, item, delivery
):
    body = bytearray()
    observer = _ASGIObserver(lambda frame: body.extend(frame.get("body", b"")))
    unexpected = Mock(
        side_effect=AssertionError("unexpected media or signature handling")
    )
    monkeypatch.setattr(MediaSession, "account_bytes", unexpected)
    monkeypatch.setattr(responses_service, "_read_signature_with_source", unexpected)
    monkeypatch.setattr(responses_service, "decode_signature_envelope", unexpected)
    monkeypatch.setattr(settings, "stream_heartbeat_interval", 5)
    if delivery == "committed-stream":
        monkeypatch.setattr(settings, "stream_heartbeat_interval", 0.01)
        convert = routes_compat.responses_to_gemini_request

        async def after_commit(request):
            await observer.heartbeat.wait()
            return await convert(request)

        monkeypatch.setattr(routes_compat, "responses_to_gemini_request", after_commit)

    history = cast(
        "ResponseInputParam",
        [_PAST, _CALL, item, {"role": "user", "content": "Continue."}],
    )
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
            assert (
                failed.response.id == created.response.id
                and failed.response.status == "failed"
            )
            assert failed.response.output == []
            error = failed.response.error
            assert error is not None and error.code == "invalid_prompt"
            message = error.message
        else:
            with pytest.raises(openai.BadRequestError) as exc:
                await _turn(client, delivery == "early-stream", input=history)
            assert observer.statuses == [400] and not observer.heartbeat.is_set()
            assert exc.value.type == "invalid_request_error"
            message = exc.value.message
    assert "input[2].encrypted_content (compaction)" in message
    assert "uncompressed history" in message and "plain-text recap" in message
    assert "accept the loss of detail" in message
    assert _ID.encode() not in body and _CIPHER.encode() not in body
    unexpected.assert_not_called()


@pytest.mark.parametrize(
    ("state", "prior", "path"),
    [
        ({"previous_response_id": _ID}, [], "previous_response_id"),
        ({"conversation": {"id": _ID}}, [], "conversation.id"),
        ({"prompt": {"id": _ID}}, [], "prompt.id"),
        ({}, [{"id": _ID}], "input[0].id (item_reference)"),
        (
            {},
            [{"type": "custom_tool_call", "input": "example"}],
            "input[0].type (custom_tool_call)",
        ),
    ],
)
async def test_earlier_state_and_item_errors_keep_precedence(
    reject_before_io, state, prior, path
):
    async with _ASGIObserver().client() as client:
        with pytest.raises(openai.BadRequestError) as exc:
            await _turn(client, False, input=[*prior, _IMPORTED], **state)
    assert path + " is not supported" in exc.value.message
    assert "compaction" not in exc.value.message


@pytest.mark.parametrize("stream", [False, True])
async def test_plaintext_recap_and_adjacent_signed_history_keep_exact_wire_owners(
    route, stream, monkeypatch, tmp_path
):
    wire = _serialized_contents(route)
    recap = "My recap: the earlier choice was jade."
    prompt = {"role": "user", "content": recap}
    owners = [
        thought("", "summary"),
        *(
            AistudioPart(
                function_call=("card", {"card": key}, key),
                thought_signature=signature(key),
            )
            for key in ("A", "B")
        ),
    ]
    route.wire.reply(*owners)
    opaque = _IMPORTED.to_dict()
    placeholders = [
        {"type": "compaction"},
        *(
            {"type": "compaction", "encrypted_content": v}
            for v in (None, "", "\t ", 1, [_CIPHER], opaque)
        ),
        {**opaque, "type": "Compaction"},
        {"type": "unknown", "content": [opaque]},
    ]
    results = [
        {
            "type": "function_call_output",
            "call_id": key,
            "output": [opaque, {"type": "input_text", "text": key}],
        }
        for key in ("B", "A")
    ]
    async with openai.AsyncOpenAI(
        base_url="http://fixture.invalid/v1", **_client_options(route)
    ) as sdk:
        first = await _turn(
            sdk, stream, input=[prompt], include=["reasoning.encrypted_content"]
        )
        monkeypatch.setattr(
            tool_signatures,
            "_cache_instance",
            tool_signatures.ThoughtSignatureCache(tmp_path / "cold.json"),
        )
        route.wire.reply(AistudioPart(text="Jade."))
        reply = await _turn(
            sdk,
            stream,
            input=[
                {
                    "role": "user",
                    "content": [opaque, {"type": "input_text", "text": recap}],
                    "encrypted_content": _CIPHER,
                },
                *placeholders,
                *first.output,
                *results,
            ],
        )
    assert reply.status == "completed" and reply.output_text == "Jade."
    assert wire[-1] == [
        [[AistudioPart(text=recap).to_wire()], "user"],
        [[p.to_wire() for p in owners], "model"],
        [
            [
                AistudioPart(function_response=("card", {"result": key}, key)).to_wire()
                for key in ("B", "A")
            ],
            "user",
        ],
    ]
