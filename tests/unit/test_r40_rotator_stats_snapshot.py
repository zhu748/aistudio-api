"""Daily counters keep their on-disk schema and detached snapshot semantics."""

from __future__ import annotations

from dataclasses import asdict, dataclass, field
from typing import cast
from unittest.mock import Mock

import pytest

from aistudio_api.application import account_rotator
from aistudio_api.application.account_rotator import (
    AccountModelDailyStats,
    AccountRotator,
)
from aistudio_api.config import settings
from aistudio_api.infrastructure.account.account_store import AccountMeta, AccountStore
from aistudio_api.infrastructure.utils.common import atomic_write_json


@pytest.mark.parametrize(
    ("raw", "count", "stamp"),
    [(True, 0, 0.0), (3.0, 0, 3.0), ("1e2", 0, 100.0), (" +007 ", 7, 7.0)],
)
def test_account_and_daily_model_restore_textual_numbers(raw, count, stamp):
    account = account_rotator.AccountStats.from_dict(
        {
            "total_requests": raw,
            "last_used": raw,
            "daily_models": {"m": {"requests": raw, "last_used": raw}},
        }
    )
    model = account.daily_models["m"]
    assert account.total_requests == model.requests == count
    assert account.last_used == model.last_used == stamp


def test_scalar_snapshot_uses_declared_order_without_recursive_copy(monkeypatch):
    counts: dict[str, object] = {
        "requests": 21,
        "success": 17,
        "rate_limited": 1,
        "rate_limited_total": 2,
        "errors": 3,
        "prompt_tokens": 5,
        "completion_tokens": 6,
        "reasoning_tokens": 7,
        "cached_tokens": 8,
        "total_tokens": 11,
        "last_used": 12.25,
        "cooldown_until": 13.5,
        "drip_mode": True,
    }
    stats = AccountModelDailyStats.from_dict(counts)
    assert list(asdict(stats).items()) == list(counts.items())

    def unexpected_recursion(_):
        raise AssertionError("plain numeric counters should not need asdict")

    monkeypatch.setattr(account_rotator, "asdict", unexpected_recursion)
    snapshot = stats.to_dict()
    stats.requests += 1
    assert list(snapshot.items()) == list(counts.items())


def test_non_scalar_values_and_extended_dataclasses_are_recursively_detached():
    @dataclass(slots=True)
    class ExtendedStats(AccountModelDailyStats):
        buckets: dict[str, list[int]] = field(default_factory=dict)

    shared = {"values": [1]}
    extended = ExtendedStats(buckets=shared)
    # Annotations aren't enforced at runtime, even on the exact base class.
    non_scalar = AccountModelDailyStats(requests=cast("int", shared))
    first = extended.to_dict()
    second = non_scalar.to_dict()
    assert list(first.items()) == list(asdict(extended).items())
    assert list(second.items()) == list(asdict(non_scalar).items())
    shared["values"].append(2)
    assert first["buckets"] == second["requests"] == {"values": [1]}

    class MutableCounter(int):
        samples: list[int]

    counter = MutableCounter(3)
    counter.samples = [4]
    copied = AccountModelDailyStats(requests=counter).to_dict()["requests"]
    counter.samples.clear()
    assert isinstance(copied, MutableCounter)
    assert copied.samples == [4]


async def test_record_flush_and_reload_match_recursive_snapshot_bytes(
    tmp_path, monkeypatch
):
    path = tmp_path / "rotator.json"
    reference = tmp_path / "reference.json"
    monkeypatch.setenv("AISTUDIO_ROTATOR_STATE_FILE", str(path))
    monkeypatch.setattr(settings, "persist_rotator", True)
    monkeypatch.setattr(account_rotator, "get_pacific_date_key", lambda: "2026-05-07")
    account = AccountMeta(id="acc", name="local", email=None, created_at="2026-05-01")
    store = Mock(spec=AccountStore)
    store.list_accounts.return_value = [account]
    rotator = AccountRotator(store)
    stats = rotator.get_account_stats(account.id)
    assert stats is not None
    stats.daily_models["other"] = AccountModelDailyStats(
        rate_limited=2, rate_limited_total=3, cooldown_until=123.5, drip_mode=True
    )

    # record_success takes the stats lock, bumps the version and schedules a real
    # flush. The old nested asdict payload must still produce the exact same bytes.
    lock = rotator._get_stats_lock()
    version = rotator._version()
    rotator.record_success(
        account.id, "model", {"prompt_tokens": 7, "cached_tokens": 2}
    )
    task = rotator._save_task
    assert task is not None
    await task
    assert rotator._get_stats_lock() is lock
    assert rotator._version() == version + 1
    expected = {account.id: asdict(stats)}
    snapshot = rotator._snapshot_state()
    assert snapshot == expected
    atomic_write_json(reference, expected)
    assert path.read_bytes() == reference.read_bytes()

    reloaded = AccountRotator(store)
    assert reloaded._snapshot_state() == snapshot
    reloaded.record_success(account.id, "model", {"completion_tokens": 5})
    task = reloaded._save_task
    assert task is not None
    await task
    updated = reloaded.get_account_stats(account.id)
    assert updated is not None
    assert updated.daily_models["model"].requests == 2
    assert updated.daily_models["model"].total_tokens == 12
    atomic_write_json(reference, {account.id: asdict(updated)})
    assert path.read_bytes() == reference.read_bytes()
    stats.daily_models["other"].rate_limited += 1
    assert snapshot == expected
