"""A Claude tool result must not silently lose a reference to a tool."""

import asyncio
import logging

import anthropic
import pytest
from anthropic.types import ToolReferenceBlockParam, ToolResultBlockParam
from anthropic.types.beta import BetaToolReferenceBlockParam, BetaToolResultBlockParam
from test_compat_media_routes import _client_options, _serialized_contents
from test_ordered_tool_routes import sse_events, wire_source as wire_source
from test_r21_chat_file_ref import reject_before_io as reject_before_io
from test_r23_claude_opaque_history import _client
from test_responses_failure_sdk import _ASGIObserver
from test_signed_part_roundtrip import (
    MODEL,
    PROMPT,
    _claude_sdk_turn,
    route as route,
    signature,
)

from aistudio_api.api import routes_compat
from aistudio_api.api.schemas_compat import ClaudeMessagesRequest
from aistudio_api.application import compat_claude
from aistudio_api.config import settings
from aistudio_api.infrastructure.gateway.wire_types import AistudioPart

_ID = "toolu_fixture_catalog"
_NAME = "fixture_catalog_tool"
_TEXT = {"type": "text", "text": "Private catalog note."}
_REF = ToolReferenceBlockParam(type="tool_reference", tool_name=_NAME)


def _result(items):
    return {"type": "tool_result", "tool_use_id": _ID, "content": items}


@pytest.mark.parametrize(
    ("beta", "reference", "result"),
    [
        (False, ToolReferenceBlockParam, ToolResultBlockParam),
        (True, BetaToolReferenceBlockParam, BetaToolResultBlockParam),
    ],
    ids=["standard", "beta"],
)
@pytest.mark.parametrize("delivery", ["unary", "stream", "committed-stream"])
@pytest.mark.parametrize("mixed", [False, True], ids=["only", "mixed"])
async def test_sdk_tool_reference_rejected_before_preparation(
    reject_before_io, monkeypatch, caplog, beta, reference, result, delivery, mixed
):
    ref = reference(type="tool_reference", tool_name=_NAME)
    items = [_TEXT, ref] if mixed else [ref]
    # A valid prior tool use and a preceding image that must not be fetched.
    url = "https://fixture.invalid/catalog.png"
    messages = [
        {
            "role": "user",
            "content": [{"type": "image", "source": {"type": "url", "url": url}}],
        },
        {
            "role": "assistant",
            "content": [{"type": "tool_use", "id": _ID, "name": "lookup", "input": {}}],
        },
        {
            "role": "user",
            "content": [result(type="tool_result", tool_use_id=_ID, content=items)],
        },
    ]
    chunks = []
    observer = _ASGIObserver(lambda event: chunks.append(event.get("body", b"")))
    monkeypatch.setattr(compat_claude.logger, "handlers", [caplog.handler])
    caplog.set_level(logging.DEBUG, logger=compat_claude.logger.name)
    if delivery == "committed-stream":
        monkeypatch.setattr(settings, "stream_heartbeat_interval", 0.01)

        async def after_headers(req):
            await observer.heartbeat.wait()
            return await compat_claude.claude_to_gemini_request(req)

        monkeypatch.setattr(routes_compat, "claude_to_gemini_request", after_headers)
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
        (body,) = sse_events(wire)
    else:
        assert isinstance(exc.value, anthropic.BadRequestError)
        assert observer.statuses == [400] and not observer.heartbeat.is_set()
        body = exc.value.response.json()
    assert body["type"] == "error" and body["error"]["type"] == "invalid_request_error"
    assert (
        f"messages[2].content[0].content[{int(mixed)}]: tool_reference"
        in body["error"]["message"]
    )
    for value in (_ID, _NAME, _TEXT["text"], url):
        assert value not in wire and value not in caplog.text


@pytest.mark.parametrize(
    ("other", "field"),
    [
        (
            {"type": "image", "source": {"type": "file", "file_id": "file_fixture"}},
            ".source.file_id",
        ),
        ({"type": "search_result"}, ": search_result"),
    ],
)
@pytest.mark.parametrize("ref_first", [False, True])
async def test_first_unsupported_item_keeps_its_error(other, field, ref_first):
    a, b = (_REF, other) if ref_first else (other, _REF)
    req = ClaudeMessagesRequest.model_validate(
        {
            "model": MODEL,
            "messages": [{"role": "user", "content": [_result([_TEXT, a, b])]}],
        }
    )
    with pytest.raises(ValueError) as exc:
        await compat_claude.claude_to_gemini_request(req)
    expected = ": tool_reference" if ref_first else field
    assert str(exc.value).startswith("messages[0].content[0].content[1]" + expected)


@pytest.mark.parametrize("role", ["user", "assistant", "other"])
async def test_lookalikes_and_unusable_names_stay_out_of_scope(role):
    items = [
        _result([_REF]),
        {**_TEXT, "metadata": _REF},
        {"type": "tool_reference"},
        *({**_REF, "tool_name": name} for name in (None, "", " \t", 7)),
    ]
    if role != "user":
        items.append(_REF)
    req = ClaudeMessagesRequest.model_validate(
        {
            "model": MODEL,
            "system": [_result([_REF])],
            "messages": [{"role": role, "content": [_REF, _result(items)]}],
        }
    )
    converted, _ = await compat_claude.claude_to_gemini_request(req)
    (part,) = converted.contents[0].parts
    assert part.functionResponse is not None
    assert part.functionResponse.response == {"result": _TEXT["text"]}


async def test_ordinary_result_and_opaque_arguments_replay_exactly(route):
    calls = _serialized_contents(route)
    args = {"example": _result([_REF])}
    call = AistudioPart(
        function_call=("lookup", args, _ID), thought_signature=signature("owner")
    )
    route.wire.reply(call)
    params = {"model": MODEL, "max_tokens": 32, "messages": [PROMPT]}
    async with anthropic.AsyncAnthropic(
        base_url="http://fixture.invalid", **_client_options(route)
    ) as sdk:
        prior = await _claude_sdk_turn(sdk, params, False)
        route.wire.reply(AistudioPart(text="Done."))
        reply = await _claude_sdk_turn(
            sdk,
            {
                **params,
                "messages": [
                    PROMPT,
                    prior.to_param(),
                    {"role": "user", "content": [_result([_TEXT])]},
                ],
            },
            False,
        )
    assert reply.content[0].text == "Done."
    first, continued = calls
    result = AistudioPart(function_response=("lookup", {"result": _TEXT["text"]}, _ID))
    assert continued == [
        *first,
        [[call.to_wire()], "model"],
        [[result.to_wire()], "user"],
    ]
