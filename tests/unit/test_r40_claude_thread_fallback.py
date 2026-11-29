"""A stateless Messages adapter must not acknowledge server-held history."""

import inspect
import json
from typing import Any
from unittest.mock import AsyncMock

import anthropic
import httpx2
import pytest
from anthropic.types.beta import BetaMessage
from test_signed_part_roundtrip import (
    HEADERS,
    MODEL,
    route as route,
    signature,
    thought,
)

from aistudio_api.api import routes_compat
from aistudio_api.api.dependencies import get_client
from aistudio_api.application.compat_shared import decode_signature_envelope
from aistudio_api.infrastructure.gateway.client import PreparedRequest
from aistudio_api.infrastructure.gateway.wire_codec import AistudioWireCodec
from aistudio_api.infrastructure.gateway.wire_spec import TopLevelIndex
from aistudio_api.infrastructure.gateway.wire_types import AistudioPart

_PROMPT = {"role": "user", "content": "Read both samples."}
_TOOL = {
    "name": "read_sample",
    "description": "Read a sample",
    "input_schema": {"type": "object"},
}
_SYSTEM = "Keep the samples separate."


@pytest.mark.parametrize("stream", [False, True])
@pytest.mark.parametrize("mode", ["default", "already_open", "thread_false"])
@pytest.mark.filterwarnings(
    "ignore:Tool 'read_sample' not found in tool runner:UserWarning"
)
async def test_strict_tool_runner_replays_full_signed_history(route, stream, mode):
    parts = [
        thought("Check both.", "thought"),
        *(
            AistudioPart(
                function_call=("read_sample", {"sample": k}, k),
                thought_signature=signature(k),
            )
            for k in "AB"
        ),
    ]
    route.wire.reply(*parts)
    wire = []
    codec = AistudioWireCodec()

    async def prepare(*, model, contents, system_instruction_content, tools, **kwargs):
        body = codec.encode(
            codec.build_request(
                model=model,
                contents=contents,
                system_instruction_content=system_instruction_content,
                tools=tools,
            )
        )
        wire.append(json.loads(body))
        return PreparedRequest(url="http://fixture.invalid", headers={}, body=body)

    route.app.dependency_overrides[get_client]().prepare_request = prepare
    requests = []
    statuses = []
    inner = httpx2.ASGITransport(route.app)

    async def dispatch(request):
        body = json.loads(await request.aread())
        requests.append(body)
        if mode == "already_open" and len(requests) == 1:
            # An older node silently ignored create. The same SDK instance
            # now sends a continue to the updated node, holding full history.
            old_body = dict(body)
            assert old_body.pop("thread") == {"type": "create"}
            request = httpx2.Request(
                "POST", request.url, json=old_body, headers=HEADERS
            )
        response = await inner.handle_async_request(request)
        statuses.append(response.status_code)
        return response

    http = httpx2.AsyncClient(transport=httpx2.MockTransport(dispatch))
    async with anthropic.AsyncAnthropic(
        api_key="fixture",
        base_url="http://fixture.invalid",
        http_client=http,
        default_headers=HEADERS,
        max_retries=0,
        _strict_response_validation=True,
    ) as client:
        make_runner = client.beta.messages.tool_runner
        if "thread" not in inspect.signature(make_runner).parameters:
            pytest.skip("This SDK predates tool-runner threads")
        params: dict[str, Any] = {
            "model": MODEL,
            "messages": [_PROMPT],
            "max_tokens": 128,
            "system": _SYSTEM,
            "tools": [_TOOL],
            "stream": stream,
            "max_iterations": 2,
            **({"thread": False} if mode == "thread_false" else {}),
        }
        runner = make_runner(**params)
        replies = []
        async for entry in runner:
            message = (
                entry
                if isinstance(entry, BetaMessage)
                else await entry.get_final_message()
            )
            replies.append(message)
            if len(replies) == 1:
                # No callable is registered or executed; the harness provides
                # two synthetic results in the reverse of the signed call order.
                runner.append_messages(
                    message.to_param(),
                    {
                        "role": "user",
                        "content": [
                            {
                                "type": "tool_result",
                                "tool_use_id": "B",
                                "content": " B\r\n",
                            },
                            {
                                "type": "tool_result",
                                "tool_use_id": "A",
                                "content": " A ",
                                "is_error": True,
                            },
                        ],
                    },
                )
                route.wire.reply(AistudioPart(text="Recorded."))

    assert [r.stop_reason for r in replies] == ["tool_use", "end_turn"]
    assert [r.get("thread") for r in requests] == {
        "default": [{"type": "create"}, None, None],
        "already_open": [
            {"type": "create"},
            {"type": "continue", "previous_message_id": replies[0].id},
            None,
        ],
        "thread_false": [None, None],
    }[mode]
    assert (
        statuses
        == {
            "default": [400, 200, 200],
            "already_open": [200, 400, 200],
            "thread_false": [200, 200],
        }[mode]
    )
    assert len(wire) == 2
    assert requests[-1]["tools"] == [_TOOL] and requests[-1]["system"] == _SYSTEM
    # Assert the actual client body as well: a warm gateway cache must not
    # hide a stripped or moved signature in the full-history retry.
    reasoning, *calls = requests[-1]["messages"][1]["content"]
    assert (
        decode_signature_envelope(reasoning["signature"]) == parts[0].thought_signature
    )
    assert [
        (c["id"], c["extra_content"]["google"]["thought_signature"]) for c in calls
    ] == [(owner, signature(owner)) for owner in "AB"]
    first, followup = wire
    assert _SYSTEM in str(first[TopLevelIndex.SYSTEM_INSTRUCTION])
    assert _TOOL["name"] in str(first[TopLevelIndex.TOOLS])
    for field in (TopLevelIndex.SYSTEM_INSTRUCTION, TopLevelIndex.TOOLS):
        assert first[field] == followup[field]
    assert followup[TopLevelIndex.CONTENTS] == [
        [[AistudioPart(text=_PROMPT["content"]).to_wire()], "user"],
        [[p.to_wire() for p in parts], "model"],
        [
            [
                AistudioPart(
                    function_response=("read_sample", {"result": " B\r\n"}, "B")
                ).to_wire(),
                AistudioPart(
                    function_response=(
                        "read_sample",
                        {"result": " A ", "is_error": True},
                        "A",
                    )
                ).to_wire(),
            ],
            "user",
        ],
    ]


@pytest.mark.parametrize("stream", [False, True])
@pytest.mark.parametrize(
    "thread",
    [
        {"type": "create"},
        {"type": "continue", "previous_message_id": "private-fixture-ref"},
    ],
)
async def test_thread_negotiation_precedes_heartbeat_and_preparation(
    route, monkeypatch, stream, thread
):
    keepalive = AsyncMock(side_effect=AssertionError("must negotiate before keepalive"))
    monkeypatch.setattr(routes_compat, "keepalive_response", keepalive)
    response = await route.raw.post(
        "/v1/messages",
        json={
            "model": MODEL,
            "messages": [_PROMPT],
            "max_tokens": 128,
            "stream": stream,
            "thread": thread,
        },
    )
    assert (
        response.status_code == 400
        and response.headers["content-type"] == "application/json"
    )
    body = response.json()
    assert body["type"] == "error" and body["error"]["type"] == "invalid_request_error"
    assert body["error"]["details"] == {
        "error_code": "thread_unsupported_request",
        "unsupported": ["thread"],
    }
    assert (
        "full conversation" in body["error"]["message"]
        and "private-fixture-ref" not in response.text
    )
    keepalive.assert_not_awaited()


@pytest.mark.parametrize(
    "thread",
    [
        None,
        False,
        True,
        "create",
        {},
        {"type": "future"},
        {"type": "continue"},
        {"type": "continue", "previous_message_id": "  "},
        {"type": "continue", "previous_message_id": 42},
    ],
)
async def test_ignored_thread_placeholders_and_nested_lookalikes_preserve_generation(
    route, thread
):
    route.wire.reply(AistudioPart(text="Unchanged."))
    response = await route.raw.post(
        "/v1/messages",
        json={
            "model": MODEL,
            "messages": [{**_PROMPT, "thread": {"type": "create"}}],
            "thread": thread,
        },
    )
    assert response.status_code == 200
    assert response.json()["content"] == [{"type": "text", "text": "Unchanged."}]


async def test_thread_negotiation_does_not_apply_to_count_tokens(route):
    body = {"model": MODEL, "messages": [_PROMPT]}
    baseline = await route.raw.post("/v1/messages/count_tokens", json=body)
    threaded = await route.raw.post(
        "/v1/messages/count_tokens", json={**body, "thread": {"type": "create"}}
    )
    assert baseline.status_code == threaded.status_code == 200
    assert baseline.json() == threaded.json()
