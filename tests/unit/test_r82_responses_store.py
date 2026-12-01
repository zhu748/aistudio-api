"""Storage is an explicit request for later retrieval, not an inline option."""

from unittest.mock import AsyncMock

import openai
import pytest
from test_ordered_tool_routes import wire_source as wire_source
from test_r12_chat_allowed_tools import sdk as sdk
from test_r20_responses_file_refs import (
    no_media_client as no_media_client,
    reject_before_io as reject_before_io,
)
from test_r23_responses_state_refs import _PAST, _turn
from test_r64_responses_instruction_receipt import bodies as bodies
from test_responses_failure_sdk import _ASGIObserver
from test_signed_part_roundtrip import MODEL, route as route, signature, thought

from aistudio_api.api import routes_compat
from aistudio_api.domain import tool_signatures
from aistudio_api.infrastructure.gateway.wire_spec import TopLevelIndex
from aistudio_api.infrastructure.gateway.wire_types import AistudioContent, AistudioPart

_REF = {"type": "item_reference", "id": "private-fixture"}
_STORE = "store=true is not supported"


@pytest.mark.parametrize("stream", [False, True])
@pytest.mark.parametrize(
    ("fields", "prefix"),
    [
        ({}, _STORE),
        (
            {"previous_response_id": _REF["id"], "conversation": _REF["id"]},
            "previous_response_id",
        ),
        (
            {"conversation": {"id": _REF["id"]}, "prompt": {"id": _REF["id"]}},
            "conversation.id",
        ),
        ({"prompt": {"id": _REF["id"]}, "input": [_PAST, _REF]}, "prompt.id"),
        ({"input": [_PAST, _REF], "background": True}, "input[1].id (item_reference)"),
        ({"input": None, "background": True}, "input is required"),
        ({"background": True}, "background=true"),
    ],
)
async def test_explicit_storage_rejected_before_keepalive_or_io(
    reject_before_io, monkeypatch, stream, fields, prefix
):
    keepalive = AsyncMock(side_effect=AssertionError("unexpected inline response"))
    monkeypatch.setattr(routes_compat, "keepalive_response", keepalive)
    observer = _ASGIObserver()
    async with observer.client() as client:
        with pytest.raises(openai.BadRequestError) as exc:
            await _turn(client, stream, store=True, **{"input": [_PAST], **fields})
    assert observer.statuses == [400] and not observer.heartbeat.is_set()
    assert exc.value.type == "invalid_request_error"
    assert exc.value.response.headers["content-type"] == "application/json"
    message = exc.value.response.json()["error"]["message"]
    assert message.startswith(prefix)
    if prefix == _STORE:
        assert all(s in message for s in ("false", "input", "output", "inline"))
    assert _REF["id"] not in message and "fixture.invalid" not in message
    keepalive.assert_not_awaited()


@pytest.mark.parametrize("stream", [False, True])
async def test_invalid_store_still_uses_existing_boolean_validation(
    reject_before_io, stream
):
    observer = _ASGIObserver()
    async with observer.client() as client:
        for value in ("other", 2, {}, []):
            with pytest.raises(openai.BadRequestError) as exc:
                await _turn(client, stream, input="Hello.", extra_body={"store": value})
            message = "1 validation error: store: Input should be a valid boolean"
            if value in ("other", 2):
                message += ", unable to interpret input"
            assert exc.value.response.json() == {
                "error": {
                    "message": message,
                    "type": "invalid_request_error",
                    "param": None,
                    "code": 400,
                }
            }
    assert observer.statuses == [400] * 4 and not observer.heartbeat.is_set()


async def _inline(client, streaming, items, extra):
    params = {
        "model": MODEL,
        "input": items,
        "include": ["reasoning.encrypted_content"],
        "max_output_tokens": 37,
        "extra_body": extra,
    }
    if streaming:
        async with client.responses.stream(**params) as response:
            events = [event async for event in response]
            final = await response.get_final_response()
        assert [e.sequence_number for e in events] == list(range(len(events)))
        snapshots = [e for e in events if hasattr(e, "response")]
        assert [e.type for e in snapshots] == [
            "response.created",
            "response.in_progress",
            "response.completed",
        ]
        receipts = [e.response for e in snapshots]
    else:
        final = await client.responses.create(**params)
        receipts = [final]
    assert final.status == "completed"
    for receipt in receipts:
        assert receipt.id == final.id and receipt.max_output_tokens == 37
        assert "store" not in receipt.model_fields_set
    return final


@pytest.mark.parametrize("stream", [False, True])
async def test_nonliteral_values_preserve_inline_receipts_and_cold_signed_replay(
    route, sdk, bodies, monkeypatch, tmp_path, stream
):
    prompt = {"role": "user", "content": "Read the swatch."}
    owners = [
        thought("Compare the hues.", "thought owner"),
        AistudioPart(text="Checking."),
        AistudioPart(
            function_call=("swatch", {"row": 2}, "call_A"),
            thought_signature=signature("call owner"),
        ),
    ]
    route.wire.reply(*owners)
    first = await _inline(sdk, not stream, [prompt], {})
    assert first.output_text == "Checking."
    history = [
        prompt,
        *first.output,
        {"type": "function_call_output", "call_id": "call_A", "output": "Blue."},
    ]
    route.wire.reply(AistudioPart(text="Noted."))
    for index, extra in enumerate(
        [
            {},
            *({"store": v} for v in (False, None, "true", "off", 1, 0, 1.0)),
        ]
    ):
        monkeypatch.setattr(
            tool_signatures,
            "_cache_instance",
            tool_signatures.ThoughtSignatureCache(tmp_path / f"cold-{index}.json"),
        )
        result = await _inline(sdk, stream, history, extra)
        assert result.output_text == "Noted."
        assert bodies[-1] == bodies[1]
    assert bodies[1][TopLevelIndex.CONTENTS] == [
        AistudioContent("user", [AistudioPart(text=prompt["content"])]).to_wire(),
        AistudioContent("model", owners).to_wire(),
        AistudioContent(
            "user",
            [AistudioPart(function_response=("swatch", {"result": "Blue."}, "call_A"))],
        ).to_wire(),
    ]
