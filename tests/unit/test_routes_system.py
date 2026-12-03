"""Tests for system and configuration routes."""

from __future__ import annotations

import httpx
import pytest

from aistudio_api.api.app import app


def _client() -> httpx.AsyncClient:
    return httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app), base_url="http://test"
    )


@pytest.mark.asyncio
async def test_health_endpoint():
    async with _client() as client:
        resp = await client.get("/health")
        assert resp.status_code == 200
        data = resp.json()
        assert data["status"] == "ok"


@pytest.mark.asyncio
async def test_auth_check_endpoint():
    async with _client() as client:
        resp = await client.get("/auth/check")
        assert resp.status_code == 200
        data = resp.json()
        assert "auth_enabled" in data


@pytest.mark.asyncio
async def test_spa_endpoints():
    import asyncio

    async with _client() as client:
        responses = await asyncio.gather(
            *[
                client.get(path, headers={"Accept": "text/html"})
                for path in ("/", "/login", "/accounts", "/settings")
            ]
        )
        for resp in responses:
            assert resp.status_code == 200
            assert "<!DOCTYPE html>" in resp.text
            assert "Accept" in resp.headers.get("Vary", "")
            assert "no-store" in resp.headers.get("Cache-Control", "")


@pytest.mark.asyncio
async def test_get_config_endpoint():
    async with _client() as client:
        resp = await client.get("/config")
        assert resp.status_code == 200
        data = resp.json()
        assert "port" in data
        assert "proof_server_url" in data
        assert "yaml_content" in data


@pytest.mark.asyncio
async def test_update_config_yaml_validation():
    async with _client() as client:
        resp = await client.put(
            "/config/yaml", json={"yaml_content": "invalid: [yaml: broken"}
        )
        assert resp.status_code == 400

        resp_non_dict = await client.put(
            "/config/yaml", json={"yaml_content": "- item1\n- item2"}
        )
        assert resp_non_dict.status_code == 400


@pytest.mark.asyncio
async def test_rotation_status_and_clear_cooldown():
    from unittest.mock import MagicMock

    from aistudio_api.api.state import runtime_state
    from aistudio_api.application.account_rotator import AccountRotator

    mock_rotator = MagicMock(spec=AccountRotator)
    mock_rotator.get_all_stats.return_value = {"acc_1": {"requests": 1}}

    runtime_state.rotator = mock_rotator
    async with _client() as client:
        resp = await client.get("/rotation")
        assert resp.status_code == 200
        data = resp.json()
        assert data["mode"] == "sticky"
        assert "accounts" in data

        resp_clear = await client.post(
            "/rotation/clear-cooldown", json={"account_id": "acc_1"}
        )
        assert resp_clear.status_code == 200
        mock_rotator.clear_cooldown.assert_called_once_with("acc_1", model=None)


async def test_rotation_and_model_breakdowns_reuse_quota_and_keep_sparse_rows(
    monkeypatch,
):
    from unittest.mock import Mock

    from aistudio_api.api.state import ModelStatsItem, runtime_state
    from aistudio_api.application import account_rotator
    from aistudio_api.application.account_rotator import (
        AccountModelDailyStats,
        AccountRotator,
    )
    from aistudio_api.application.account_service import AccountService
    from aistudio_api.infrastructure.account.account_store import (
        AccountMeta,
        AccountStore,
    )
    from aistudio_api.infrastructure.gateway import model_defaults

    accounts = [
        AccountMeta(name, name, None, "", tier="Pro") for name in ("a", "b", "stale")
    ]
    store = Mock(spec=AccountStore)
    store.list_accounts.return_value = accounts
    rotator = AccountRotator(store)
    for i, account in enumerate(accounts):
        stats = rotator.get_account_stats(account.id)
        assert stats is not None
        stats.daily_date_la = "2026-11-28" if account.id != "stale" else "2026-11-27"
        stats.daily_models["model"] = AccountModelDailyStats(requests=i + 1)
    monkeypatch.setattr(account_rotator, "get_pacific_date_key", lambda: "2026-11-28")
    monkeypatch.setattr(runtime_state, "rotator", rotator)
    monkeypatch.setattr(runtime_state, "account_service", AccountService(store))
    monkeypatch.setattr(
        runtime_state,
        "model_stats",
        {
            "models/MODEL": ModelStatsItem(requests=3),
            "model": ModelStatsItem(requests=1),
            "unused": ModelStatsItem(),
        },
    )
    quota = Mock(return_value=20)
    monkeypatch.setattr(model_defaults, "resolve_tier_quota", quota)

    async with _client() as client:
        rotation = (await client.get("/rotation")).raise_for_status().json()["accounts"]
        assert rotation["stale"]["today_models"] == {}
        assert rotation["b"]["today_models"]["model"]["quota_used_percent"] == 10
        quota.assert_called_once_with("Pro", "model")
        quota.reset_mock()
        quota.return_value = 40
        models = (await client.get("/stats")).raise_for_status().json()["models"]

    rows = models["models/MODEL"]["account_breakdown"]
    assert [r["account_id"] for r in rows] == ["a", "b"]
    assert [r["quota_used_percent"] for r in rows] == [2.5, 5.0]
    assert models["model"]["account_breakdown"] == rows
    assert models["unused"]["account_breakdown"] == []
    quota.assert_called_once_with("Pro", "model")


async def test_stats_openapi_keeps_distinct_ordered_model_and_total_schemas():
    async with _client() as client:
        schemas = (
            (await client.get("/openapi.json"))
            .raise_for_status()
            .json()["components"]["schemas"]
        )

    props = schemas["StatsResponse"]["properties"]
    assert props["models"]["additionalProperties"] == {
        "$ref": "#/components/schemas/ModelStatsResponse"
    }
    assert props["totals"] == {"$ref": "#/components/schemas/StatsTotalsResponse"}
    model, totals = schemas["ModelStatsResponse"], schemas["StatsTotalsResponse"]
    counts = [
        "requests",
        "success",
        "rate_limited",
        "errors",
        "prompt_tokens",
        "completion_tokens",
        "reasoning_tokens",
        "cached_tokens",
        "total_tokens",
    ]
    assert list(totals["properties"]) == counts
    assert list(model["properties"]) == [
        *counts,
        "finish_reasons",
        "last_used",
        "account_breakdown",
    ]
    for schema in (model, totals):
        assert schema["required"] == [
            key for key in counts if key not in {"reasoning_tokens", "cached_tokens"}
        ]
        for key in ("reasoning_tokens", "cached_tokens"):
            assert schema["properties"][key]["default"] == 0


def test_model_stats_and_totals_instances_are_not_interchangeable():
    from pydantic import ValidationError

    from aistudio_api.api.response_models import ModelStatsResponse, StatsTotalsResponse

    counts = dict.fromkeys(StatsTotalsResponse.model_fields, 0)
    for source, target in (
        (ModelStatsResponse, StatsTotalsResponse),
        (StatsTotalsResponse, ModelStatsResponse),
    ):
        with pytest.raises(ValidationError) as error:
            target.model_validate(source.model_validate(counts))
        assert error.value.title == target.__name__
