"""Model and key filter choices are the exact ordered SQLite DISTINCT values."""

from __future__ import annotations

import sqlite3
from contextlib import closing, contextmanager

import pytest

from aistudio_api.infrastructure.request_history import RequestHistory


def _reference(db, column):
    return [
        row[0]
        for row in db.execute(
            f"SELECT DISTINCT {column} FROM requests WHERE {column} != '' ORDER BY {column}"
        )
    ]


def _rows(n, models, keys):
    return (
        (
            str(i),
            i,
            models[i % len(models)],
            "",
            keys[i % len(keys)],
            "running",
            0,
            "not json",
        )
        for i in range(n)
    )


@pytest.mark.parametrize("dense", [False, True])
def test_options_keep_exact_values_without_scanning_repeated_choices(
    tmp_path, monkeypatch, dense
):
    history = RequestHistory(tmp_path / "requests.sqlite3")
    models = ["", "model", "models/model", "MODEL", "模型"]
    keys = ["", " admin", "admin", b""]
    if dense:
        models += [f"model{i}" for i in range(40)]
        keys += [f"key{i}" for i in range(21)]
    with history._connect() as db:
        db.executemany(
            "INSERT INTO requests VALUES(?,?,?,?,?,?,?,?)", _rows(12000, models, keys)
        )
        expected = (_reference(db, "model"), _reference(db, "key_id"))

    ticks = 0

    def tick():
        nonlocal ticks
        ticks += 1
        return 0

    connect = history._connect

    @contextmanager
    def measured():
        with connect() as db:
            db.set_progress_handler(tick, 100)
            yield db

    monkeypatch.setattr(history, "_connect", measured)
    result = history.options()
    assert (result["models"], result["keys"]) == expected
    if not dense:
        # The old scans use more than 150,000 VM instructions on this fixture.
        assert ticks < 50


@pytest.mark.parametrize("affinity", ["TEXT COLLATE NOCASE", "TEXT COLLATE RTRIM", ""])
def test_options_preserve_legacy_distinct_representatives(tmp_path, affinity):
    path = tmp_path / "requests.sqlite3"
    with closing(sqlite3.connect(path)) as db:
        db.execute(
            "CREATE TABLE requests (request_id TEXT PRIMARY KEY, started_at REAL, "
            f"model {affinity}, account_id TEXT, key_id {affinity}, "
            "result TEXT, status_code INTEGER, payload TEXT)"
        )
        for column in ("model", "key_id"):
            db.execute(
                f"CREATE INDEX other_{column} ON requests({column} DESC, request_id DESC) "
                f"WHERE {column} != ''"
            )
        values = [None, "", " ", "A", "a", "a ", b"", b"A", 1.0, 1, "1"]
        db.executemany(
            "INSERT INTO requests VALUES(?,?,?,?,?,?,?,?)",
            _rows(256, values, values[::-1]),
        )
        db.commit()
    with closing(RequestHistory(path)) as history, history._connect() as db:
        result = history.options()
        # repr distinguishes SQLite's integer vs real choice for equal numbers.
        assert repr(result["models"]) == repr(_reference(db, "model"))
        assert repr(result["keys"]) == repr(_reference(db, "key_id"))


def test_options_wal_keeps_old_model_snapshot_and_observes_new_keys(
    tmp_path, monkeypatch
):
    history = RequestHistory(tmp_path / "requests.sqlite3")
    with history._connect() as db:
        db.executemany(
            "INSERT INTO requests VALUES(?,?,?,?,?,?,?,?)",
            _rows(500, ["a", "z"], ["k"]),
        )
    committed = False
    connect = sqlite3.connect

    class InterleavedReader(sqlite3.Connection):
        def execute(self, sql, parameters=(), /):
            nonlocal committed
            cur = super().execute(sql, parameters)
            # execute() has already stepped the first model read. Commit from
            # another connection before this reader asks for any later values.
            if not committed and cur.description and cur.description[0][0] == "model":
                with closing(connect(history.path, timeout=1)) as writer, writer:
                    writer.execute(
                        "INSERT INTO requests VALUES('more',0,'b','','new','running',0,'x')"
                    )
                committed = True
            return cur

    def interleaved(*args, **kwargs):
        return connect(*args, **kwargs, factory=InterleavedReader)

    monkeypatch.setattr(sqlite3, "connect", interleaved)
    result = history.options()
    assert committed and result["models"] == ["a", "z"]
    assert result["keys"] == ["k", "new"]
    assert history.options()["models"] == ["a", "b", "z"]
