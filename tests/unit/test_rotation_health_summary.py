"""The small Dashboard report is a read-only projection of registered account health."""

from __future__ import annotations

from datetime import datetime
from unittest.mock import Mock
from zoneinfo import ZoneInfo

import httpx
import pytest

from aistudio_api.api.app import app
from aistudio_api.api.state import runtime_state
from aistudio_api.application import account_rotator
from aistudio_api.application.account_rotator import (
    AccountModelDailyStats,
    AccountRotator,
    AccountStats,
)
from aistudio_api.infrastructure.account.account_store import AccountMeta, AccountStore
from aistudio_api.infrastructure.gateway import model_defaults

HEALTH = (
    "enabled",
    "verification_required",
    "availability",
    "is_available",
    "session_expired",
)


@pytest.mark.parametrize(
    "local",
    (
        "2026-03-08T23:59:59.875",
        "2026-03-09T00:00:00",
        "2026-11-01T23:59:59.875",
        "2026-11-02T00:00:00",
    ),
)
async def test_rotation_summary_matches_full_without_building_details(
    monkeypatch, local
):
    stamp = (
        datetime.fromisoformat(local)
        .replace(tzinfo=ZoneInfo("America/Los_Angeles"))
        .timestamp()
    )
    day = account_rotator.get_pacific_date_key(stamp)
    clock = Mock()
    clock.time.return_value = stamp
    monkeypatch.setattr(account_rotator, "time", clock)
    monkeypatch.setattr(account_rotator, "_pacific_date_key_cache", None)

    store = Mock(spec=AccountStore)
    accounts = []
    store.list_accounts.return_value = accounts
    rotator = AccountRotator(store)
    rotator._stats = {"ghost": AccountStats("ghost")}
    for label, date in (
        ("current", day),
        ("empty", ""),
        ("old", "2000-01-01"),
        ("future", "2099-01-01"),
    ):
        for i, delta in enumerate((0.999, 1, 1.001, -1)):
            for enabled, expired, verify in (
                (True, False, False),
                (True, True, True),
                (False, True, True),
            ):
                aid = f"{label}_{i}_{enabled}_{expired}"
                accounts.append(
                    AccountMeta(
                        aid,
                        aid,
                        None,
                        "",
                        enabled=enabled,
                        verification_required=verify,
                    )
                )
                rotator._stats[aid] = AccountStats(
                    aid,
                    session_expired=expired,
                    daily_date_la=date,
                    daily_models={
                        "first": AccountModelDailyStats(),
                        "last": AccountModelDailyStats(
                            requests=4, cooldown_until=stamp + delta
                        ),
                    },
                )
    accounts.append(AccountMeta("missing", "no stats", None, ""))
    monkeypatch.setattr(runtime_state, "rotator", rotator)
    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app), base_url="http://test"
    ) as client:
        before = (await client.get("/rotation")).raise_for_status().json()
        details = (await client.get("/rotation/accounts")).raise_for_status().json()
        assert details == before["accounts"]
        assert details["current_1_True_False"]["today_models"]["last"]["requests"] == 4
        monkeypatch.setattr(
            rotator,
            "get_all_stats",
            Mock(side_effect=AssertionError("full report requested")),
        )
        monkeypatch.setattr(
            model_defaults,
            "resolve_tier_quota",
            Mock(side_effect=AssertionError("computed model quota")),
        )
        health = (await client.get("/rotation/summary")).raise_for_status().json()
        expected = {key: {k: row[k] for k in HEALTH} for key, row in details.items()}
        assert health == {**before, "accounts": expected}
        assert list(health["accounts"]) == [a.id for a in accounts]
        assert "ghost" not in health["accounts"]
        assert "missing" not in rotator._stats
        assert health["accounts"]["current_0_True_False"]["availability"] == "ready"
        assert health["accounts"]["current_1_True_False"]["availability"] == "partial"
        assert health["accounts"]["old_1_True_False"]["availability"] == "ready"
        assert health["accounts"]["current_1_False_True"]["availability"] == "disabled"
        assert health["accounts"]["future_1_True_True"]["availability"] == "expired"


async def test_rotation_summary_preserves_uninitialized_report(monkeypatch):
    monkeypatch.setattr(runtime_state, "rotator", None)
    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app), base_url="http://test"
    ) as client:
        full = (await client.get("/rotation")).raise_for_status()
        summary = (await client.get("/rotation/summary")).raise_for_status()
        assert summary.content == full.content
        assert summary.json()["enabled"] is False
