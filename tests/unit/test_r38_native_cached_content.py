"""Stored Gemini prompt context must not be silently omitted or counted as inline."""

from unittest.mock import AsyncMock

import httpx
import pytest
from fastapi.exceptions import RequestValidationError
from google.genai import errors, types
from test_r17_native_tool_media import _sdk
from test_r21_native_part_media_metadata import (
    reject_before_provider as reject_before_provider,
)
from test_signed_part_roundtrip import MODEL, route as route

from aistudio_api.api import dependencies, routes_gemini
from aistudio_api.api.app import app, validation_exception_handler
from aistudio_api.api.dependencies import get_client
from aistudio_api.infrastructure.gateway.wire_types import AistudioPart

_PATH = f"/v1beta/models/{MODEL}:"
_REF = "cachedContents/private-cache-fixture"


def _contents(text):
    return [{"parts": [{"text": text}]}]


def _assert_message(message, path):
    assert path in message
    assert (
        "contents" in message and "systemInstruction" in message and "inline" in message
    )
    assert _REF not in message and "Private prompt." not in message


@pytest.mark.parametrize("stream", [False, True])
async def test_sdk_cached_content_fails_before_generation(
    route, reject_before_provider, monkeypatch, stream
):
    keepalive = AsyncMock(side_effect=AssertionError("keepalive must not start"))
    monkeypatch.setattr(routes_gemini, "keepalive_response", keepalive)
    config = types.GenerateContentConfig(cached_content=_REF)
    async with _sdk(route) as sdk:
        with pytest.raises(errors.ClientError) as err:
            if stream:
                async for _ in await sdk.models.generate_content_stream(
                    model=MODEL, contents="Private prompt.", config=config
                ):
                    pytest.fail("cached context produced a success frame")
            else:
                await sdk.models.generate_content(
                    model=MODEL, contents="Private prompt.", config=config
                )
    assert (err.value.code, err.value.status) == (400, "INVALID_ARGUMENT")
    _assert_message(str(err.value.message), "cachedContent")
    keepalive.assert_not_awaited()


@pytest.mark.parametrize(
    "wrapper", ["generateContentRequest", "generate_content_request"]
)
@pytest.mark.parametrize("key", ["cachedContent", "cached_content"])
@pytest.mark.parametrize("inline", [False, True])
async def test_rest_count_rejects_wrapped_cache_even_with_inline_contents(
    route, reject_before_provider, wrapper, key, inline
):
    generation = {"contents": _contents("Private prompt."), key: _REF}
    body: dict[str, object] = {wrapper: generation}
    if inline:
        body["contents"] = _contents("Top prompt.")
    response = await route.raw.post(_PATH + "countTokens", json=body)
    assert response.status_code == 400
    error = response.json()["error"]
    assert (error["code"], error["status"]) == (400, "INVALID_ARGUMENT")
    _assert_message(error["message"], f"{wrapper}.{key}")


@pytest.mark.parametrize(
    "method", ["generateContent", "streamGenerateContent", "countTokens"]
)
async def test_cache_alias_and_prior_validation_errors(
    route, reject_before_provider, method
):
    route.app.add_exception_handler(
        RequestValidationError, validation_exception_handler
    )
    cases = [
        ({"contents": _contents("Private prompt.")}, "cached_content"),
        ({}, "contents"),
        (
            {"contents": [{"parts": [{"videoMetadata": {"fps": 2}}]}]},
            "videoMetadata.fps",
        ),
        ({"contents": False}, "contents"),
    ]
    if method != "countTokens":
        cases.append(
            (
                {"contents": [], "generationConfig": {"responseJsonSchema": {}}},
                "responseJsonSchema",
            )
        )
    for generation, expected in cases:
        body = {"cached_content": _REF, **generation}
        if method == "countTokens":
            body = {"generate_content_request": body}
        response = await route.raw.post(_PATH + method, json=body)
        assert response.status_code == 400
        message = response.json()["error"]["message"]
        assert expected in message and _REF not in message
        if expected != "cached_content":
            assert "inline instead" not in message


async def test_authentication_still_precedes_a_cache_error(monkeypatch):
    # No authentication or provider setup. Exercise the real route dependency
    # with a configured fixture key and an unauthenticated request.
    monkeypatch.setattr(dependencies, "_all_configured_api_keys", lambda: {"fixture"})
    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app), base_url="http://fixture.invalid"
    ) as client:
        gen = {"contents": _contents("Private prompt."), "cachedContent": _REF}
        for method in ("generateContent", "streamGenerateContent", "countTokens"):
            body = {"generateContentRequest": gen} if method == "countTokens" else gen
            response = await client.post(_PATH + method, json=body)
            assert response.status_code == 401 and _REF not in response.text


@pytest.mark.parametrize(
    "method", ["generateContent", "streamGenerateContent", "countTokens"]
)
async def test_only_real_cache_references_change_behavior(route, monkeypatch, method):
    count = AsyncMock(return_value=17)
    monkeypatch.setattr(
        route.app.dependency_overrides[get_client](), "count_tokens", count
    )
    route.wire.reply(AistudioPart(text="OK"))
    # A Part or generation option with the same key is not an external prompt.
    contents = [{"parts": [{"text": "Inline.", "cachedContent": _REF}]}]
    generation = {
        "contents": contents,
        "systemInstruction": {"parts": [{"text": "System."}]},
        "generationConfig": {"cachedContent": _REF},
    }
    for i, extra in enumerate(
        (
            {},
            {"cachedContent": None, "cached_content": _REF},
            *(
                {"cached_content": v}
                for v in ("", " \t", False, 7, [_REF], {"name": _REF})
            ),
        )
    ):
        gen = {**generation, **extra}
        if method != "countTokens":
            response = await route.raw.post(_PATH + method, json=gen)
            assert response.status_code == 200 and "OK" in response.text
            continue
        body = {
            "generateContentRequest": gen,
            "generate_content_request": {"contents": [], "cachedContent": _REF},
            "cachedContent": _REF,  # Not a CountTokensRequest field.
        }
        if i % 2:
            body["contents"] = _contents("Top.")
        response = await route.raw.post(_PATH + method, json=body)
        assert response.json() == {"totalTokens": 17}
        assert count.await_args is not None
        assert [c.to_wire() for c in count.await_args.kwargs["contents"]] == [
            [[[None, "System."]], "user"],
            [[[None, "Top." if i % 2 else "Inline."]], "user"],
        ]
        assert count.await_count == i + 1
    if method == "countTokens":
        body = {"contents": contents, "cachedContent": _REF}
        response = await route.raw.post(_PATH + method, json=body)
        assert response.json() == {"totalTokens": 17}
        assert count.await_args is not None
        assert [c.to_wire() for c in count.await_args.kwargs["contents"]] == [
            [[[None, "Inline."]], "user"]
        ]
