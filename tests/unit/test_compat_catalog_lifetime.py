"""Compatibility model lists keep only the projected public cards, not all Gemini cards."""

import json
import weakref
from collections.abc import Mapping
from unittest.mock import AsyncMock, Mock

import httpx
import pytest
from fastapi import FastAPI

from aistudio_api.api import routes_compat, routes_models
from aistudio_api.api.response_models import GeminiModelResponse
from aistudio_api.infrastructure.gateway.model_discovery import model_discovery


@pytest.mark.parametrize("claude", [False, True], ids=["openai", "claude"])
async def test_compat_catalog_projects_each_card_before_building_the_rest(
    monkeypatch: pytest.MonkeyPatch, claude: bool
):
    ordinary = [f"m{i}" for i in range(39)]
    rows = [
        {
            "id": "models/first",
            "name": "unused",
            "aliases": ["alias"],
            "displayName": "首选",
        },
        *({"id": model_id} for model_id in ordinary),
        {},  # Claude falls back to the full name "models/" for this empty ID.
    ]
    monkeypatch.setattr(model_discovery, "get_models", AsyncMock(return_value=rows))
    selected = Mock(return_value={"first"})
    monkeypatch.setattr(routes_models, "get_selected_variant_models", selected)

    build = routes_models._to_gemini_model
    refs: list[weakref.ReferenceType[GeminiModelResponse]] = []
    peak_live = 0

    def tracked(row: Mapping[str, object]) -> GeminiModelResponse:
        nonlocal peak_live
        card = build(row)
        refs.append(weakref.ref(card))
        peak_live = max(peak_live, sum(ref() is not None for ref in refs))
        return card

    monkeypatch.setattr(routes_models, "_to_gemini_model", tracked)
    app = FastAPI()
    app.include_router(routes_compat.router)
    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app), base_url="http://test"
    ) as client:
        headers = {"anthropic-version": "2023-06-01"} if claude else {}
        response = await client.get("/v1/models", headers=headers)

    ids = ["first", *ordinary, "", "first-at-stream", "first-at"]
    if claude:
        labels = [
            "首选",
            *ordinary,
            "models/",
            "首选（流式抗截断）",
            "首选（非流式抗截断）",
        ]
        expected = {
            "data": [
                {
                    "type": "model",
                    "id": key,
                    "display_name": label,
                    "created_at": "2025-01-01T00:00:00Z",
                }
                for key, label in zip(ids, labels, strict=True)
            ],
            "first_id": ids[0],
            "has_more": False,
            "last_id": ids[-1],
        }
    else:
        expected = {
            "object": "list",
            "data": [
                {
                    "id": key,
                    "object": "model",
                    "created": 1735689600,
                    "owned_by": "google",
                }
                for key in ids
            ],
        }
    assert response.status_code == 200
    assert (
        response.content
        == json.dumps(expected, ensure_ascii=False, separators=(",", ":")).encode()
    )
    selected.assert_called_once_with()
    assert len(refs) >= len(rows)
    assert peak_live <= 2  # The previous iteration and the card being constructed.
    assert all(ref() is None for ref in refs)
