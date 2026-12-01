"""Do not turn an ordinary client tool's URL image into an empty or text-only result."""

import asyncio
import json
from unittest.mock import AsyncMock

import anthropic
import pytest
from anthropic.types import ImageBlockParam, ToolResultBlockParam, URLImageSourceParam
from anthropic.types.beta import (
    BetaImageBlockParam,
    BetaToolResultBlockParam,
    BetaURLImageSourceParam,
)
from test_compat_media_routes import _PNG, _client_options, _serialized_contents
from test_ordered_tool_routes import sse_events, wire_source as wire_source
from test_r8_claude_estimator_scope import ascii_count
from test_r16_claude_tool_pdfs import _PDF, _pdf_block
from test_r21_chat_file_ref import (
    no_external_client as no_external_client,
    reject_before_io as reject_before_io,
)
from test_r23_claude_opaque_history import _MEDIA, _RED, _client
from test_r24_claude_file_source import _call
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
from aistudio_api.application import compat_claude, compat_shared
from aistudio_api.config import settings
from aistudio_api.infrastructure.gateway.wire_types import AistudioPart

_URL = "https://exhibit.invalid/blue.png"
_TEXT = {"type": "text", "text": "Blue swatch."}
_IMAGE = ImageBlockParam(type="image", source=URLImageSourceParam(type="url", url=_URL))
_BETA_IMAGE = BetaImageBlockParam(
    type="image", source=BetaURLImageSourceParam(type="url", url=_URL)
)


def _result(items):
    return {"type": "tool_result", "tool_use_id": "B", "content": items}


def _history(beta, *, mixed):
    result = BetaToolResultBlockParam if beta else ToolResultBlockParam
    image = _BETA_IMAGE if beta else _IMAGE
    results = [
        result(
            type="tool_result",
            tool_use_id="B",
            content=[_TEXT, image] if mixed else [image],
        )
    ]
    if mixed:
        results.insert(0, result(type="tool_result", tool_use_id="A", content="A"))
    return [
        {"role": "user", "content": _MEDIA if mixed else "Compare the cards."},
        {
            "role": "assistant",
            "content": [_call(key) for key in ("AB" if mixed else "B")],
        },
        {"role": "user", "content": results},
    ]


@pytest.mark.parametrize("beta", [False, True], ids=["stable", "beta"])
@pytest.mark.parametrize("delivery", ["unary", "early-stream", "committed-stream"])
@pytest.mark.parametrize("mixed", [False, True], ids=["only-image", "text-and-image"])
async def test_stock_result_image_fails_before_media_or_prepare(
    reject_before_io, monkeypatch, beta, delivery, mixed
):
    chunks = []
    observer = _ASGIObserver(lambda event: chunks.append(event.get("body", b"")))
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
                {
                    "model": MODEL,
                    "max_tokens": 32,
                    "messages": _history(beta, mixed=mixed),
                },
                delivery != "unary",
            )
    body = b"".join(chunks).decode()
    if delivery == "committed-stream":
        assert observer.statuses == [200] and observer.heartbeat.is_set()
        assert [line for line in body.splitlines() if line.startswith("event:")] == [
            "event: error"
        ]
        (error,) = sse_events(body)
    else:
        assert isinstance(exc.value, anthropic.BadRequestError)
        assert observer.statuses == [400] and not observer.heartbeat.is_set()
        error = json.loads(body)
    assert (
        error["type"] == "error" and error["error"]["type"] == "invalid_request_error"
    )
    message = error["error"]["message"]
    index = int(mixed)
    assert message.startswith(
        f"messages[2].content[{index}].content[{index}].source.url:"
    )
    assert "inline" in message and "base64" in message and message in str(exc.value)
    assert all(
        value not in body
        for value in ("exhibit.invalid", "blue.png", _TEXT["text"], _PNG["A"])
    )


async def test_first_url_field_is_deferred_until_all_older_checks_pass():
    http_image = {
        "type": "image",
        "source": {"type": "url", "url": "http://exhibit.invalid/a"},
    }
    first = {"role": " UsEr ", "content": [_TEXT, _result([_TEXT, http_image, _IMAGE])]}
    other = {"role": "user", "content": [_result([_IMAGE])]}
    file = {"type": "image", "source": {"type": "file", "file_id": "file_fixture"}}
    decl = {"name": "read_card", "input_schema": {"type": "object"}}
    for messages, tools, path in [
        ([first, other], [], "messages[0].content[1].content[1].source.url:"),
        (
            [{**other, "content": [_result([_IMAGE, file])]}],
            [],
            "messages[0].content[0].content[1].source.file_id",
        ),
        (
            [first, {"role": "system", "content": "Color."}],
            [],
            "messages[0].content[1].content[1].source.url:",
        ),
        (
            [first, {"role": "assistant", "content": [_RED]}],
            [],
            "messages[1].content[0].redacted_thinking.data",
        ),
        ([first], [{**decl, "strict": True}], "tools[0].strict:"),
        ([first], [{**decl, "defer_loading": True}], "tools[0].defer_loading:"),
        (
            [first],
            [{**decl, "allowed_callers": ["code_execution_20250825"]}],
            "tools[0].allowed_callers:",
        ),
    ]:
        req = ClaudeMessagesRequest.model_validate(
            {"model": MODEL, "messages": messages, "tools": tools}
        )
        with pytest.raises(ValueError) as exc:
            await compat_claude.claude_to_gemini_request(req)
        assert str(exc.value).startswith(path)


async def test_signed_inline_results_direct_images_and_opaque_values_keep_wire(
    route, monkeypatch
):
    capture = _serialized_contents(route)
    png = AistudioPart(inline_data=("image/png", _PNG["A"]))
    direct_png = AistudioPart(inline_data=("image/png", _PNG["B"]))
    fetch = AsyncMock(return_value=("image/png", _PNG["B"]))
    monkeypatch.setattr(compat_shared, "_fetch_remote_media", fetch)
    owner = AistudioPart(
        function_call=("read_card", {"example": _result([_IMAGE])}, "B"),
        thought_signature=signature("card B"),
    )
    route.wire.reply(owner)
    params = {"model": MODEL, "max_tokens": 32, "messages": [PROMPT]}
    async with anthropic.AsyncAnthropic(
        base_url="http://fixture.invalid", **_client_options(route)
    ) as sdk:
        previous = await _claude_sdk_turn(sdk, params, True)
        ignored = [
            {
                "type": "document",
                "source": {"type": "url", "url": "https://exhibit.invalid/page.pdf"},
            },
            {"type": "document", "source": {"type": "content", "content": [_IMAGE]}},
            _result([_IMAGE]),
            {"type": "image", "source": {}},
            {"type": "image", "source": {"type": "url"}},
            *(
                {"type": "image", "source": {"type": "url", "url": url}}
                for url in (
                    None,
                    "",
                    " \t",
                    12,
                    "card.png",
                    "https://",
                    "https:///card.png",
                    "https://exhibit.invalid:wrong/card.png",
                    "https://exhibit.invalid/blue card.png",
                    "ftp://exhibit.invalid/card.png",
                    "data:image/png;base64," + _PNG["A"],
                )
            ),
        ]
        inline = {
            "type": "image",
            "source": {
                "type": "base64",
                "media_type": "image/png",
                "data": _PNG["A"],
                "url": _URL,
            },
        }
        items = [{**_TEXT, "metadata": _IMAGE}, *ignored, inline, _pdf_block("A")]
        result = {**_result(items), "is_error": True}
        hosted = {"type": "mcp_tool_result", "content": [_IMAGE], "tool_use_id": "M"}
        history = [
            PROMPT,
            previous.to_param(),
            {"role": "user", "content": [result, hosted, _IMAGE]},
        ]
        route.wire.reply(AistudioPart(text="Noted."))
        reply = await _claude_sdk_turn(sdk, {**params, "messages": history}, False)
    fetch.assert_awaited_once_with(_URL)
    assert reply.content[0].text == "Noted."
    receipt = AistudioPart(
        function_response=(
            "read_card",
            {"result": _TEXT["text"], "is_error": True},
            "B",
        )
    )
    pdf = AistudioPart(inline_data=("application/pdf", _PDF["A"]))
    assert capture[1] == [
        *capture[0],
        [[owner.to_wire()], "model"],
        [[part.to_wire() for part in (receipt, png, pdf, direct_png)], "user"],
    ]


@pytest.mark.parametrize("role", ["assistant", "other"])
async def test_non_user_results_remain_outside_policy(role):
    req = ClaudeMessagesRequest.model_validate(
        {
            "model": MODEL,
            "system": [_result([_IMAGE])],
            "messages": [{"role": role, "content": [_result([_TEXT, _IMAGE])]}],
        }
    )
    converted, _ = await compat_claude.claude_to_gemini_request(req)
    (part,) = converted.contents[0].parts
    assert part.functionResponse is not None
    assert part.functionResponse.response == {"result": _TEXT["text"]}


@pytest.mark.parametrize(
    "beta,messages",
    [(beta, _history(beta, mixed=False)) for beta in (False, True)],
    ids=["stable", "beta"],
)
async def test_count_tokens_still_estimates_the_url_without_generation(
    reject_before_io, monkeypatch, beta, messages
):
    convert = AsyncMock(side_effect=AssertionError("unexpected generation conversion"))
    monkeypatch.setattr(routes_compat, "claude_to_gemini_request", convert)
    async with _client(_ASGIObserver()) as sdk:
        count = await (sdk.beta if beta else sdk).messages.count_tokens(
            model=MODEL, messages=messages
        )
    assert count.input_tokens == ascii_count(
        {"system": None, "tools": None, "messages": messages}
    )
    convert.assert_not_awaited()
