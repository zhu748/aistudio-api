"""A stateless Responses endpoint must not pretend an inline turn is a job."""

from unittest.mock import AsyncMock

import openai
import pytest
from test_compat_media_routes import _client_options, _serialized_contents
from test_ordered_tool_routes import wire_source as wire_source
from test_r20_responses_file_refs import (
    no_media_client as no_media_client,
    reject_before_io as reject_before_io,
)
from test_r23_responses_state_refs import _PAST, _turn
from test_responses_failure_sdk import _ASGIObserver
from test_signed_part_roundtrip import route as route, signature, thought

from aistudio_api.api import routes_compat
from aistudio_api.domain import tool_signatures
from aistudio_api.infrastructure.gateway.wire_types import AistudioPart

_PRIVATE = "private-background-fixture"
_REFERENCE = {"type": "item_reference", "id": _PRIVATE}


@pytest.mark.parametrize("stream", [False, True])
@pytest.mark.parametrize(
    ("params", "items", "field"),
    [
        ({}, [], "background=true"),
        (
            {"previous_response_id": _PRIVATE, "conversation": _PRIVATE},
            [_REFERENCE],
            "previous_response_id",
        ),
        ({"conversation": _PRIVATE}, [_REFERENCE], "conversation"),
        ({"conversation": {"id": _PRIVATE}}, [_REFERENCE], "conversation.id"),
        ({"prompt": {"id": _PRIVATE}}, [_REFERENCE], "prompt.id"),
        ({}, [_REFERENCE], "input[1].id (item_reference)"),
        (
            {},
            [{"type": "custom_tool_call", "input": _PRIVATE}],
            "input[1].type (custom_tool_call)",
        ),
    ],
)
async def test_background_fails_before_keepalive_media_or_dispatch(
    reject_before_io, monkeypatch, stream, params, items, field
):
    keepalive = AsyncMock(side_effect=AssertionError("unexpected inline response"))
    monkeypatch.setattr(routes_compat, "keepalive_response", keepalive)
    observer = _ASGIObserver()
    async with observer.client() as client:
        with pytest.raises(openai.BadRequestError) as exc:
            await _turn(
                client, stream, input=[_PAST, *items], background=True, **params
            )
    assert observer.statuses == [400] and not observer.heartbeat.is_set()
    assert exc.value.type == "invalid_request_error"
    assert exc.value.response.headers["content-type"] == "application/json"
    message = exc.value.response.json()["error"]["message"]
    assert message.startswith(field + " is not supported")
    if field == "background=true":
        assert all(word in message for word in ("inline", "false", "stream"))
    assert _PRIVATE not in message and "fixture.invalid" not in message
    keepalive.assert_not_awaited()


@pytest.mark.parametrize("stream", [False, True])
async def test_other_background_values_preserve_inline_signed_tool_history(
    route, monkeypatch, tmp_path, stream
):
    wire = _serialized_contents(route)
    prompt = {"role": "user", "content": "Read a card."}
    owners = [
        thought("Which card?", "note"),
        AistudioPart(
            function_call=("card", {"label": "A"}, "call_A"),
            thought_signature=signature("A"),
        ),
    ]
    result = {"type": "function_call_output", "call_id": "call_A", "output": "jade"}
    route.wire.reply(*owners)
    async with openai.AsyncOpenAI(
        base_url="http://fixture.invalid/v1", **_client_options(route)
    ) as client:
        first = await _turn(
            client, stream, input=[prompt], include=["reasoning.encrypted_content"]
        )
        monkeypatch.setattr(
            tool_signatures,
            "_cache_instance",
            tool_signatures.ThoughtSignatureCache(tmp_path / "cold.json"),
        )
        route.wire.reply(AistudioPart(text="Noted."))
        for extra in [
            {},
            *({"background": value} for value in (False, None, "true", 1, {"id": 1})),
        ]:
            reply = await _turn(
                client, stream, input=[prompt, *first.output, result], extra_body=extra
            )
            assert reply.status == "completed" and reply.output_text == "Noted."
            assert wire[-1] == [
                [[AistudioPart(text=prompt["content"]).to_wire()], "user"],
                [[part.to_wire() for part in owners], "model"],
                [
                    [
                        AistudioPart(
                            function_response=("card", {"result": "jade"}, "call_A")
                        ).to_wire()
                    ],
                    "user",
                ],
            ]
