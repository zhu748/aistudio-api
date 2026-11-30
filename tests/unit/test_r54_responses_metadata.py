"""Caller tags belong only to this request's public Responses snapshots."""

import asyncio
import json
from collections.abc import AsyncGenerator
from unittest.mock import AsyncMock

import openai
import pytest
from test_client_disconnect import _Client
from test_ordered_tool_routes import chunk, sse_events, text, wire
from test_r12_chat_allowed_tools import sdk as sdk
from test_responses_failure_sdk import (
    _arm_wire_deadline,
    _ASGIObserver,
    isolated_stream as isolated_stream,
)
from test_signed_part_roundtrip import MODEL, route as route

from aistudio_api.api import routes_compat
from aistudio_api.api.app import app
from aistudio_api.api.dependencies import get_client
from aistudio_api.application.api_service_gemini import GeminiStreamResponse
from aistudio_api.config import settings
from aistudio_api.infrastructure.gateway.client import PreparedRequest
from aistudio_api.infrastructure.gateway.wire_codec import encode_request_body

_REQUEST = {"model": MODEL, "input": "Which color?", "instructions": "Be brief."}
_PRIVATE = "caller-tag-fixture"
_TAGS = {
    "id": _PRIVATE,
    " 空 ": ' \t東京 / e\u0301 "blue"\n ',
    "": "",
    "界" * 64: "🌿" * 512,
    **{f"tag-{i}": str(i) for i in range(12)},
}


def _check_events(events, snapshot_kinds, expected):
    assert [e.sequence_number for e in events] == list(range(len(events)))
    snapshots = []
    for event in events:
        serialized = event.model_dump(exclude={"response"}, exclude_unset=True)
        if (response := getattr(event, "response", None)) is not None:
            assert response.metadata == expected
            assert _PRIVATE not in str(response.output) and _PRIVATE not in str(
                response.error
            )
            snapshots.append(event)
        assert "metadata" not in serialized and _PRIVATE not in str(serialized)
    assert [e.type for e in snapshots] == snapshot_kinds
    assert len({(e.response.id, e.response.created_at) for e in snapshots}) == 1
    return snapshots[-1].response


@pytest.mark.parametrize(("finish", "status"), [(1, "completed"), (2, "incomplete")])
async def test_strict_sdk_tag_roundtrip_does_not_change_generation(
    route, sdk, finish, status
):
    bodies = []

    async def prepare(*, signature_migration, **kwargs):
        body = encode_request_body(**kwargs)
        bodies.append(body)
        return PreparedRequest(url="http://fixture.invalid", headers={}, body=body)

    route.app.dependency_overrides[get_client]().prepare_request = prepare
    route.wire.raw = wire(chunk([text("Blue.")], finish))
    request = {**_REQUEST, "temperature": 0.25, "max_output_tokens": 32}
    unary = await sdk.responses.create(**request, metadata=_TAGS)
    assert unary.metadata == _TAGS and unary.id != _PRIVATE
    async with sdk.responses.stream(**request, metadata=_TAGS) as stream:
        terminal = _check_events(
            [e async for e in stream],
            ["response.created", "response.in_progress", f"response.{status}"],
            _TAGS,
        )
        if status == "completed":
            assert (await stream.get_final_response()).metadata == _TAGS
    for result in (unary, terminal):
        assert result.status == status and result.output_text == "Blue."
        if status == "incomplete":
            assert result.incomplete_details.reason == "max_output_tokens"

    following = await sdk.responses.create(**request)
    assert following.metadata is None and "metadata" not in following.model_fields_set
    # All generation fields, not just the prompt, go through the production codec.
    assert len(bodies) == 3 and bodies[0] == bodies[1] == bodies[2]
    assert _PRIVATE not in bodies[0] and "Which color?" in bodies[0]


async def test_overlapping_requests_keep_their_own_copied_tags(route, sdk, monkeypatch):
    prepare = routes_compat.responses_to_gemini_request
    barrier = asyncio.Barrier(3)

    async def overlap(request):
        if request.metadata is not None:
            request.metadata.clear()
        await barrier.wait()
        return await prepare(request)

    monkeypatch.setattr(routes_compat, "responses_to_gemini_request", overlap)
    route.wire.raw = wire(chunk([text("Blue.")], 1))
    tags = [{"batch": "A"}, {"batch": "B"}, None]
    async with asyncio.timeout(5):
        results = await asyncio.gather(
            *(sdk.responses.create(**_REQUEST, metadata=value) for value in tags)
        )
    assert [result.metadata for result in results] == tags


@pytest.mark.parametrize(
    "value",
    [
        None,
        {},
        {"null": None},
        {"number": 1},
        {"flag": False},
        {"valid": _PRIVATE, "bad": ["other"]},
        {"nested": {"key": "value"}},
        {str(i): "" for i in range(17)},
        {"界" * 65: ""},
        {"tag": "🌿" * 513},
        {"bad": "\ud800"},
        {"\udfff": "bad key"},
    ],
)
async def test_unsupported_maps_stay_omitted_without_rejecting_the_turn(route, value):
    route.wire.raw = wire(chunk([text("Blue.")], 1))
    for streaming in (False, True):
        raw = await route.raw.post(
            "/v1/responses",
            # JSON can carry an escaped, unpaired surrogate although UTF-8 cannot.
            content=json.dumps({**_REQUEST, "metadata": value, "stream": streaming}),
            headers={"content-type": "application/json"},
        )
        assert raw.status_code == 200
        if streaming:
            events = sse_events(raw.text)
            assert events[-1]["type"] == "response.completed"
            snapshots = [e["response"] for e in events if "response" in e]
            assert len(snapshots) == 3
        else:
            snapshots = [raw.json()]
        assert snapshots[-1]["status"] == "completed"
        assert all("metadata" not in obj for obj in snapshots)


@pytest.mark.parametrize("stream", [False, True])
@pytest.mark.parametrize("committed", [False, True])
async def test_preparation_error_tags_only_existing_responses(
    monkeypatch, isolated_stream, stream, committed
):
    committed_body = asyncio.Event()

    def observe(msg):
        if msg.get("body") in (b": keepalive\n\n", b" \n"):
            committed_body.set()

    observer = _ASGIObserver(observe)
    monkeypatch.setattr(settings, "nonstream_keepalive", True)
    monkeypatch.setattr(settings, "stream_heartbeat_interval", 0.01 if committed else 5)
    if committed:
        convert = routes_compat.responses_to_gemini_request

        async def delayed(request):
            await committed_body.wait()
            return await convert(request)

        monkeypatch.setattr(routes_compat, "responses_to_gemini_request", delayed)
    generate = AsyncMock(side_effect=AssertionError("unexpected generation"))
    monkeypatch.setattr(routes_compat, "handle_gemini_generate_content", generate)
    monkeypatch.setitem(app.dependency_overrides, get_client, object)
    request = {**_REQUEST, "previous_response_id": "resp_fixture", "metadata": _TAGS}
    async with asyncio.timeout(5), observer.client() as client:
        if committed and stream:
            async with client.responses.stream(**request) as events:
                failed = _check_events(
                    [e async for e in events],
                    ["response.created", "response.failed"],
                    _TAGS,
                )
            assert failed.error.code == "invalid_prompt" and not failed.output
            assert "previous_response_id" in failed.error.message
        else:
            exc_type = (
                openai.APIResponseValidationError
                if committed
                else openai.BadRequestError
            )
            with pytest.raises(exc_type) as exc:
                await client.responses.create(**request, stream=stream)
            # Pre-commit JSON errors and whitespace-committed unary JSON errors
            # never contained a Response object. Do not manufacture one for tags.
            body = exc.value.response.json()
            assert (
                set(body) == {"error"}
                and "previous_response_id" in body["error"]["message"]
            )
            assert "metadata" not in body["error"] and _PRIVATE not in str(body)
    assert committed_body.is_set() == committed
    assert observer.statuses == [200 if committed else 400]
    generate.assert_not_awaited()


@pytest.mark.parametrize("ending", ["upstream-error", "deadline", "disconnect"])
async def test_partial_output_and_stream_ending_preserve_scope(
    monkeypatch, isolated_stream, ending
):
    closed = asyncio.Event()

    async def frames() -> AsyncGenerator[dict[str, object], None]:
        try:
            yield {"candidates": [{"content": {"parts": [{"text": "Blue."}]}}]}
            if ending == "upstream-error":
                yield {"error": {"code": 429, "message": "fixture busy"}}
            else:
                await asyncio.Event().wait()
        finally:
            closed.set()

    async def generate(*args, **kwargs):
        return GeminiStreamResponse(frames())

    monkeypatch.setattr(routes_compat, "handle_gemini_generate_content", generate)
    monkeypatch.setitem(app.dependency_overrides, get_client, object)
    if ending == "disconnect":
        client = _Client("responses", stream=True, spec_version="2.4")
        client._body_parts = [
            json.dumps({**_REQUEST, "metadata": _TAGS, "stream": True}).encode()
        ]

        async def send(msg):
            await client.send(msg)
            if msg.get("body", b"").startswith(b"event: response.output_text.delta\n"):
                client.disconnect.set()

        async with asyncio.timeout(5):
            await app(client.scope, client.receive, send)
        events = sse_events(
            b"".join(msg.get("body", b"") for msg in client.messages).decode()
        )
        assert events[-1]["type"] == "response.output_text.delta"
        assert [
            (e["type"], e["response"]["metadata"]) for e in events if "response" in e
        ] == [("response.created", _TAGS), ("response.in_progress", _TAGS)]
    else:
        expire = _arm_wire_deadline(monkeypatch)

        def observe(msg):
            if ending == "deadline" and msg.get("body", b"").startswith(
                b"event: response.output_text.delta\n"
            ):
                expire()

        observer = _ASGIObserver(observe)
        async with (
            asyncio.timeout(5),
            observer.client() as sdk,
            sdk.responses.stream(
                model=MODEL, input=_REQUEST["input"], metadata=_TAGS
            ) as events,
        ):
            failed = _check_events(
                [e async for e in events],
                ["response.created", "response.in_progress", "response.failed"],
                _TAGS,
            )
        assert failed.output_text == "Blue." and failed.output[0].status == "incomplete"
        code, reason = (
            ("server_error", "total timeout")
            if ending == "deadline"
            else ("rate_limit_exceeded", "fixture busy")
        )
        assert failed.error.code == code and reason in failed.error.message
    assert closed.is_set()
