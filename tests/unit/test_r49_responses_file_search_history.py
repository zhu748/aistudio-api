"""Completed hosted file-search passages cannot silently disappear on replay."""

import asyncio
from unittest.mock import Mock

import openai
import pytest
from openai.types.responses import ResponseFailedEvent, ResponseFileSearchToolCall
from openai.types.responses.response_file_search_tool_call import Result
from test_compat_media_routes import _client_options, _serialized_contents
from test_ordered_tool_routes import wire_source as wire_source
from test_r20_responses_file_refs import (
    no_media_client as no_media_client,
    reject_before_io as reject_before_io,
)
from test_r23_responses_state_refs import _PAST, _turn
from test_responses_failure_sdk import _ASGIObserver
from test_signed_part_roundtrip import MODEL, route as route, signature

from aistudio_api.api import routes_compat
from aistudio_api.application.media_session import MediaSession
from aistudio_api.config import settings
from aistudio_api.infrastructure.gateway.wire_types import AistudioPart

_ID = "fs_private_fixture"
_QUERY = "private search query"
_FILE = "file_private_fixture"
_NAME = "private-catalogue.txt"
_PASSAGES = ("The north shelf holds jade.", "The south shelf holds amber.")
_CALL = ResponseFileSearchToolCall(
    type="file_search_call",
    id=_ID,
    queries=[_QUERY],
    status="completed",
    results=[
        Result(file_id=_FILE),
        Result(text=" \t\n"),
        Result(file_id=_FILE, filename=_NAME, text=_PASSAGES[0]),
        Result(text=_PASSAGES[1]),
    ],
)
_NEXT = {"role": "user", "content": "Which shelves hold which stones?"}


@pytest.mark.parametrize(
    "delivery", ["unary", "early-stream", "committed-stream", "committed-unary"]
)
async def test_completed_search_rejected_before_media_or_model_work(
    reject_before_io, monkeypatch, delivery
):
    body = bytearray()
    heartbeat = asyncio.Event()

    def capture(frame):
        chunk = frame.get("body", b"")
        body.extend(chunk)
        if chunk in (b": keepalive\n\n", b" \n"):
            heartbeat.set()

    observer = _ASGIObserver(capture)
    charge = Mock(side_effect=AssertionError("unexpected inline media processing"))
    monkeypatch.setattr(MediaSession, "account_bytes", charge)
    monkeypatch.setattr(settings, "stream_heartbeat_interval", 5)
    if delivery.startswith("committed-"):
        monkeypatch.setattr(settings, "nonstream_keepalive", True)
        monkeypatch.setattr(settings, "stream_heartbeat_interval", 0.01)
        convert = routes_compat.responses_to_gemini_request

        async def after_commit(request):
            await heartbeat.wait()
            return await convert(request)

        monkeypatch.setattr(routes_compat, "responses_to_gemini_request", after_commit)

    history = [_PAST, _CALL, _NEXT]
    async with asyncio.timeout(5), observer.client() as sdk:
        if delivery == "committed-stream":
            async with sdk.responses.stream(model=MODEL, input=history) as stream:
                events = [event async for event in stream]
            assert observer.heartbeat.is_set() and observer.statuses == [200]
            created, failed = events
            assert created.type == "response.created" and isinstance(
                failed, ResponseFailedEvent
            )
            assert [created.sequence_number, failed.sequence_number] == [0, 1]
            assert failed.response.id == created.response.id
            assert failed.response.status == "failed" and failed.response.output == []
            error = failed.response.error
            assert error is not None and error.code == "invalid_prompt"
            message = error.message
        elif delivery == "committed-unary":
            # Whitespace has committed HTTP 200. Its JSON error isn't a Response.
            with pytest.raises(openai.APIResponseValidationError) as invalid:
                await _turn(sdk, False, input=history)
            assert heartbeat.is_set() and observer.statuses == [200]
            response = invalid.value.response
            assert response.headers["content-type"] == "application/json"
            error_body = response.json()["error"]
            assert (
                error_body["type"] == "invalid_request_error"
                and error_body["code"] == 400
            )
            message = error_body["message"]
        else:
            with pytest.raises(openai.BadRequestError) as exc:
                await _turn(sdk, delivery == "early-stream", input=history)
            assert not heartbeat.is_set() and observer.statuses == [400]
            assert exc.value.response.headers["content-type"] == "application/json"
            assert exc.value.type == "invalid_request_error"
            message = exc.value.response.json()["error"]["message"]
    assert message.startswith(
        "input[1].results[2].text (file_search_call) is not supported"
    )
    assert all(
        word in message for word in ("replace", "passages", "user", "input_text")
    )
    assert not any(
        value.encode() in body for value in (_ID, _FILE, _NAME, _QUERY, *_PASSAGES)
    )
    charge.assert_not_called()


@pytest.mark.parametrize(
    ("state", "others", "path"),
    [
        ({"previous_response_id": _ID}, [], "previous_response_id"),
        ({"conversation": {"id": _ID}}, [], "conversation.id"),
        ({"prompt": {"id": _ID}}, [], "prompt.id"),
        ({}, [{"id": _ID}], "input[0].id (item_reference)"),
        (
            {},
            [{"type": "compaction", "encrypted_content": _ID}],
            "input[0].encrypted_content (compaction)",
        ),
        ({}, [{"type": "custom_tool_call"}], "input[0].type (custom_tool_call)"),
        ({"background": True}, [], "input[0].results[2].text (file_search_call)"),
    ],
)
async def test_existing_error_order(reject_before_io, state, others, path):
    async with _ASGIObserver().client() as sdk:
        with pytest.raises(openai.BadRequestError) as exc:
            await _turn(sdk, False, input=[*others, _CALL, {"id": _ID}], **state)
    assert exc.value.response.json()["error"]["message"].startswith(
        path + " is not supported"
    )


@pytest.mark.parametrize("stream", [False, True])
async def test_replacing_search_with_user_passages_preserves_wire_owners(route, stream):
    wire = _serialized_contents(route)
    owner = AistudioPart(
        function_call=("shelf", {}, "A"), thought_signature=signature("A")
    )
    prompt = {"role": "user", "content": "Read the catalogue."}
    route.wire.reply(owner)
    async with openai.AsyncOpenAI(
        base_url="http://fixture.invalid/v1", **_client_options(route)
    ) as sdk:
        first = await _turn(sdk, stream, input=[prompt])
        result = {"type": "function_call_output", "call_id": "A", "output": "Found."}
        following = [*first.output, result, _NEXT]
        route.wire.reply(AistudioPart(text="Jade and amber."))
        with pytest.raises(openai.BadRequestError):
            await _turn(sdk, stream, input=[prompt, _CALL, *following])
        assert len(wire) == 1

        recap = {
            "role": "user",
            "content": [{"type": "input_text", "text": text} for text in _PASSAGES],
        }
        reply = await _turn(sdk, stream, input=[prompt, recap, *following])
    assert reply.status == "completed" and reply.output_text == "Jade and amber."
    assert wire[-1] == [
        [
            [
                AistudioPart(text=text).to_wire()
                for text in (prompt["content"], *_PASSAGES)
            ],
            "user",
        ],
        [[owner.to_wire()], "model"],
        [
            [
                AistudioPart(
                    function_response=("shelf", {"result": "Found."}, "A")
                ).to_wire(),
                AistudioPart(text=_NEXT["content"]).to_wire(),
            ],
            "user",
        ],
    ]


async def test_inert_rows_and_declarations_are_not_reclassified(route):
    wire = _serialized_contents(route)
    route.wire.reply(AistudioPart(text="Noted."))
    item = _CALL.to_dict()
    empty_results = [
        None,
        _PASSAGES[0],
        {"file_id": _FILE},
        {"text": 4},
        {"text": " \t"},
    ]
    statuses = (
        None,
        "in_progress",
        "searching",
        "incomplete",
        "failed",
        "Completed",
        " completed ",
    )
    inert = [
        {"type": "file_search_call", "results": item["results"]},
        *({**item, "status": value} for value in statuses),
        {"type": "file_search_call", "status": "completed"},
        *(
            {**item, "results": value}
            for value in (None, [], {"text": _PASSAGES[0]}, empty_results)
        ),
        {**item, "type": "unknown"},
    ]
    message = {"role": "user", "content": [item, {"type": "input_text", "text": "Hi."}]}
    response = await route.raw.post(
        "/v1/responses",
        json={
            "model": MODEL,
            "input": [*inert, message],
            "tools": [{"type": "file_search", "vector_store_ids": ["vs_fixture"]}],
        },
    )
    assert response.status_code == 200 and response.json()["status"] == "completed"
    assert wire == [[[[AistudioPart(text="Hi.").to_wire()], "user"]]]
