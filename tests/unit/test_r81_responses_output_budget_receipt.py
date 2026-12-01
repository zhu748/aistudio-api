"""The public Responses budget belongs to the current request, not its output."""

import asyncio
import json
from collections.abc import AsyncGenerator

import openai
import pytest
from test_ordered_tool_routes import chunk, sse_events, wire
from test_r12_chat_allowed_tools import sdk as sdk
from test_r64_responses_instruction_receipt import bodies as bodies
from test_responses_failure_sdk import (
    _arm_wire_deadline,
    _ASGIObserver,
    isolated_stream as isolated_stream,
)
from test_signed_part_roundtrip import MODEL, route as route, signature, thought

from aistudio_api.api import routes_compat
from aistudio_api.api.app import app
from aistudio_api.api.dependencies import get_client
from aistudio_api.api.request_middleware import RequestMiddleware
from aistudio_api.application.api_service_gemini import GeminiStreamResponse
from aistudio_api.config import settings
from aistudio_api.domain import tool_signatures
from aistudio_api.infrastructure.gateway.wire_spec import (
    GenerationConfigIndex,
    TopLevelIndex,
)
from aistudio_api.infrastructure.gateway.wire_types import AistudioContent, AistudioPart

_FIELD = "max_output_tokens"
_REQUEST = {"model": MODEL, "input": "Read the swatch."}


def _check(response, cap):
    assert response.max_output_tokens == cap
    assert (_FIELD in response.model_fields_set) == (cap is not None)
    assert {"top_p", "temperature"}.isdisjoint(response.model_fields_set)


def _snapshots(events, kinds, cap):
    assert [e.sequence_number for e in events] == list(range(len(events)))
    snapshots = [e for e in events if hasattr(e, "response")]
    assert [e.type for e in snapshots] == kinds
    assert len({(e.response.id, e.response.created_at) for e in snapshots}) == 1
    for e in snapshots:
        _check(e.response, cap)
    for e in events:
        assert _FIELD not in e.model_dump(exclude={"response"}, exclude_unset=True)
    return snapshots[-1].response


@pytest.mark.parametrize("streaming", [False, True])
async def test_stock_sdk_can_reuse_cap_without_inheriting_it_from_signed_items(
    route, sdk, bodies, monkeypatch, tmp_path, streaming
):
    reasoning = thought("Compare the colors.", "reasoning owner")
    visible = AistudioPart(text="Checking.")
    call = AistudioPart(
        function_call=("swatch", {}, "blue"), thought_signature=signature("call owner")
    )
    route.wire.raw = wire(
        chunk([p.to_wire() for p in (reasoning, visible, call)]),
        [*chunk([], 1), None, [17, 3, 22, 4, None, None, None, None, None, 2]],
    )
    opts = dict(
        **_REQUEST,
        max_output_tokens=37,
        temperature=0,
        include=["reasoning.encrypted_content"],
    )
    if streaming:
        async with sdk.responses.stream(**opts) as stream:
            _snapshots(
                [e async for e in stream],
                ["response.created", "response.in_progress", "response.completed"],
                37,
            )
            first = await stream.get_final_response()
    else:
        first = await sdk.responses.create(**opts)
    _check(first, 37)
    assert first.status == "completed" and first.output_text == "Checking."
    assert (
        first.usage.input_tokens,
        first.usage.output_tokens,
        first.usage.total_tokens,
    ) == (17, 5, 22)
    assert (
        first.output[0].extra_content["google"]["thought_signature"]
        == reasoning.thought_signature
    )
    assert (
        first.output[2].extra_content["google"]["thought_signature"]
        == call.thought_signature
    )

    # Each follow-up replays only the same client-owned items and synthetic result.
    monkeypatch.setattr(
        tool_signatures,
        "_cache_instance",
        tool_signatures.ThoughtSignatureCache(tmp_path / "cold.json"),
    )
    history = [
        {"role": "user", "content": _REQUEST["input"]},
        *first.output,
        {"type": "function_call_output", "call_id": "blue", "output": "Blue."},
    ]
    route.wire.reply(AistudioPart(text="Noted."))
    for options, expected in [
        ({_FIELD: 37}, 37),
        ({_FIELD: first.max_output_tokens}, 37),
        ({}, None),
    ]:
        reply = await sdk.responses.create(model=MODEL, input=history, **options)
        _check(reply, expected)
        assert reply.output_text == "Noted."
    original, explicit, echoed, omitted = bodies
    cfg, slot = TopLevelIndex.GENERATION_CONFIG, GenerationConfigIndex.MAX_TOKENS
    assert original[cfg][slot] == explicit[cfg][slot] == 37 and explicit == echoed
    assert omitted[cfg][slot] != 37
    omitted[cfg][slot] = 37
    assert omitted == echoed  # No other wire setting or historical part differs.
    assert (
        echoed[TopLevelIndex.CONTENTS][1]
        == AistudioContent("model", [reasoning, visible, call]).to_wire()
    )


@pytest.mark.parametrize(
    ("fields", "receipt", "encoded"),
    [
        ({}, None, 65536),  # Fixture default only; it is not a Response receipt.
        ({_FIELD: None}, None, 65536),
        ({_FIELD: 0}, None, 0),
        ({_FIELD: -1}, None, -1),
        ({_FIELD: "37"}, 37, 37),  # Existing request-model coercion, not raw JSON.
        ({_FIELD: 2**63 + 1}, 2**63 + 1, 2**63 + 1),
    ],
)
async def test_raw_incomplete_snapshots_keep_existing_wire_and_reason(
    route, bodies, fields, receipt, encoded
):
    route.wire.raw = wire(chunk([AistudioPart(text="Blue.").to_wire()], 2))
    for stream in (False, True):
        raw = await route.raw.post(
            "/v1/responses", json={**_REQUEST, **fields, "stream": stream}
        )
        assert raw.status_code == 200
        if stream:
            events = sse_events(raw.text)
            snapshots = [e["response"] for e in events if "response" in e]
            assert [s["status"] for s in snapshots] == [
                "in_progress",
                "in_progress",
                "incomplete",
            ]
            assert events[-1]["type"] == "response.incomplete"
        else:
            snapshots = [raw.json()]
        for response in snapshots:
            assert response.get(_FIELD) == receipt and (_FIELD in response) == (
                receipt is not None
            )
        assert snapshots[-1]["incomplete_details"] == {"reason": _FIELD}
    assert bodies[0] == bodies[1]
    assert (
        bodies[0][TopLevelIndex.GENERATION_CONFIG][GenerationConfigIndex.MAX_TOKENS]
        == encoded
    )


@pytest.mark.parametrize(
    "ending", ["early", "buffered", "preparation", "prep-timeout", "source", "timeout"]
)
async def test_budget_on_existing_failure_snapshots_only(
    monkeypatch, isolated_stream, ending
):
    expire = _arm_wire_deadline(monkeypatch)
    committed = asyncio.Event()

    def observe(msg):
        body = msg.get("body", b"")
        if body in (b": keepalive\n\n", b" \n") and not committed.is_set():
            committed.set()
            if ending == "prep-timeout":
                expire()
        if ending == "timeout" and body.startswith(
            b"event: response.output_text.delta\n"
        ):
            expire()

    observer = _ASGIObserver(observe)
    convert = routes_compat.responses_to_gemini_request

    async def prepare(request):
        if ending == "prep-timeout":
            await asyncio.Event().wait()
        if ending in ("buffered", "preparation"):
            await committed.wait()
        return await convert(request)

    async def frames() -> AsyncGenerator[dict[str, object], None]:
        yield {"candidates": [{"content": {"parts": [{"text": "Blue."}]}}]}
        if ending == "timeout":
            await asyncio.Event().wait()
        yield {"error": {"code": 429, "message": "fixture busy"}}

    async def generate(*args, **kwargs):
        assert ending in ("source", "timeout")
        return GeminiStreamResponse(frames())

    records = []

    async def record(row, *args):
        records.append(row)

    monkeypatch.setattr(RequestMiddleware, "_persist", staticmethod(record))
    monkeypatch.setattr(settings, "nonstream_keepalive", True)
    monkeypatch.setattr(routes_compat, "responses_to_gemini_request", prepare)
    monkeypatch.setattr(routes_compat, "handle_gemini_generate_content", generate)
    monkeypatch.setitem(app.dependency_overrides, get_client, object)
    late_output = ending in ("source", "timeout")
    req = {
        **_REQUEST,
        _FIELD: 37,
        "previous_response_id": None if late_output else "resp_fixture",
    }
    async with asyncio.timeout(5), observer.client() as client:
        if ending in ("early", "buffered"):
            kind = (
                openai.BadRequestError
                if ending == "early"
                else openai.APIResponseValidationError
            )
            with pytest.raises(kind) as exc:
                await client.responses.create(**req, stream=ending == "early")
            assert observer.statuses == [400 if ending == "early" else 200]
            body = exc.value.response.json()
            assert set(body) == {"error"} and _FIELD not in str(body)
        else:
            async with client.responses.stream(**req) as stream:
                progress = ["response.in_progress"] if late_output else []
                failed = _snapshots(
                    [e async for e in stream],
                    ["response.created", *progress, "response.failed"],
                    37,
                )
            assert observer.statuses == [200] and failed.status == "failed"
            assert failed.output_text == ("Blue." if late_output else "")
            code, reason = {
                "preparation": ("invalid_prompt", "previous_response_id"),
                "source": ("rate_limit_exceeded", "fixture busy"),
                "prep-timeout": ("server_error", "total timeout"),
                "timeout": ("server_error", "total timeout"),
            }[ending]
            assert failed.error is not None
            assert failed.error.code == code and reason in failed.error.message
    assert len(records) == 1 and _FIELD not in records[0]["request_parameters"]
    assert _REQUEST["input"] not in json.dumps(records[0])
