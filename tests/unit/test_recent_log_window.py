from collections import deque
from typing import cast
from unittest.mock import patch

import pytest

from aistudio_api.infrastructure.utils import logger as log_store


@pytest.mark.parametrize("order", ["desc", "  aSc  "])
def test_latest_matching_window_skips_older_entries(monkeypatch, order):
    same = {"message": "状态 OK", "category": "model", "level": "WARNING"}
    twin = dict(same)
    entries = [
        dict(same),  # Older than the requested window, even though it matches.
        same,
        same,
        {**same, "level": "DEBUG"},
        twin,
        {**same, "category": "system"},
        {**same, "message": "different"},
    ]
    ring = deque(entries)
    monkeypatch.setattr(log_store, "_log_ring", ring)
    matches = log_store.matches_log_entry
    visited = []

    def record(entry, **kwargs):
        if not visited:
            # Filtering must not block writers or start another live ring walk.
            assert log_store._log_ring_lock.acquire(blocking=False)
            try:
                ring.clear()
            finally:
                log_store._log_ring_lock.release()
        visited.append(id(entry))
        return matches(entry, **kwargs)

    monkeypatch.setattr(log_store, "matches_log_entry", record)
    result = log_store.get_recent_logs(
        order=order, limit=3, min_level="WARNING", category="model", search=" 状态 ok "
    )
    expected = [twin, same, same] if order == "desc" else [same, same, twin]
    assert [id(e) for e in result] == [id(e) for e in expected]
    assert visited == [id(e) for e in entries[:0:-1]]


class _CustomLimit(int):
    def __neg__(self) -> int:
        return -2


class _IndexOnly:
    def __index__(self) -> int:
        return 1


@pytest.mark.parametrize(
    ("limit", "order", "expected"),
    [
        (0, "asc", [0, 1, 2]),
        (0, "desc", []),
        (-1, "asc", [1, 2]),
        (-1, "desc", [2, 1]),
        (True, "desc", [2]),
        (_CustomLimit(1), "asc", [1, 2]),
        (_IndexOnly(), "desc", [2]),
        (_IndexOnly(), "asc", None),
        (None, "desc", [2, 1, 0]),
        (None, "asc", None),
        (1.5, "desc", None),
    ],
)
def test_unusual_limits_keep_original_slice_semantics(
    monkeypatch, limit, order, expected
):
    ring = deque({"seq": i} for i in range(3))
    monkeypatch.setattr(log_store, "_log_ring", ring)
    with patch.object(
        log_store, "matches_log_entry", wraps=log_store.matches_log_entry
    ) as matches:
        if expected is None:
            with pytest.raises(TypeError):
                log_store.get_recent_logs(limit=cast(int, limit), order=order)
        else:
            result = log_store.get_recent_logs(limit=cast(int, limit), order=order)
            assert [e["seq"] for e in result] == expected
    assert [call.args[0]["seq"] for call in matches.call_args_list] == [0, 1, 2]
