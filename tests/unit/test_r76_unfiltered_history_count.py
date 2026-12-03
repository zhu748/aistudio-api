"""Unfiltered list counts stay exact without scanning ordinary finished histories."""

import json
import sqlite3
from contextlib import closing, contextmanager

import pytest

from aistudio_api.infrastructure.request_history import RequestHistory


@pytest.mark.parametrize(
    ("running", "index_mode"),
    [(n, "standard") for n in (0, 5, 128, 129, 4090)]
    + [(5, "running_only"), (5, "unordered")],
)
@pytest.mark.parametrize("summary", [False, True])
def test_unfiltered_count_work_and_projection(
    tmp_path, monkeypatch, running, index_mode, summary
):
    with closing(RequestHistory(tmp_path / "history.db")) as store:
        original = store._connect
        with original() as connection:
            connection.executemany(
                "INSERT INTO requests VALUES (?, 1, '', '', '', ?, 200, ?)",
                (
                    (
                        f"{i:04}",
                        "running" if i < running else "future",
                        json.dumps({"request_id": f"{i:04}"}),
                    )
                    for i in range(4096)
                ),
            )
            if index_mode == "running_only":
                connection.execute("DROP INDEX requests_result")
                connection.execute(
                    "CREATE INDEX requests_result ON requests(result) WHERE result = 'running'"
                )
            connection.execute("ANALYZE")
            if index_mode == "unordered":
                connection.execute(
                    "UPDATE sqlite_stat1 SET stat = stat || ' unordered' WHERE idx = 'requests_result'"
                )

        statements = []

        @contextmanager
        def traced():
            with original() as connection:
                connection.set_trace_callback(statements.append)
                yield connection

        monkeypatch.setattr(store, "_connect", traced)
        page = store.query(page=2, page_size=2, summary=summary)
        assert page["total"] == 4096 - running
        items = page["items"]
        assert isinstance(items, list)
        assert [r["request_id"] for r in items] == ["4093", "4092"]
        begin, count, select_page, commit = statements
        assert (begin, commit) == ("BEGIN DEFERRED", "COMMIT")
        assert "payload" not in count.lower()
        assert select_page.startswith("SELECT payload ") != summary
        assert select_page.endswith("LIMIT 2 OFFSET 2")

        # Compare actual VM instructions on the same analyzed database. This
        # measures row-loop work, not wall time or internal b-tree page reads.
        with original() as connection:

            def steps(sql):
                n = 0

                def tick():
                    nonlocal n
                    n += 1
                    return 0

                connection.set_progress_handler(tick, 1)
                try:
                    assert connection.execute(sql).fetchone() == (4096 - running,)
                finally:
                    connection.set_progress_handler(None, 0)
                return n

            prior = steps("SELECT COUNT(*) FROM requests WHERE result != 'running'")
            actual = steps(count)
            if running <= 128:
                assert actual < prior // 4
            else:
                # A capped probe must not wreck the finished-index plan when
                # statistics favor it (in particular, 4090/4096 running).
                assert actual < prior + 1600


@pytest.mark.parametrize("nulls", [1, 128])
def test_nullable_existing_table_keeps_inequality_semantics(tmp_path, nulls):
    path = tmp_path / "nullable.db"
    with closing(sqlite3.connect(path)) as connection:
        connection.execute(
            "CREATE TABLE requests(request_id TEXT PRIMARY KEY, started_at REAL, "
            "model TEXT, account_id TEXT, key_id TEXT, result TEXT, status_code INTEGER, payload TEXT)"
        )
        # Excluded rows must not be projected, even when their JSON is invalid.
        connection.executemany(
            "INSERT INTO requests VALUES (?, 1, '', '', '', ?, 0, 'damaged')",
            [(str(i), None) for i in range(nulls)] + [("active", "running")],
        )
        connection.execute(
            "INSERT INTO requests VALUES ('ok', 1, '', '', '', 'Running', 200, '{}')"
        )
        connection.commit()
    with closing(RequestHistory(path)) as store:
        assert store.query() == {"items": [{}], "total": 1, "page": 1, "page_size": 50}
