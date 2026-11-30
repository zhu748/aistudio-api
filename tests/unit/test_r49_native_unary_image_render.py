"""Large native image JSON stays a single stock-compatible UTF-8 response."""

from __future__ import annotations

import asyncio
import base64
import json

import httpx
import pytest
import test_ordered_tool_routes as wire
from starlette.responses import JSONResponse
from test_r46_native_terminal_delivery import _swatch

from aistudio_api.api.response_models import GeminiGenerateContentResponse
from aistudio_api.api.routes_gemini import _native_unary_json
from aistudio_api.config import settings
from aistudio_api.infrastructure.gateway.wire_types import AistudioPart

wire_source = wire.wire_source
_CAPTION = '  雨后🎨 "blue"/\\sky\r\n\t\x00\x1f\u2028\u2029  '
_SIG = "Y2FwdGlvbg=="


def _payload(parts):
    return {
        "candidates": [
            {
                "content": {"role": "model", "parts": parts},
                "finishReason": "STOP",
                "index": 0,
            }
        ],
        "usageMetadata": {
            "promptTokenCount": 8,
            "candidatesTokenCount": 3,
            "thoughtsTokenCount": 0,
            "totalTokenCount": 11,
        },
        "modelVersion": f"models/{wire.MODEL}",
        "responseId": "swatch-id",
    }


def _image(height: int) -> tuple[AistudioPart, dict[str, object]]:
    data = base64.b64encode(_swatch(height)).decode("ascii")
    return (
        AistudioPart(inline_data=("image/png", data), thought_signature="aW1hZ2U="),
        {
            "inlineData": {"mimeType": "image/png", "data": data},
            "thoughtSignature": "aW1hZ2U=",
        },
    )


async def _check_route(
    monkeypatch, wire_source, pairs, *, stock, escaped=False, delayed=False
):
    # Real gateway parser/service/native route; only the wire peer is local.
    envelope = [
        *wire.chunk([p.to_wire() for p, _ in pairs], 1),
        None,
        [8, 3, 11],
        None,
        None,
        None,
        None,
        "swatch-id",
    ]
    wire_source.raw = json.dumps([[envelope]], ensure_ascii=escaped).encode()
    canonical = JSONResponse(_payload([p for _, p in pairs])).body
    ordinary = 0
    render = JSONResponse.render

    def count_render(self, content):
        nonlocal ordinary
        ordinary += 1
        return render(self, content)

    monkeypatch.setattr(JSONResponse, "render", count_render)
    monkeypatch.setattr(settings, "request_history", False)
    monkeypatch.setattr(settings, "nonstream_keepalive", delayed)
    monkeypatch.setattr(settings, "stream_heartbeat_interval", 0.01)
    release = asyncio.Event()
    if delayed:
        upstream = wire_source.send_request

        async def wait_for_heartbeat(**kwargs):
            await release.wait()
            return await upstream(**kwargs)

        monkeypatch.setattr(wire_source, "send_request", wait_for_heartbeat)

    writes = []

    async def capture(scope, receive, send):
        async def accept(message):
            await send(message)
            if message["type"] == "http.response.body":
                body = message.get("body", b"")
                writes.append((body, message.get("more_body", False)))
                if body == b" \n":
                    release.set()

        await wire.app(scope, receive, accept)

    path, request = wire.input_request("native", False)
    async with (
        httpx.AsyncClient(
            base_url="http://fixture.invalid", transport=httpx.ASGITransport(capture)
        ) as http,
        asyncio.timeout(5),
    ):
        response = await http.post(
            path, json=request, headers={"X-Anti-Truncation": "0"}
        )
    assert response.status_code == 200
    assert response.headers["content-type"] == "application/json"
    assert ordinary == int(stock)
    if delayed:
        assert release.is_set() and "content-length" not in response.headers
        assert all(write == (b" \n", True) for write in writes[:-2])
        assert writes[-2:] == [(canonical, True), (b"", False)]
    else:
        assert response.headers["content-length"] == str(len(canonical))
        # The application middleware can add a separate empty ASGI terminator.
        assert [body for body, _ in writes if body] == [canonical]
    assert response.content == b"".join(body for body, _ in writes)


@pytest.mark.parametrize(
    "escaped", [False, True], ids=["literal-utf8", "unicode-escapes"]
)
@pytest.mark.parametrize(
    "delayed", [False, True], ids=["ordinary-http", "json-keepalive"]
)
async def test_large_signed_png_and_unicode_match_stock_bytes(
    monkeypatch, wire_source, escaped, delayed
):
    pairs = [
        (
            AistudioPart(text="", thought=True, thought_signature="ZW1wdHk="),
            {"text": "", "thought": True, "thoughtSignature": "ZW1wdHk="},
        ),
        _image(64),
        (
            AistudioPart(text=_CAPTION, thought_signature=_SIG),
            {"text": _CAPTION, "thoughtSignature": _SIG},
        ),
    ]
    await _check_route(
        monkeypatch, wire_source, pairs, stock=False, escaped=escaped, delayed=delayed
    )


@pytest.mark.parametrize(
    "case", ["no-image", "small", "ascii", "nested-call", "many-parts"]
)
async def test_other_native_responses_still_use_stock_render(
    monkeypatch, wire_source, case
):
    caption = "ASCII caption." if case == "ascii" else _CAPTION
    pairs: list[tuple[AistudioPart, dict[str, object]]] = [
        (AistudioPart(text=caption), {"text": caption})
    ]
    if case != "no-image":
        pairs.append(_image(1 if case == "small" else 64))
    if case == "nested-call":
        args = {"levels": [[{"label": "雨", "flags": [True, None]}]]}
        pairs.append(
            (
                AistudioPart(function_call=("palette", args, "A")),
                {"functionCall": {"name": "palette", "args": args, "id": "A"}},
            )
        )
    if case == "many-parts":
        pairs.extend((AistudioPart(text=str(i)), {"text": str(i)}) for i in range(31))
    await _check_route(monkeypatch, wire_source, pairs, stock=True)


def test_invalid_unicode_keeps_the_stock_whole_body_error_position():
    _, image = _image(64)
    payload = _payload([image, {"text": "bad \ud800 caption"}])
    response = GeminiGenerateContentResponse.model_validate(payload)
    with pytest.raises(UnicodeEncodeError) as stock:
        JSONResponse(payload)
    with pytest.raises(UnicodeEncodeError) as actual:
        _native_unary_json(response)
    assert actual.value.start > 256 * 1024
    assert actual.value.args == stock.value.args
