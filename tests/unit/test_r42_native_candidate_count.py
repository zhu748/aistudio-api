"""Native generation must not silently return one candidate when asked for many."""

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
_METHODS = ("generateContent", "streamGenerateContent")
_CONTENTS = [{"parts": [{"text": "Private prompt."}]}]


@pytest.mark.parametrize("stream", [False, True])
async def test_sdk_rejects_multiple_candidates_before_generation(
    route, reject_before_provider, monkeypatch, stream
):
    keepalive = AsyncMock(side_effect=AssertionError("keepalive must not start"))
    monkeypatch.setattr(routes_gemini, "keepalive_response", keepalive)
    config = types.GenerateContentConfig(candidate_count=2)
    async with _sdk(route) as sdk:
        with pytest.raises(errors.ClientError) as exc:
            if stream:
                async for _ in await sdk.models.generate_content_stream(
                    model=MODEL, contents="Private prompt.", config=config
                ):
                    pytest.fail("multi-candidate request emitted a success frame")
            else:
                await sdk.models.generate_content(
                    model=MODEL, contents="Private prompt.", config=config
                )
    assert (exc.value.code, exc.value.status) == (400, "INVALID_ARGUMENT")
    message = str(exc.value.message)
    assert "generationConfig.candidateCount" in message and "only 1" in message
    assert "Private prompt." not in message
    keepalive.assert_not_awaited()


@pytest.mark.parametrize("method", _METHODS)
async def test_rest_aliases_and_existing_validation_priority(
    route, reject_before_provider, method
):
    route.app.add_exception_handler(
        RequestValidationError, validation_exception_handler
    )
    gen = {"contents": _CONTENTS, "generation_config": {"candidate_count": 3}}
    for extra in (
        {},
        {"generationConfig": {"candidateCount": 2, "candidate_count": 1}},
    ):
        response = await route.raw.post(_PATH + method, json={**gen, **extra})
        assert response.status_code == 400
        assert "generationConfig.candidateCount" in response.json()["error"]["message"]
    for extra, expected in (
        ({"contents": False}, "contents"),
        ({"generation_config": {"candidate_count": 2, "topK": []}}, "topK"),
        (
            {"contents": [{"parts": [{"videoMetadata": {"fps": 2}}]}]},
            "videoMetadata.fps",
        ),
        (
            {"generation_config": {"candidate_count": 2, "responseJsonSchema": {}}},
            "responseJsonSchema",
        ),
        ({"cached_content": "cachedContents/private"}, "cached_content"),
    ):
        response = await route.raw.post(_PATH + method, json={**gen, **extra})
        assert response.status_code == 400
        message = response.json()["error"]["message"]
        assert expected in message and "only 1 candidate" not in message


async def test_authentication_still_precedes_candidate_validation(monkeypatch):
    monkeypatch.setattr(dependencies, "_all_configured_api_keys", lambda: {"fixture"})
    body = {"contents": _CONTENTS, "generationConfig": {"candidateCount": 2}}
    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app), base_url="http://fixture.invalid"
    ) as client:
        for method in _METHODS:
            response = await client.post(_PATH + method, json=body)
            assert (
                response.status_code == 401 and "only 1 candidate" not in response.text
            )


@pytest.mark.parametrize("method", _METHODS)
async def test_one_default_and_non_integer_values_preserve_generation(
    route, method, monkeypatch
):
    prepare = AsyncMock(wraps=route.wire.prepare)
    monkeypatch.setattr(
        route.app.dependency_overrides[get_client](), "prepare_request", prepare
    )
    route.wire.reply(AistudioPart(text="Blue."))
    body = {"contents": _CONTENTS, "candidateCount": 3}  # Not a top-level field.
    for i, options in enumerate(
        (
            {},
            {"generationConfig": {"candidateCount": 1, "candidate_count": 2}},
            {"generationConfig": {"candidateCount": None, "candidate_count": 2}},
            {"generationConfig": None, "generation_config": {"candidate_count": 2}},
            *(
                {"generation_config": {"candidate_count": v}}
                for v in (None, 1, 0, -1, True, False, 2.0, "2", [], {})
            ),
        ),
        start=1,
    ):
        response = await route.raw.post(_PATH + method, json={**body, **options})
        assert response.status_code == 200 and response.text.count("Blue.") == 1
        assert prepare.await_count == i
    overrides = [
        call.kwargs["generation_config_overrides"] for call in prepare.await_args_list
    ]
    assert all(config == overrides[0] for config in overrides)


async def test_count_ignores_direct_and_wrapped_generation_settings(route, monkeypatch):
    count = AsyncMock(return_value=11)
    monkeypatch.setattr(
        route.app.dependency_overrides[get_client](), "count_tokens", count
    )
    gen = {"contents": _CONTENTS, "generation_config": {"candidate_count": 2}}
    for body in (
        gen,
        {"generateContentRequest": gen},
        {"generate_content_request": gen},
    ):
        response = await route.raw.post(_PATH + "countTokens", json=body)
        assert response.status_code == 200 and response.json() == {"totalTokens": 11}
        assert count.await_args is not None
        assert [t.parts[0].text for t in count.await_args.kwargs["contents"]] == [
            "Private prompt."
        ]
