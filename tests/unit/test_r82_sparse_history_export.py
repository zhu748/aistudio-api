"""Exact sparse dimension downloads read only matching finished payloads."""

import json
from contextlib import closing, contextmanager

import httpx
import pytest
from fastapi import FastAPI

from aistudio_api.api import routes_operations
from aistudio_api.infrastructure import request_history


@pytest.fixture
async def endpoint(tmp_path, monkeypatch):
    with closing(request_history.RequestHistory(tmp_path / "history.db")) as store:
        monkeypatch.setattr(routes_operations, "request_history", lambda: store)
        app = FastAPI()
        app.include_router(routes_operations.router)
        async with httpx.AsyncClient(
            transport=httpx.ASGITransport(app, raise_app_exceptions=False),
            base_url="http://fixture.invalid",
        ) as client:
            yield store, client


_INSERT = "INSERT INTO requests VALUES (?, ?, 'm', ?, ?, ?, 200, ?)"


def _trace(store, monkeypatch, callback):
    original = store._connect
    ticks = []

    @contextmanager
    def connect():
        with original() as connection:
            connection.set_trace_callback(callback)

            class MeteredReader:
                def __getattr__(self, name):
                    return getattr(connection, name)

                def set_progress_handler(self, callback, _interval):
                    # SQLite has just one progress callback per connection. Keep
                    # counting VM work at this test's finer resolution.
                    def step():
                        ticks.append(1)
                        return callback()

                    connection.set_progress_handler(step, 100)

            reader = MeteredReader()
            reader.set_progress_handler(lambda: False, 100)
            yield reader

    monkeypatch.setattr(store, "_connect", connect)
    return ticks


def _assert_download(response, items, total, *, items_only=False):
    expected = (
        items
        if items_only
        else {"items": items, "total": total, "page": 1, "page_size": 5000}
    )
    assert response.status_code == 200
    assert (
        response.content
        == json.dumps(expected, ensure_ascii=False, separators=(",", ":")).encode()
    )
    assert response.headers["x-aistudio-export-count"] == str(len(items))
    assert response.headers["x-aistudio-export-total"] == str(total)
    assert response.headers["content-length"] == str(len(response.content))
    assert response.headers["cache-control"] == "no-store"


@pytest.mark.parametrize(
    ("column", "value", "stored", "items_only"),
    [
        ("account_id", "__unassigned__", "", False),
        ("key_id", "__anonymous__", "", True),
        ("account_id", "former'%_雪", "former'%_雪", True),
        ("key_id", "former'%_雪", "former'%_雪", False),
    ],
)
async def test_rare_and_absent_use_bounded_work(
    endpoint, monkeypatch, column, value, stored, items_only
):
    store, client = endpoint
    with store._connect() as db:
        db.executemany(
            _INSERT,
            ((str(i), i, "ordinary", "ordinary", "success", "0") for i in range(2048)),
        )
        # Stale one-value stats can make even a capped total scan the store.
        db.execute("ANALYZE")
        db.executemany(
            _INSERT,
            [
                ("a", 1, stored, stored, "future", json.dumps("x" * 512)),
                ("z", 1, stored, stored, "success", '"雪"'),
                ("older", 0, stored, stored, "error", "not JSON"),
                ("active", 2, stored, stored, "running", "not JSON"),
            ],
        )
    sql = []
    ticks = _trace(store, monkeypatch, sql.append)
    # The first row fits exactly. Parse the next (nonfitting) row, not the
    # malformed older row. The header/body total still includes that older row.
    cap = len(b"[" if items_only else b'{"items":[') + len('"雪"'.encode()) + 128
    monkeypatch.setattr(request_history.settings, "history_export_max_bytes", cap)
    url = "/api/requests/export"
    params = {column: value, "items_only": str(items_only).lower()}
    _assert_download(
        await client.get(url, params=params), ["雪"], 3, items_only=items_only
    )
    assert len(ticks) < 10  # Fewer than 1,000 VM steps, not an ordered history scan.
    reads = [s for s in sql if s.startswith("SELECT payload")]
    assert len(reads) == 2
    assert all("rowid" in s.lower() for s in reads)

    sql.clear()
    ticks.clear()
    params[column] = "never-seen"
    _assert_download(await client.get(url, params=params), [], 0, items_only=items_only)
    assert not any("order by" in s.lower() or "payload" in s.lower() for s in sql)
    assert len(ticks) < 10


@pytest.mark.parametrize("running", [1, 2])
async def test_density_cutoff_includes_running(endpoint, monkeypatch, running):
    store, client = endpoint
    with store._connect() as db:
        db.executemany(
            _INSERT,
            ((str(i), i, "a", "k", "success", str(i)) for i in range(95)),
        )
        db.executemany(
            _INSERT,
            (
                (f"active{i}", 100, "a", "k", "running", "invalid")
                for i in range(running)
            ),
        )
    sql = []
    _trace(store, monkeypatch, sql.append)
    monkeypatch.setattr(request_history.settings, "history_export_max_bytes", 140)
    _assert_download(
        await client.get("/api/requests/export", params={"account_id": "a"}), [94], 95
    )
    dense = running == 2
    assert any("indexed by requests_finished_order" in s.lower() for s in sql) == dense
    assert (
        any(s.startswith("SELECT COUNT(*) FROM requests WHERE") for s in sql) == dense
    )


async def test_probe_and_payload_reads_share_the_wal_snapshot(endpoint, monkeypatch):
    store, client = endpoint
    connect = store._connect
    with connect() as db:
        db.executemany(
            _INSERT,
            [("a", 1, "a", "k", "error", "1"), ("z", 1, "a", "k", "success", "2")],
        )

    committed = []

    def update_before_payload(sql):
        if sql.startswith("SELECT payload") and not committed:
            with connect() as writer:
                writer.execute(
                    "UPDATE requests SET payload = '3' WHERE request_id = 'z'"
                )
                writer.execute("DELETE FROM requests WHERE request_id = 'a'")
                writer.execute(_INSERT, ("new", 2, "a", "k", "running", "invalid"))
            committed.append(True)

    _trace(store, monkeypatch, update_before_payload)
    params = {"key_id": "k", "items_only": "true"}
    url = "/api/requests/export"
    _assert_download(await client.get(url, params=params), [2, 1], 2, items_only=True)
    assert committed
    _assert_download(await client.get(url, params=params), [3], 1, items_only=True)


_MODEL_INSERT = "INSERT INTO requests VALUES (?, ?, ?, 'a', 'k', ?, 200, ?)"


@pytest.mark.parametrize("unordered", [False, True])
async def test_sparse_model_aliases_keep_finished_order(
    endpoint, monkeypatch, unordered
):
    store, client = endpoint
    with store._connect() as db:
        db.executemany(
            _MODEL_INSERT,
            ((str(i), i, "other", "success", "0") for i in range(2048)),
        )
        db.execute("ANALYZE")
        if unordered:
            # Even with custom planner hints, the population probe checks for
            # existence only. Sorting the finished index here would scan it all.
            db.execute(
                "UPDATE sqlite_stat1 SET stat = stat || ' unordered' WHERE idx = 'requests_finished_order'"
            )
        # A TEXT PRIMARY KEY permits tied NULL ids. The old finished-order
        # scan returns these in physical rowid order, not alias-group order.
        db.executemany(
            _MODEL_INSERT,
            [
                (None, 42, "r", "success", "1"),
                (None, 42, "models/r", "future", "2"),
                (None, 42, "r", "error", "3"),
                ("active", 43, "models/r", "running", "not JSON"),
                ("blank", 1, "", "success", "4"),
                ("prefix", 2, "models/", "success", "5"),
                ("literal", 3, "__unknown__", "success", "6"),
            ],
        )
    sql = []
    ticks = _trace(store, monkeypatch, sql.append)
    for model, items in [
        ("models/r", [1, 2, 3]),
        ("r", [1, 2, 3]),
        ("__unknown__", [4]),
        ("models/", [5, 4]),
        ("models/__unknown__", [6]),
        ("absent", []),
    ]:
        sql.clear()
        ticks.clear()
        response = await client.get("/api/requests/export", params={"model": model})
        _assert_download(response, items, len(items))
        assert len(ticks) < 20  # No 2,048-row finished scan, even with stale stats.
        assert sum(q.startswith("SELECT payload") for q in sql) == len(items)


@pytest.mark.parametrize(
    ("running", "background", "sparse"),
    [(1, 673, True), (1, 672, False), (2, 1000, False)],
)
async def test_model_cutoffs_include_both_aliases_and_running(
    endpoint, monkeypatch, running, background, sparse
):
    store, client = endpoint
    with store._connect() as db:
        db.executemany(
            _MODEL_INSERT,
            ((str(i), i, "ordinary", "success", "0") for i in range(background)),
        )
        db.executemany(
            _MODEL_INSERT,
            ((None, i, "r", "success", str(i)) for i in range(95)),
        )
        db.executemany(
            _MODEL_INSERT,
            ((None, 99, "models/r", "running", "invalid") for _ in range(running)),
        )
    sql = []
    _trace(store, monkeypatch, sql.append)
    monkeypatch.setattr(request_history.settings, "history_export_max_bytes", 140)
    response = await client.get("/api/requests/export", params={"model": "r"})
    _assert_download(response, [94], 95)
    assert (
        any(q.startswith("SELECT payload FROM requests WHERE rowid") for q in sql)
        == sparse
    )


async def test_model_export_schema_swap_in_wal_snapshot(endpoint, monkeypatch):
    store, client = endpoint
    connect = store._connect
    with connect() as db:
        db.executemany(
            _MODEL_INSERT, ((str(i), i, "other", "success", "0") for i in range(100))
        )
        db.executemany(
            _MODEL_INSERT,
            [(None, 0, "r", "success", "1"), (None, 0, "models/r", "error", "2")],
        )

    sql = []

    def swap_before_payload(statement):
        if not sql and statement.startswith("SELECT payload"):
            with connect() as writer:
                writer.execute("UPDATE requests SET payload='3' WHERE model='r'")
                writer.execute("DROP INDEX requests_finished_order")
                writer.execute(
                    "CREATE INDEX requests_finished_order ON requests(started_at, request_id) WHERE result != 'running'"
                )
            sql.append(statement)

    _trace(store, monkeypatch, swap_before_payload)
    url = "/api/requests/export"
    params = {"model": "r", "items_only": "true"}
    with connect() as observer:
        observer.execute("BEGIN")
        before = "SELECT payload FROM requests WHERE model='r'"
        assert observer.execute(before).fetchone() == ("1",)
        _assert_download(
            await client.get(url, params=params), [1, 2], 2, items_only=True
        )
        assert sql and "WHERE rowid" in sql[0]
        # The next download sees the replacement ASC index: its reverse
        # traversal also reverses rowid ties. Don't impose the canonical tie.
        _assert_download(
            await client.get(url, params=params), [2, 3], 2, items_only=True
        )
        assert observer.execute(before).fetchone() == ("1",)


@pytest.mark.parametrize("partial_index", [False, True])
async def test_model_byte_limit_precedes_older_invalid_payload(
    endpoint, monkeypatch, partial_index
):
    store, client = endpoint
    with store._connect() as db:
        db.executemany(
            _MODEL_INSERT, ((str(i), i, "other", "success", "0") for i in range(100))
        )
        db.executemany(
            _MODEL_INSERT,
            [
                (None, 3, "r", "success", '"雪"'),
                (None, 2, "models/r", "future", json.dumps("x" * 512)),
                (None, 1, "r", "error", "not JSON"),
            ],
        )
        if partial_index:
            db.execute("DROP INDEX requests_model")
            db.execute(
                "CREATE INDEX requests_model ON requests(model) WHERE result='success'"
            )
    url = "/api/requests/export"
    params = {"model": "r", "items_only": "true"}
    monkeypatch.setattr(request_history.settings, "history_export_max_bytes", 140)
    _assert_download(await client.get(url, params=params), ["雪"], 3, items_only=True)
    monkeypatch.setattr(request_history.settings, "history_export_max_bytes", 4096)
    assert (await client.get(url, params=params)).status_code == 500
