"""Provider-owned ToolCall/ToolResponse history must not become a partial prompt."""

from unittest.mock import AsyncMock

import httpx
import pytest
from fastapi import HTTPException
from fastapi.exceptions import RequestValidationError
from fastapi.testclient import TestClient
from google import genai
from google.genai import errors, types
from test_compat_media_routes import _serialized_contents
from test_r17_native_tool_media import _sdk
from test_r21_native_part_media_metadata import (
    reject_before_provider as reject_before_provider,
)
from test_signed_part_roundtrip import MODEL, route as route, signature
from test_unsigned_tool_history import SENTINEL

from aistudio_api.api import routes_gemini
from aistudio_api.api.app import http_exception_handler, validation_exception_handler
from aistudio_api.api.dependencies import get_client
from aistudio_api.infrastructure.gateway.wire_types import AistudioPart

_PATH = f"/v1beta/models/{MODEL}:"
_METHODS = ("generateContent", "streamGenerateContent", "countTokens")
_ID = "private-server-record-id"
_SIG = signature("private server record")
_MESSAGE = ": server-side tool history is not supported"


def _sdk_history(call):
    # Both members occur on model history, unlike client-executed functions.
    record = (
        types.Part(
            tool_call=types.ToolCall(
                id=_ID,
                tool_type=types.ToolType.GOOGLE_SEARCH_WEB,
                args={"query": "private search"},
            ),
            thought_signature=b"private opaque marker",
        )
        if call
        else types.Part(
            tool_response=types.ToolResponse(
                id=_ID,
                tool_type=types.ToolType.GOOGLE_SEARCH_WEB,
                response={"result": "private observation"},
            ),
            thought_signature=b"private opaque marker",
        )
    )
    return [
        types.UserContent(parts=[types.Part(text="Private prompt.")]),
        types.ModelContent(parts=[types.Part(text="Before."), record]),
        types.UserContent(parts=[types.Part(text="Continue.")]),
    ]


@pytest.mark.parametrize("method", _METHODS)
@pytest.mark.parametrize("call", [True, False], ids=["call", "response"])
async def test_stock_sdk_refuses_server_tool_history_before_provider(
    route, reject_before_provider, monkeypatch, method, call
):
    keepalive = AsyncMock(side_effect=AssertionError("keepalive must not start"))
    monkeypatch.setattr(routes_gemini, "keepalive_response", keepalive)
    contents = _sdk_history(call)
    async with _sdk(route) as sdk:
        with pytest.raises(errors.ClientError) as exc:
            if method == "countTokens":
                await sdk.models.count_tokens(model=MODEL, contents=contents)
            elif method == "streamGenerateContent":
                async for _ in await sdk.models.generate_content_stream(
                    model=MODEL, contents=contents
                ):
                    pytest.fail("unsupported history produced a stream")
            else:
                await sdk.models.generate_content(model=MODEL, contents=contents)
    field = "toolCall" if call else "toolResponse"
    assert (exc.value.code, exc.value.status, exc.value.message) == (
        400,
        "INVALID_ARGUMENT",
        "contents[1].parts[1]." + field + _MESSAGE,
    )
    keepalive.assert_not_awaited()


def test_sync_sdk_reads_a_real_early_http_error(route, reject_before_provider):
    # Starlette's TestClient and the SDK may use different httpx versions.
    with TestClient(route.app) as asgi:

        def dispatch(request: httpx.Request):
            response = asgi.post(
                str(request.url), content=request.read(), headers=dict(request.headers)
            )
            assert response.status_code == 400
            return httpx.Response(
                response.status_code,
                headers=dict(response.headers),
                content=response.content,
            )

        with (
            genai.Client(
                api_key="fixture",
                http_options=types.HttpOptions(
                    base_url="http://fixture.invalid",
                    api_version="v1beta",
                    client_args={"transport": httpx.MockTransport(dispatch)},
                ),
            ) as sdk,
            pytest.raises(errors.ClientError) as exc,
        ):
            list(
                sdk.models.generate_content_stream(
                    model=MODEL, contents=_sdk_history(False)
                )
            )
    assert (exc.value.code, exc.value.status, exc.value.message) == (
        400,
        "INVALID_ARGUMENT",
        "contents[1].parts[1].toolResponse" + _MESSAGE,
    )


def _turn(*parts):
    return {"parts": list(parts)}


@pytest.mark.parametrize(
    ("method", "wrapper", "key", "value"),
    [
        ("generateContent", "", "tool_call", {"toolType": "URL_CONTEXT"}),
        ("streamGenerateContent", "", "toolResponse", {"tool_type": "FILE_SEARCH"}),
        ("countTokens", "", "tool_response", {"response": {}}),
        ("countTokens", "generateContentRequest", "toolCall", {"args": {}}),
        ("countTokens", "generate_content_request", "tool_call", {"id": _ID}),
    ],
)
async def test_first_selected_part_and_input_spelling(
    route, reject_before_provider, method, wrapper, key, value
):
    part = {key: value, "text": "Private caption.", "thoughtSignature": _SIG}
    contents = [
        _turn({"toolCall": {}}, {"text": "Private prompt."}),
        _turn({"text": "Before."}),
        _turn({"text": "Before."}, part, {"toolCall": {"id": _ID}}),
        _turn({"toolResponse": {"id": _ID}}),
    ]
    generation = {"contents": contents}
    body = {"contents": [], wrapper: generation} if wrapper else generation
    response = await route.raw.post(_PATH + method, json=body)
    assert response.status_code == 400
    path = (wrapper + "." if wrapper else "") + "contents[2].parts[1]." + key
    assert response.json() == {
        "error": {"code": 400, "status": "INVALID_ARGUMENT", "message": path + _MESSAGE}
    }


@pytest.mark.parametrize("method", _METHODS)
@pytest.mark.parametrize("owner", [signature("client function owner"), SENTINEL])
async def test_placeholders_and_reserved_names_in_client_data_keep_exact_wire(
    route, monkeypatch, method, owner
):
    # Only a directly selected, meaningful, correctly shaped server record is
    # new. In particular malformed or unknown inner members are not features.
    extras = [
        {"toolCall": None, "tool_call": {"id": _ID}},
        {"toolCall": {}},
        {"toolCall": "wrong", "toolResponse": [{"id": _ID}]},
        {"tool_call": {"id": "  ", "tool_type": None, "args": None}},
        {"toolCall": {"toolType": "TOOL_TYPE_UNSPECIFIED"}},
        {"toolCall": {"toolType": None, "tool_type": "URL_CONTEXT"}},
        {"toolCall": {"other": {"args": {}}}},
        {"tool_response": {"tool_type": [], "response": {}}},
        {"toolResponse": {"response": 0, "id": _ID}},
        {"tool_call": {"args": {}, "id": False}},
        {"toolCall": {"id": _ID, "extension": True}},
        {"toolResponse": {"args": {}}},
        {"toolCallExtension": {"args": {}}},
    ]
    literal = {"toolCall": {"id": _ID}, "tool_response": {"response": {}}}
    function = {"name": "swatch", "id": "client-id"}
    contents = [
        _turn(*({"text": str(i), **extra} for i, extra in enumerate(extras))),
        {
            "role": "model",
            "parts": [
                {
                    "functionCall": {**function, "args": literal},
                    "thoughtSignature": owner,
                }
            ],
        },
        _turn({"functionResponse": {**function, "response": literal}}),
    ]
    expected = [
        [[AistudioPart(text=str(i)).to_wire() for i in range(len(extras))], "user"],
        [
            [
                AistudioPart(
                    function_call=("swatch", literal, "client-id"),
                    thought_signature=owner,
                ).to_wire()
            ],
            "model",
        ],
        [
            [
                AistudioPart(
                    function_response=("swatch", literal, "client-id")
                ).to_wire()
            ],
            "user",
        ],
    ]
    prepared = _serialized_contents(route)
    count = AsyncMock(return_value=17)
    monkeypatch.setattr(
        route.app.dependency_overrides[get_client](), "count_tokens", count
    )
    route.wire.reply(AistudioPart(text="OK"))
    response = await route.raw.post(_PATH + method, json={"contents": contents})
    assert response.status_code == 200, response.text
    if method == "countTokens":
        assert response.json() == {"totalTokens": 17}
        assert count.await_args and not prepared
        assert [c.to_wire() for c in count.await_args.kwargs["contents"]] == expected
    else:
        assert "OK" in response.text and prepared == [expected]
        count.assert_not_awaited()


@pytest.mark.parametrize(
    "wrapper", ["generateContentRequest", "generate_content_request"]
)
async def test_count_ignores_shadowed_contents_but_not_an_active_record(
    route, monkeypatch, wrapper
):
    route.app.add_exception_handler(HTTPException, http_exception_handler)
    count = AsyncMock(return_value=17)
    monkeypatch.setattr(
        route.app.dependency_overrides[get_client](), "count_tokens", count
    )
    shadows = [_turn({"text": "Private."}, {"toolCall": {"id": _ID}})]
    selected = [_turn({"text": "Selected."})]
    generation = {"contents": shadows}
    for body in (
        {"contents": selected, wrapper: generation},
        {
            "generateContentRequest": {"contents": selected},
            "generate_content_request": generation,
        },
    ):
        response = await route.raw.post(_PATH + "countTokens", json=body)
        assert response.json() == {"totalTokens": 17}
        assert count.await_args
        assert [c.to_wire() for c in count.await_args.kwargs["contents"]] == [
            [[AistudioPart(text="Selected.").to_wire()], "user"]
        ]
    response = await route.raw.post(_PATH + "countTokens", json={wrapper: generation})
    assert response.status_code == 400
    assert (
        response.json()["error"]["message"]
        == f"{wrapper}.contents[0].parts[1].toolCall" + _MESSAGE
    )
    assert count.await_count == 2


@pytest.mark.parametrize("method", _METHODS)
async def test_existing_media_schema_cache_and_candidate_errors_win(
    route, reject_before_provider, method
):
    route.app.add_exception_handler(
        RequestValidationError, validation_exception_handler
    )
    contents = [_turn({"toolCall": {"id": _ID}})]
    cases = [
        (
            {"contents": [*contents, _turn({"video_metadata": {"fps": 3}})]},
            "video_metadata.fps",
        ),
        (
            {"systemInstruction": _turn({"videoMetadata": {"fps": 12}})},
            "videoMetadata.fps",
        ),
        ({"generationConfig": {"topK": []}}, "topK"),
        ({"cached_content": "cachedContents/private"}, "cached_content"),
    ]
    if method != "countTokens":
        cases.extend(
            [
                (
                    {"generationConfig": {"responseJsonSchema": False}},
                    "responseJsonSchema",
                ),
                ({"generationConfig": {"candidateCount": 2}}, "candidateCount"),
            ]
        )
    for fields, expected in cases:
        gen = {"contents": contents, **fields}
        body = {"generateContentRequest": gen} if method == "countTokens" else gen
        response = await route.raw.post(_PATH + method, json=body)
        assert response.status_code == 400
        message = response.json()["error"]["message"]
        assert expected in message and _MESSAGE not in message and _ID not in message
