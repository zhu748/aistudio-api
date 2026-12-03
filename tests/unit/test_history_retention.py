"""Retention must preserve recoverable in-flight request records."""

from __future__ import annotations

import sqlite3
import time
from contextlib import closing

import pytest

from aistudio_api.config import settings
from aistudio_api.infrastructure.request_history import RequestHistory


@pytest.mark.parametrize("old", [False, True])
def test_retention_only_removes_finished_records(tmp_path, monkeypatch, old):
    monkeypatch.setattr(settings, "history_max_rows", 1)
    monkeypatch.setattr(settings, "history_days", 1)
    history = RequestHistory(tmp_path / "requests.sqlite3")
    now = time.time()
    for index in range(4):
        history._last_cleanup = 0
        history.insert(
            {
                "request_id": f"req_{index}",
                "started_at": now - 2 * 86400 if old else now,
                "model": "m",
                "account_id": "a",
                "key_id": "k",
                "result": "running" if index < 3 else "success",
                "status_code": 0,
            }
        )
    assert all(history.get(f"req_{index}") is not None for index in range(3))
    assert history.recover_interrupted() == 3


@pytest.mark.parametrize(
    ("keep", "excess", "running", "nulls", "analyze_success"),
    [
        (1023, 5, 3, 0, False),
        (1024, -1, 0, 0, False),
        (1024, 0, 1, 0, False),
        (1024, 1, 0, 0, False),
        (1024, 128, 64, 64, False),
        (1024, 129, 1, 0, False),
        (1024, 4, 64, 65, False),
        (8192, 5, 3, 0, False),
        (8192, 129, 2, 0, False),
        (8192, 5, 1, 0, True),
        (8192, 5, 1, 1, True),
    ],
)
def test_cleanup_after_aged_rows_keeps_exact_finished_tail(
    tmp_path, monkeypatch, keep, excess, running, nulls, analyze_success
):
    monkeypatch.setattr(settings, "history_max_rows", keep)
    monkeypatch.setattr(settings, "history_days", 1)
    now = time.time()
    path = tmp_path / "requests.sqlite3"
    if nulls:
        # Older tables can contain SQL NULL and use a non-binary collation.
        with closing(sqlite3.connect(path)) as db:
            db.execute(
                "CREATE TABLE requests (request_id TEXT PRIMARY KEY, started_at REAL, "
                "model TEXT, account_id TEXT, key_id TEXT, result TEXT COLLATE NOCASE, "
                "status_code INTEGER, payload TEXT)"
            )
    with closing(RequestHistory(path)) as history:
        finished = [
            (
                f"f{i:05}",
                now - 60 + i % 3,
                "error" if not analyze_success and i % 5 == 0 else "success",
            )
            for i in reversed(range(keep + excess - 1))
        ]
        excluded = [
            (f"r{i}", now - 200000, "RUNNING" if nulls else "running")
            for i in range(running)
        ] + [(f"n{i}", now - 200000, None) for i in range(nulls)]
        with history._lock, history._write_connect() as db:
            insert = (
                "INSERT INTO requests VALUES (?, ?, 'm', '', '', ?, 0, 'old payload')"
            )
            db.executemany(insert, finished)
            if analyze_success:
                db.execute("ANALYZE")  # Running and NULL rows arrive after statistics.
            db.executemany(insert, [*excluded, ("expired", now - 200000, "error")])
        ticks = 0
        statements = []

        def tick():
            nonlocal ticks
            ticks += 1
            return 0

        db.set_trace_callback(statements.append)
        db.set_progress_handler(tick, 100)
        try:
            history.insert(
                {
                    "request_id": "new",
                    "started_at": now,
                    "model": "m",
                    "account_id": "",
                    "key_id": "",
                    "result": "success",
                    "status_code": 200,
                }
            )
        finally:
            db.set_progress_handler(None, 0)
            db.set_trace_callback(None)
        retained = sorted(finished, key=lambda row: (row[1], row[0]), reverse=True)
        expected = {row[0] for row in retained[: keep - 1]} | {
            row[0] for row in excluded
        }
        assert {
            r[0] for r in db.execute("SELECT request_id FROM requests")
        } == expected | {"new"}
        if nulls:
            # Never pay for a NULL-exclusion probe on unknown/nullable schemas.
            assert any("LIMIT -1 OFFSET" in sql for sql in statements)
            assert not any(sql.startswith("SELECT CASE WHEN n <") for sql in statements)
        elif keep == 8192:
            # A full retained-prefix walk consumes >24,000 VM instructions.
            assert ticks < 100
