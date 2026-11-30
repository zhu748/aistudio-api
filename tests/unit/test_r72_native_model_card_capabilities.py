"""Native model cards describe this server rather than unsupported upstream APIs."""

from copy import deepcopy
from unittest.mock import AsyncMock

import pytest
from test_genai_sdk_compat import _build_sdk_client

from aistudio_api.api.response_models import GeminiModelResponse
from aistudio_api.infrastructure.gateway.model_defaults import (
    update_anti_truncation_settings,
)
from aistudio_api.infrastructure.gateway.model_discovery import model_discovery


@pytest.mark.parametrize("endpoint", ["list", "get"])
async def test_sdk_native_model_card_actions(endpoint, tmp_path, monkeypatch):
    monkeypatch.setenv("AISTUDIO_CONFIG_FILE", str(tmp_path / "catalog.yaml"))
    update_anti_truncation_settings(variants_enabled=True, models=["base"])
    rows = [
        {
            "id": "base",
            "aliases": ["alias"],
            "displayName": "Catalog label",
            "supportedGenerationMethods": [
                "countTokens",
                "createCachedContent",
                "generateContent",
                "batchGenerateContent",
                "CreateCachedContent",
                "batchGenerateContentPreview",
                "countTokens",
            ],
        },
        {
            "id": "unsupported-only",
            "supportedGenerationMethods": [
                "createCachedContent",
                "batchGenerateContent",
            ],
        },
        {"id": "count-only", "supportedGenerationMethods": ["countTokens"]},
        {"id": "missing"},
        {"id": "empty", "supportedGenerationMethods": []},
        {"id": "invalid", "supportedGenerationMethods": "not a list"},
    ]
    original = deepcopy(rows)
    monkeypatch.setattr(model_discovery, "get_models", AsyncMock(return_value=rows))
    mixed = [
        "countTokens",
        "generateContent",
        "CreateCachedContent",
        "batchGenerateContentPreview",
        "countTokens",
    ]
    default = ["generateContent", "countTokens"]
    expected = {
        "models/base": mixed,
        "models/unsupported-only": [],
        "models/count-only": ["countTokens"],
        "models/missing": default,
        "models/empty": default,
        "models/invalid": default,
        "models/base-at-stream": mixed,
        "models/base-at": mixed,
    }
    client, http = _build_sdk_client()
    async with http, client.aio as sdk:
        if endpoint == "list":
            cards = [card async for card in await sdk.models.list()]
        else:
            expected["models/alias"] = mixed
            cards = [await sdk.models.get(model=name) for name in expected]

    assert [(c.name, c.supported_actions) for c in cards] == list(expected.items())
    assert cards[0].display_name == "Catalog label"
    assert rows == original


def test_native_model_response_default_actions():
    assert GeminiModelResponse(name="models/base").supportedGenerationMethods == [
        "generateContent",
        "countTokens",
    ]
