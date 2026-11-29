"""Stock SDK catalog round trips over the real app, with local-only discovery."""

from unittest.mock import AsyncMock

import anthropic
import httpx2 as httpx
import openai
import pytest

from aistudio_api.api.app import app
from aistudio_api.config import settings
from aistudio_api.infrastructure.gateway.model_defaults import (
    update_anti_truncation_settings,
)
from aistudio_api.infrastructure.gateway.model_discovery import model_discovery


@pytest.fixture
def catalog(tmp_path, monkeypatch):
    monkeypatch.setenv("AISTUDIO_CONFIG_FILE", str(tmp_path / "catalog.yaml"))
    monkeypatch.setattr(settings, "api_keys", frozenset({"local-test"}))
    update_anti_truncation_settings(
        variants_enabled=True,
        models=[
            "text",
            "text-alias",
            "collision",
            "image",
            "video",
            "audio",
            "absent",
            "gemini-4-argon",
        ],
    )
    get_models = AsyncMock(
        return_value=[
            {
                "name": "models/text",
                "displayName": "Test Text",
                "aliases": ["text-alias"],
            },
            {"id": "unselected"},
            {"id": "collision"},
            {"id": "real", "aliases": ["collision-at-stream"]},
            {"id": "collision-at-stream", "displayName": "Later exact ID"},
            {"id": "collision-at", "displayName": "Real suffix ID"},
            *[
                {"id": kind, f"is_{kind}_model": True}
                for kind in ("image", "video", "audio")
            ],
        ]
    )
    monkeypatch.setattr(model_discovery, "get_models", get_models)
    return get_models


def _client(protocol: str):
    http = httpx.AsyncClient(transport=httpx.ASGITransport(app))
    if protocol == "openai":
        return openai.AsyncOpenAI(
            api_key="local-test", base_url="http://test/v1", http_client=http
        )
    return anthropic.AsyncAnthropic(
        api_key="local-test", base_url="http://test", http_client=http
    )


@pytest.mark.parametrize("protocol", ["openai", "anthropic"])
async def test_retrieve_listed_variant_cards(protocol, catalog):
    async with _client(protocol) as client:
        page = await client.models.list()
        listed = [card for card in page.data if card.id.startswith("text")]
        assert [card.id for card in listed] == ["text", "text-at-stream", "text-at"]
        for card in listed:
            catalog.reset_mock()
            detail = await client.models.retrieve(card.id)
            assert detail.model_dump(exclude_unset=True) == card.model_dump(
                exclude_unset=True
            )
            catalog.assert_awaited_once()


@pytest.mark.parametrize("protocol", ["openai", "anthropic"])
async def test_retrieve_preserves_discovery_precedence(protocol, catalog):
    async with _client(protocol) as client:
        for requested, expected, label in (
            ("TEXT-ALIAS", "text", "Test Text"),
            ("collision-at", "collision-at", "Real suffix ID"),
            # The first matching discovery row (here an alias) precedes both
            # the later exact ID and the synthetic variant with the same ID.
            ("collision-at-stream", "real", "real"),
            ("gemini-4-argon", "gemini-4-argon", "Gemini 4 Argon"),
        ):
            catalog.reset_mock()
            detail = await client.models.retrieve(requested)
            assert detail.id == expected
            if isinstance(detail, anthropic.types.ModelInfo):
                assert detail.display_name == label
            catalog.assert_awaited_once()


@pytest.mark.parametrize("protocol", ["openai", "anthropic"])
async def test_unlisted_variants_still_not_found(protocol, catalog):
    async with _client(protocol) as client:
        for requested in (
            "unselected-at",
            "image-at",
            "video-at-stream",
            "audio-at",
            "absent-at",
            "gemini-4-argon-at",
            "text-alias-at",
            "text[防截断]",
            "unknown",
        ):
            catalog.reset_mock()
            with pytest.raises((openai.NotFoundError, anthropic.NotFoundError)) as exc:
                await client.models.retrieve(requested)
            assert (
                exc.value.response.json()["error"]["message"]
                == f"model '{requested}' not found"
            )
            catalog.assert_awaited_once()

        update_anti_truncation_settings(variants_enabled=False)
        for requested in ("text-at-stream", "text-at"):
            catalog.reset_mock()
            with pytest.raises((openai.NotFoundError, anthropic.NotFoundError)):
                await client.models.retrieve(requested)
            catalog.assert_awaited_once()
