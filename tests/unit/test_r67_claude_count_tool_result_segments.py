"""Count long ordinary tool results without widening a whole Unicode history."""

import json

import anthropic
import pytest
from anthropic.types import MessageParam, ToolResultBlockParam
from test_compat_media_routes import _client_options, _serialized_contents
from test_r53_claude_count_segment_serialization import (
    _check,
    _stock_dump,
    _stock_response,
    client as client,
    dump_sizes as dump_sizes,
)
from test_signed_part_roundtrip import (
    MODEL,
    _claude_sdk_turn,
    route as route,
    signature,
)

from aistudio_api.api import routes_compat
from aistudio_api.api.schemas_compat import ClaudeMessage, ClaudeMessagesRequest
from aistudio_api.infrastructure.gateway.wire_types import AistudioPart

_TURN = 8_192


def _user(content):
    return {"role": "user", "content": content}


def _block(text, **extra):
    return {"type": "tool_result", "tool_use_id": "A", "content": text, **extra}


def _result(text):
    return _user([_block(text)])


def _unicode(size):
    return "x" * (size - 1) + "🧭"


async def test_stock_sdk_count_and_signed_tool_continuation(route, dump_sizes):
    calls = _serialized_contents(route)
    messages: list[MessageParam] = [{"role": "user", "content": "List the items."}]
    native = [[[AistudioPart(text="List the items.").to_wire()], "user"]]
    count_bodies = []

    async def observe(request):
        if request.url.path == "/v1/messages/count_tokens":
            count_bodies.append(json.loads(await request.aread()))

    options = _client_options(route)
    options["http_client"].event_hooks["request"].append(observe)
    async with anthropic.AsyncAnthropic(
        base_url="http://fixture.invalid", **options
    ) as sdk:
        for i, key in enumerate(("A", "B", "C", "D")):
            call = AistudioPart(
                function_call=("list_items", {"section": key}, key),
                thought_signature=signature(key),
            )
            route.wire.reply(call)
            turn = await _claude_sdk_turn(
                sdk, {"model": MODEL, "max_tokens": 128, "messages": messages}, i % 2
            )
            assert [b.id for b in turn.content if b.type == "tool_use"] == [key]
            text = "item 1.\n" * 6_144 + ('藍"🧭' if i == 1 else "")
            result = ToolResultBlockParam(
                type="tool_result", tool_use_id=key, content=text
            )
            messages.append(turn.to_param())
            messages.append({"role": "user", "content": [result]})
            receipt = AistudioPart(
                function_response=("list_items", {"result": text}, key)
            )
            native.extend([[[call.to_wire()], "model"], [[receipt.to_wire()], "user"]])

        counted = await sdk.messages.count_tokens(model=MODEL, messages=messages)
        (body,) = count_bodies
        history = [
            {"role": m["role"], "content": m["content"]} for m in body["messages"]
        ]
        projected = {"system": None, "tools": None, "messages": history}
        assert (
            counted.input_tokens
            == json.loads(_stock_response(_stock_dump(projected)))["input_tokens"]
        )
        assert dump_sizes == [len(_stock_dump(v)) for v in (None, None, *history)]
        assert max(dump_sizes) < len(_stock_dump(projected)) // 3
        assert len(calls) == 4  # The count never dispatched to the fixture gateway.
        route.wire.reply(AistudioPart(text="Finished."))
        await sdk.messages.create(model=MODEL, max_tokens=128, messages=messages)
    assert calls[-1] == native


@pytest.mark.parametrize(
    ("messages", "split"),
    [
        ([_result(_unicode(_TURN)), _result("x" * (3 * _TURN))], True),
        ([_result(_unicode(_TURN - 1)), _result("x" * (3 * _TURN + 1))], False),
        ([_result(_unicode(_TURN)), _result("x" * (3 * _TURN - 1))], False),
        ([_result(_unicode(4 * _TURN))], False),
        (
            [_result(_unicode(2 * _TURN)), _user("x" * (3 * _TURN)), *[_user("s")] * 3],
            True,
        ),
        (
            [
                _result(_unicode(2 * _TURN)),
                _user("x" * (3 * _TURN - 1)),
                *[_user("s")] * 3,
            ],
            False,
        ),
        ([_result("a" * (2 * _TURN)), _result("b" * (2 * _TURN))], False),
        ([_user(_unicode(2 * _TURN)), _result("b" * (2 * _TURN))], False),
        (
            [_user("a" * (2 * _TURN)), _user("b" * (2 * _TURN)), _result("c" * _TURN)],
            True,
        ),
    ],
    ids=[
        "inclusive",
        "short-result",
        "short-total",
        "singleton",
        "dominant",
        "not-dominant",
        "all-ascii",
        "unicode-only-in-plain",
        "old-plain-gate",
    ],
)
async def test_count_split_boundaries(client, dump_sizes, messages, split):
    fields = {"messages": messages}
    await _check(
        client,
        fields,
        {"system": None, "tools": None, **fields},
        dump_sizes,
        split=split,
    )


_TEXT = _unicode(2 * _TURN)


@pytest.mark.parametrize(
    "outside",
    [
        {"role": "assistant", "content": [_block(_TEXT)]},
        {"role": " user ", "content": [_block(_TEXT)]},
        _user([_block(_TEXT), {"type": "text", "text": "tail"}]),
        _user([_block(_TEXT, is_error=False)]),
        _user([_block("short 🧭")]),
        _user([_block("a" * (2 * _TURN), tool_use_id="船")]),
        _user([_block(_TEXT, tool_use_id=" \t\u3000")]),
        _user([_block(_TEXT, tool_use_id=1)]),
        _user([{"type": "tool_result", "content": _TEXT}]),
        _user([_block([{"type": "text", "text": _TEXT}])]),
        _user([{"type": "text", "text": _TEXT}]),
    ],
    ids=[
        "assistant",
        "padded-role",
        "siblings",
        "metadata",
        "short-unicode",
        "unicode-only-in-id",
        "blank-id",
        "number-id",
        "missing-id",
        "block-content",
        "unrelated-text",
    ],
)
async def test_ineligible_shape_does_not_activate_unicode_gate(
    client, dump_sizes, outside
):
    # Two eligible ASCII results already clear both thresholds. Unicode in an
    # unrelated field or a short/malformed result must not activate the split.
    fields = {
        "messages": [_result("a" * (2 * _TURN)), outside, _result("b" * (2 * _TURN))]
    }
    await _check(
        client,
        fields,
        {"system": None, "tools": None, **fields},
        dump_sizes,
        split=False,
    )


def test_direct_call_requires_builtin_result_fields(dump_sizes):
    class String(str):
        pass

    class Block(dict):
        pass

    mate = _result("a" * (2 * _TURN))
    for candidate in (
        Block(_block(_TEXT)),
        _block(String(_TEXT)),
        _block(_TEXT, tool_use_id=String("A")),
    ):
        messages = [mate, _user([candidate]), mate]
        req = ClaudeMessagesRequest.model_construct(
            model=MODEL, messages=[ClaudeMessage.model_construct(**m) for m in messages]
        )
        whole = _stock_dump({"system": None, "tools": None, "messages": messages})
        assert (
            routes_compat._estimate_claude_input(req)
            == json.loads(_stock_response(whole))["input_tokens"]
        )
        assert dump_sizes == [len(whole)]
        dump_sizes.clear()


async def test_split_keeps_existing_media_projection_and_schema(client, dump_sizes):
    data = "QUJD" * 128
    fixed = {
        "system": "Keep order. 船",
        "tools": [{"name": "list_items", "input_schema": {"default": data}}],
    }

    def history(encoded):
        image = {"type": "image", "source": {"type": "base64", "data": encoded}}
        return [
            _result(_TEXT),
            _result("a" * (2 * _TURN)),
            _user([image, _block([image])]),
        ]

    projected = {**fixed, "messages": history(f"<base64 media: {len(data)} chars>")}
    await _check(
        client, {**fixed, "messages": history(data)}, projected, dump_sizes, split=True
    )


async def test_late_error_discards_earlier_result_counts(dump_sizes):
    req = ClaudeMessagesRequest.model_validate(
        {
            "model": MODEL,
            "messages": [
                _result(_TEXT),
                _result("a" * (2 * _TURN)),
                _user([{"late": {("tuple",): 1}}]),
            ],
        }
    )
    response = await routes_compat.claude_count_tokens(req)
    assert len(dump_sizes) == 4  # system, tools, two successful turns, then TypeError.
    assert response.body == _stock_response(str(req.messages))
