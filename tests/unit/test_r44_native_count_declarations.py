"""REST CountTokens must not report a contents-only count for named tool schemas."""

import json
from unittest.mock import AsyncMock

import httpx
import pytest
from test_r41_native_count_failure_mapping import wire as wire
from test_signed_part_roundtrip import MODEL, route as route

from aistudio_api.api import dependencies
from aistudio_api.api.app import app
from aistudio_api.api.dependencies import get_client
from aistudio_api.application import api_service_gemini as service
from aistudio_api.infrastructure.gateway.session import COUNT_TOKENS_URL
from aistudio_api.infrastructure.gateway.wire_types import AistudioPart

_PATH = f"/v1beta/models/{MODEL}:countTokens"
_FIELD = "generateContentRequest.tools.functionDeclarations"
_DECL = {
    "name": "private_lookup",
    "description": "private_description",
    "parameters": {"type": "OBJECT", "properties": {"private_key": {"type": "STRING"}}},
}
_TOOLS = [{"functionDeclarations": [_DECL]}]


def _contents(text):
    return [{"parts": [{"text": text}]}]


@pytest.fixture
async def count_route(wire, monkeypatch):
    send, _ = wire
    send.return_value = (200, b"[19,[]]")
    account = AsyncMock()
    monkeypatch.setattr(service, "ensure_active_account", account)
    monkeypatch.setattr(
        dependencies, "_all_configured_api_keys", lambda: frozenset({"fixture"})
    )
    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app),
        base_url="http://fixture.invalid",
        headers={"x-goog-api-key": "fixture"},
    ) as raw:
        yield raw, account, send


@pytest.mark.parametrize(
    ("wrapper", "key", "declarations", "top"),
    [
        ("generateContentRequest", "functionDeclarations", [{"name": ""}, _DECL], {}),
        ("generate_content_request", "function_declarations", [_DECL], {}),
        ("generateContentRequest", "functionDeclaration", {"function": _DECL}, {}),
        (
            "generate_content_request",
            "function_declaration",
            _DECL,
            {"contents": _contents("Outer.")},
        ),
    ],
)
async def test_named_wrapped_declaration_rejected_before_account_and_rpc(
    count_route, wrapper, key, declarations, top
):
    raw, account, send = count_route
    # Use the REST envelope: the stock Developer SDK may reject tools before HTTP.
    gen = {"contents": _contents("private_prompt"), "tools": [{}, {key: declarations}]}
    response = await raw.post(_PATH, json={wrapper: gen, **top})
    assert response.status_code == 400
    error = response.json()["error"]
    assert (error["code"], error["status"]) == (400, "INVALID_ARGUMENT")
    assert _FIELD in error["message"] and "count only" in error["message"]
    assert "private_" not in response.text
    account.assert_not_awaited()
    send.assert_not_awaited()


async def test_only_named_declarations_in_the_selected_field_change_count(count_route):
    raw, account, send = count_route
    base = {
        "contents": _contents("Inner."),
        "systemInstruction": _contents("System.")[0],
    }
    named = {**base, "tools": _TOOLS}
    for i, (body, texts) in enumerate(
        [
            ({"contents": _contents("Outer."), "tools": _TOOLS}, ["Outer."]),
            (
                {"generateContentRequest": base, "generate_content_request": named},
                ["System.", "Inner."],
            ),
            (
                {
                    "contents": _contents("Outer."),
                    "generateContentRequest": None,
                    "generate_content_request": named,
                },
                ["Outer."],
            ),
            (
                {
                    "contents": _contents("Outer."),
                    "generateContentRequest": {
                        **base,
                        "tools": [
                            {"googleSearch": {}, "unknown": _TOOLS},
                            {
                                "functionDeclarations": [],
                                "function_declarations": [_DECL],
                            },
                            {
                                "functionDeclarations": [
                                    {},
                                    {"name": " \t"},
                                    {"name": 7},
                                    {"name": ["not_a_name"]},
                                    {
                                        "name": _DECL["name"],
                                        "function": {"description": "no name"},
                                    },
                                ]
                            },
                        ],
                    },
                },
                ["System.", "Outer."],
            ),
        ],
        start=1,
    ):
        response = await raw.post(_PATH, json=body)
        assert response.status_code == 200 and response.json() == {"totalTokens": 19}
        assert send.await_count == account.await_count == i
        kwargs = send.await_args.kwargs
        assert kwargs["url"] == COUNT_TOKENS_URL
        assert json.loads(kwargs["body"]) == [
            f"models/{MODEL}",
            [[[[None, text]], "user"] for text in texts],
        ]


async def test_original_count_validation_precedes_tool_error(count_route):
    raw, account, send = count_route
    file = {"fileData": {"mimeType": "image/png", "fileUri": "files/fixture"}}
    media = {"text": "Inline.", "videoMetadata": {"fps": 1}}
    for extra, outer, expected in [
        ({"cached_content": "cachedContents/fixture"}, {}, "cached_content"),
        ({"contents": False}, {}, "valid list"),
        ({"contents": []}, {}, "contents is required"),
        ({"contents": [{"parts": []}]}, {}, "请求没有系统提示或对话内容"),
        ({}, {"contents": [{"parts": [file]}]}, "fileData is not supported"),
        ({"contents": [{"parts": [media]}]}, {}, "videoMetadata.fps"),
    ]:
        gen = {"contents": _contents("Inner."), "tools": _TOOLS, **extra}
        response = await raw.post(_PATH, json={"generateContentRequest": gen, **outer})
        assert response.status_code == 400
        error = response.json()["error"]
        assert error["status"] == "INVALID_ARGUMENT"
        assert expected in error["message"] and _FIELD not in error["message"]
    unauth = await raw.post(
        _PATH,
        json={
            "generateContentRequest": {"contents": _contents("Inner."), "tools": _TOOLS}
        },
        headers={"x-goog-api-key": ""},
    )
    assert unauth.status_code == 401
    account.assert_not_awaited()
    send.assert_not_awaited()


async def test_generation_still_passes_the_named_declaration_to_preparation(
    route, monkeypatch
):
    prepare = AsyncMock(wraps=route.wire.prepare)
    monkeypatch.setattr(
        route.app.dependency_overrides[get_client](), "prepare_request", prepare
    )
    route.wire.reply(AistudioPart(text="OK"))
    response = await route.raw.post(
        f"/v1beta/models/{MODEL}:generateContent",
        json={
            "contents": _contents("Inner."),
            "tools": [{"functionDeclarations": [{"name": "preview"}]}],
        },
    )
    assert response.status_code == 200 and "OK" in response.text
    (call,) = prepare.await_args_list
    assert call.kwargs["tools"] == [[None, [["preview"]]]]
