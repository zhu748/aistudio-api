"""A Responses instruction receipt is caller-owned text, not the effective prompt."""

import asyncio
import json
from collections.abc import AsyncGenerator

import openai
import pytest
from fastapi.exceptions import RequestValidationError
from test_ordered_tool_routes import chunk, sse_events, text, wire
from test_r12_chat_allowed_tools import sdk as sdk
from test_responses_failure_sdk import (
    _arm_wire_deadline,
    _ASGIObserver,
    isolated_stream as isolated_stream,
)
from test_signed_part_roundtrip import MODEL, route as route, signature, thought

from aistudio_api.api import routes_compat
from aistudio_api.api.app import app, validation_exception_handler
from aistudio_api.api.dependencies import get_client
from aistudio_api.api.request_middleware import RequestMiddleware
from aistudio_api.api.schemas_compat import OpenAIResponsesRequest
from aistudio_api.application.api_service_gemini import GeminiStreamResponse
from aistudio_api.application.responses_service import responses_instruction_receipt
from aistudio_api.domain import tool_signatures
from aistudio_api.infrastructure.gateway.client import PreparedRequest
from aistudio_api.infrastructure.gateway.wire_codec import encode_request_body
from aistudio_api.infrastructure.gateway.wire_spec import TopLevelIndex
from aistudio_api.infrastructure.gateway.wire_types import AistudioContent, AistudioPart
from aistudio_api.infrastructure.signature_trace import get_signature_trace

_TOP = ' \tLabel the receipt-swatch: "青 / e\u0301".\r\n '
_SYSTEM = "inline-system-swatch"
_DEVELOPER = "inline-developer-swatch"
_USER = "Which color?"
_INPUT = [
    {"role": "system", "content": _SYSTEM},
    {"role": "developer", "content": [{"type": "input_text", "text": _DEVELOPER}]},
    {"role": "user", "content": _USER},
]
_REQUEST = {"model": MODEL, "input": _INPUT, "instructions": _TOP}


@pytest.fixture
def bodies(route):
    sent = []

    async def prepare(*, signature_migration, **kwargs):
        body = encode_request_body(**kwargs)
        sent.append(json.loads(body))
        return PreparedRequest(url="http://fixture.invalid", headers={}, body=body)

    route.app.dependency_overrides[get_client]().prepare_request = prepare
    return sent


def _check(response, instructions):
    assert response.instructions == instructions
    assert ("instructions" in response.model_fields_set) == (instructions is not None)
    elsewhere = response.model_dump_json(exclude={"instructions"}, exclude_unset=True)
    assert not any(s in elsewhere for s in ("receipt-swatch", _SYSTEM, _DEVELOPER))


def _snapshots(events, kinds, instructions):
    assert [event.sequence_number for event in events] == list(range(len(events)))
    snapshots = [e for e in events if hasattr(e, "response")]
    assert [e.type for e in snapshots] == kinds
    assert len({(e.response.id, e.response.created_at) for e in snapshots}) == 1
    for e in snapshots:
        _check(e.response, instructions)
    for event in events:
        outside = event.model_dump_json(exclude={"response"}, exclude_unset=True)
        assert not any(s in outside for s in ("receipt-swatch", _SYSTEM, _DEVELOPER))
    return snapshots[-1].response


@pytest.mark.parametrize("streaming", [False, True])
async def test_strict_sdk_stateless_replay_uses_receipt_and_original_signed_items(
    route, sdk, bodies, monkeypatch, tmp_path, streaming
):
    signed_thought = thought("Compare hues.", "reasoning owner")
    signed_call = AistudioPart(
        function_call=("read_swatch", {"id": 2}, "call_blue"),
        thought_signature=signature("call owner"),
    )
    message = AistudioPart(text="Checking.")
    route.wire.reply(signed_thought, message, signed_call)
    request = {**_REQUEST, "include": ["reasoning.encrypted_content"]}
    if streaming:
        async with sdk.responses.stream(**request) as stream:
            _snapshots(
                [e async for e in stream],
                ["response.created", "response.in_progress", "response.completed"],
                _TOP,
            )
            first = await stream.get_final_response()
    else:
        first = await sdk.responses.create(**request)
    _check(first, _TOP)
    reasoning, visible, call = first.output
    assert (reasoning.type, visible.type, call.type) == (
        "reasoning",
        "message",
        "function_call",
    )
    assert (
        reasoning.extra_content["google"]["thought_signature"]
        == signed_thought.thought_signature
    )
    assert (
        call.extra_content["google"]["thought_signature"]
        == signed_call.thought_signature
    )

    # No saved turn, cache repair or tool execution: the caller supplies the
    # completed output items, a synthetic result and the returned instructions.
    monkeypatch.setattr(
        tool_signatures,
        "_cache_instance",
        tool_signatures.ThoughtSignatureCache(tmp_path / "cold.json"),
    )
    history = list(_INPUT)
    history.extend(first.output)
    history.append(
        {"type": "function_call_output", "call_id": call.call_id, "output": "Blue."}
    )
    route.wire.reply(AistudioPart(text="Noted."))
    replay = await sdk.responses.create(
        model=MODEL, input=history, instructions=first.instructions
    )
    _check(replay, _TOP)
    assert replay.output_text == "Noted."
    # SDK history alone does not carry top-level instructions to another request.
    _check(await sdk.responses.create(model=MODEL, input=history), None)
    initial, following, without = bodies
    system = AistudioContent(
        "user", [AistudioPart(text="\n\n".join((_TOP, _SYSTEM, _DEVELOPER)))]
    )
    assert (
        initial[TopLevelIndex.SYSTEM_INSTRUCTION]
        == following[TopLevelIndex.SYSTEM_INSTRUCTION]
        == system.to_wire()
    )
    assert following[TopLevelIndex.CONTENTS] == [
        AistudioContent("user", [AistudioPart(text=_USER)]).to_wire(),
        AistudioContent("model", [signed_thought, message, signed_call]).to_wire(),
        AistudioContent(
            "user",
            [
                AistudioPart(
                    function_response=("read_swatch", {"result": "Blue."}, "call_blue")
                )
            ],
        ).to_wire(),
    ]
    assert (
        without[TopLevelIndex.SYSTEM_INSTRUCTION]
        == AistudioContent(
            "user", [AistudioPart(text="\n\n".join((_SYSTEM, _DEVELOPER)))]
        ).to_wire()
    )
    assert without[TopLevelIndex.CONTENTS] == following[TopLevelIndex.CONTENTS]


@pytest.mark.parametrize(
    ("fields", "present"),
    [
        pytest.param({}, False, id="omitted"),
        pytest.param({"instructions": None}, False, id="null"),
        pytest.param({"instructions": ""}, False, id="empty"),
        pytest.param({"instructions": " \t\r\n "}, True, id="only-whitespace"),
        pytest.param({"instructions": "a" * 16_384}, True, id="ascii-limit"),
        pytest.param({"instructions": "a" * 16_385}, False, id="ascii-over"),
        pytest.param({"instructions": "🌿" * 4096}, True, id="utf8-limit"),
        pytest.param({"instructions": "🌿" * 4096 + "x"}, False, id="utf8-over"),
    ],
)
async def test_incomplete_snapshots_bound_only_the_receipt_not_generation(
    route, sdk, bodies, fields, present
):
    route.wire.raw = wire(chunk([text("Blue.")], 2))
    request = {"model": MODEL, "input": _INPUT, **fields}
    value = fields.get("instructions")
    expected = value if present else None
    unary = await sdk.responses.create(**request)
    _check(unary, expected)
    async with sdk.responses.stream(**request) as stream:
        terminal = _snapshots(
            [e async for e in stream],
            ["response.created", "response.in_progress", "response.incomplete"],
            expected,
        )
    for result in (unary, terminal):
        assert result.status == "incomplete" and result.output_text == "Blue."
        assert result.incomplete_details.reason == "max_output_tokens"
    assert len(bodies) == 2 and bodies[0] == bodies[1]
    combined = "\n\n".join(x for x in (value, _SYSTEM, _DEVELOPER) if x)
    assert (
        bodies[0][TopLevelIndex.SYSTEM_INSTRUCTION]
        == AistudioContent("user", [AistudioPart(text=combined)]).to_wire()
    )


@pytest.mark.parametrize(
    "value", [["array-swatch"], {"text": "object-swatch"}, 7, "\ud800"]
)
async def test_malformed_values_are_never_returned_as_instructions(route, value):
    route.wire.reply(AistudioPart(text="Blue."))
    route.app.add_exception_handler(
        RequestValidationError, validation_exception_handler
    )
    for streaming in (False, True):
        result = await route.raw.post(
            "/v1/responses",
            content=json.dumps(
                {**_REQUEST, "instructions": value, "stream": streaming}
            ),
            headers={"content-type": "application/json"},
        )
        if isinstance(value, str):
            # Escaped lone surrogate, carried by this in-memory fake upstream.
            assert result.status_code == 200
            snapshots = (
                [e["response"] for e in sse_events(result.text) if "response" in e]
                if streaming
                else [result.json()]
            )
            assert snapshots[-1]["status"] == "completed"
            assert all("instructions" not in response for response in snapshots)
        else:
            assert result.status_code == 400 and set(result.json()) == {"error"}
            assert "swatch" not in result.text


def test_receipt_does_not_encode_an_overlong_string_or_read_an_implicit_default():
    class Long(str):
        def encode(self, *args, **kwargs):
            raise AssertionError("oversized value must not be copied")

    assert (
        responses_instruction_receipt(
            OpenAIResponsesRequest.model_construct(
                model=MODEL, instructions=Long("x" * 16_385)
            )
        )
        is None
    )
    assert (
        responses_instruction_receipt(
            OpenAIResponsesRequest.model_construct(
                _fields_set={"model"}, model=MODEL, instructions="default-swatch"
            )
        )
        is None
    )


@pytest.mark.parametrize("ending", ["early", "preparation", "source", "deadline"])
async def test_failure_receipt_only_on_existing_response_not_error_trace_or_history(
    monkeypatch, isolated_stream, ending
):
    expire = _arm_wire_deadline(monkeypatch)

    def after_send(msg):
        if ending == "deadline" and msg.get("body", b"").startswith(
            b"event: response.output_text.delta\n"
        ):
            expire()

    observer = _ASGIObserver(after_send)
    convert = routes_compat.responses_to_gemini_request

    async def prepare(request):
        if ending == "preparation":
            await observer.heartbeat.wait()
        return await convert(request)

    async def frames() -> AsyncGenerator[dict[str, object], None]:
        yield {"candidates": [{"content": {"parts": [{"text": "Blue."}]}}]}
        if ending == "deadline":
            await asyncio.Event().wait()
        yield {"error": {"code": 429, "message": "fixture busy"}}

    async def generate(*args, **kwargs):
        assert ending not in ("early", "preparation")
        return GeminiStreamResponse(frames())

    records = []

    async def observe_record(record, *args):
        trace = get_signature_trace()
        records.append(json.dumps([record, trace.to_dict() if trace else None]))

    monkeypatch.setattr(RequestMiddleware, "_persist", staticmethod(observe_record))
    monkeypatch.setattr(routes_compat, "responses_to_gemini_request", prepare)
    monkeypatch.setattr(routes_compat, "handle_gemini_generate_content", generate)
    monkeypatch.setitem(app.dependency_overrides, get_client, object)
    prior = "resp_fixture" if ending in ("early", "preparation") else None
    async with asyncio.timeout(5), observer.client() as sdk:
        if ending == "early":
            with pytest.raises(openai.BadRequestError) as exc:
                await sdk.responses.create(**_REQUEST, previous_response_id=prior)
            body = exc.value.response.json()
            assert (
                set(body) == {"error"}
                and "previous_response_id" in body["error"]["message"]
            )
            assert "receipt-swatch" not in str(body) and observer.statuses == [400]
        else:
            async with sdk.responses.stream(
                **_REQUEST, previous_response_id=prior
            ) as stream:
                progress = [] if ending == "preparation" else ["response.in_progress"]
                failed = _snapshots(
                    [e async for e in stream],
                    ["response.created", *progress, "response.failed"],
                    _TOP,
                )
            assert observer.statuses == [200] and failed.status == "failed"
            assert failed.output_text == ("" if ending == "preparation" else "Blue.")
            code, reason = {
                "preparation": ("invalid_prompt", "previous_response_id"),
                "deadline": ("server_error", "total timeout"),
                "source": ("rate_limit_exceeded", "fixture busy"),
            }[ending]
            assert failed.error is not None
            assert failed.error.code == code and reason in failed.error.message
    assert len(records) == 1 and not any(
        s in records[0] for s in ("receipt-swatch", _SYSTEM, _DEVELOPER)
    )
