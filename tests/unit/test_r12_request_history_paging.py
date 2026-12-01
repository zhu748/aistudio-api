"""Filtered history pages keep payload work bounded and read one WAL snapshot."""

from __future__ import annotations

import time
from contextlib import closing, contextmanager
from itertools import chain

import httpx
import pytest
from fastapi import FastAPI

from aistudio_api.api import routes_operations
from aistudio_api.infrastructure.request_context import (
    RequestContext,
    register_request,
    unregister_request,
)
from aistudio_api.infrastructure.request_history import RequestHistory


@pytest.fixture
def history(tmp_path):
    with closing(RequestHistory(tmp_path / "requests.sqlite3")) as store:
        yield store


def _record(i: int, started_at: float, result: str = "success") -> dict[str, object]:
    return {
        "request_id": f"req_{i:03}",
        "started_at": started_at,
        "model": "m",
        "account_id": "a",
        "key_id": "k",
        "result": result,
        "status_code": 200 if result == "success" else 0,
        "protocol": "openai" if i % 2 else "gemini",
        "events": [{"n": i, "note": "测试"}],
    }


def _on_read_connection(history, monkeypatch, setup):
    original = history._connect

    @contextmanager
    def connect():
        with original() as db:
            setup(db)
            yield db

    monkeypatch.setattr(history, "_connect", connect)


async def test_dashboard_filtered_pages_match_complete_ordered_records(
    history, monkeypatch
):
    now = time.time()
    statuses = ("success", "timeout", "success", "running", "success", "error")
    records = [
        _record(i, now + i // 11, statuses[i % len(statuses)]) for i in range(135)
    ]
    for i, record in enumerate(records):
        record["model"] = ("m", "models/m", "", "other")[i % 4]
    records[134].update(usage={"total_tokens": 0}, attempts=[{}, {}], is_stream=True)
    records.append(_record(135, now + 12, "interrupted"))  # Entire group fits one page.
    records[-1]["model"] = "single"
    # Ties span page boundaries, and insertion order is not request ID order.
    for record in chain(records[1::2], records[::2]):
        history.insert(record)
    finished = [r for r in reversed(records) if r["result"] != "running"]
    success = [r for r in finished if r["result"] == "success"]
    model_matches = [r for r in finished if r["model"] in ("m", "models/m")]

    monkeypatch.setattr(routes_operations, "request_history", lambda: history)
    app = FastAPI()
    app.include_router(routes_operations.router)
    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app), base_url="http://test"
    ) as client:
        size = 5
        for filters, expected in [
            ({"result": "success"}, success),
            ({"result": "error"}, [r for r in finished if r["result"] == "error"]),
            ({"result": "interrupted"}, [records[-1]]),
            ({"result": "missing"}, []),
            ({"result": "running"}, []),
            ({"result": "failed"}, [r for r in finished if r["result"] != "success"]),
            (
                {"result": "success", "protocol": "openai"},
                [r for r in success if r["protocol"] == "openai"],
            ),
            ({"model": "m"}, model_matches),
            ({"model": "models/m"}, model_matches),
            ({"model": "__unknown__"}, [r for r in finished if r["model"] == ""]),
            ({"model": "single"}, [records[-1]]),
            ({"model": "missing"}, []),
            (
                {"model": "m", "result": "success"},
                [r for r in model_matches if r["result"] == "success"],
            ),
            ({}, finished),
        ]:
            for page in sorted({1, 2, 13, len(expected) // size + 1, 100}):
                page_items = expected[(page - 1) * size : page * size]
                response = await client.get(
                    "/api/requests",
                    params={"page": page, "page_size": size, **filters},
                )
                assert response.status_code == 200
                assert response.json() == {
                    "items": page_items,
                    "total": len(expected),
                    "page": page,
                    "page_size": size,
                }
                compact = await client.get(
                    "/api/requests",
                    params={
                        "page": page,
                        "page_size": size,
                        "summary": "true",
                        **filters,
                    },
                )
                assert compact.status_code == 200
                data = compact.json()
                assert data["total"] == len(expected)
                for item, record in zip(data["items"], page_items, strict=True):
                    assert item["request_id"] == record["request_id"]
                    assert item["model"] == record["model"]
                    assert set(item).isdisjoint({"attempts", "events", "usage"})
                    measured = item["request_id"] == "req_134"
                    assert item["attempt_count"] == (2 if measured else 0)
                    assert item["total_tokens"] == (0 if measured else None)
                    assert item["is_stream"] is measured


async def test_active_summary_keeps_counts_and_full_detail():
    context = RequestContext(
        "req_live_summary",
        category="model",
        usage={"total_tokens": 14},
        attempts=[{"account_id": "a"}],
        events=[{"stage": "received"}],
    )
    register_request(context)
    app = FastAPI()
    app.include_router(routes_operations.router)
    try:
        async with httpx.AsyncClient(
            transport=httpx.ASGITransport(app), base_url="http://test"
        ) as client:
            api = "/api/requests/active"
            summary = (
                (await client.get(f"{api}?summary=true")).raise_for_status().json()
            )
            full = (await client.get(api)).raise_for_status().json()

        item = next(
            it for it in summary["items"] if it["request_id"] == context.request_id
        )
        assert item["result"] == "running"
        assert (item["attempt_count"], item["total_tokens"]) == (1, 14)
        assert set(item).isdisjoint({"attempts", "events", "usage"})
        detail = next(
            it for it in full["items"] if it["request_id"] == context.request_id
        )
        assert detail["events"] == context.events
        assert detail["attempts"] == context.attempts
    finally:
        unregister_request(context.request_id)


@pytest.mark.parametrize(
    "filters",
    [
        {"result": "success"},
        {"model": "models/m"},
        {"account_id": "a"},
        {"account_id": "__unassigned__"},
        {"key_id": "k"},
        {"key_id": "__anonymous__"},
    ],
    ids=["result", "model", "account", "unassigned", "key", "anonymous"],
)
@pytest.mark.parametrize("summary", [False, True], ids=["full", "summary"])
def test_filtered_page_projects_only_returned_payloads(
    history, monkeypatch, filters, summary
):
    now = time.time()
    records = [_record(i, now + i // 7) for i in range(80)]
    for i, record in enumerate(records):
        if i % 2:
            record["account_id"] = record["key_id"] = ""
    for record in chain(records[1::2], records[::2]):
        history.insert(record)
    matches = records[::-1]
    for key in ("account_id", "key_id"):
        if key in filters:
            value = "" if filters[key].startswith("__") else filters[key]
            matches = [r for r in matches if r[key] == value]
    projected_ids = []

    def observe(request_id, payload):
        projected_ids.append(request_id)
        return payload

    def instrument(db):
        # The equivalent numeric sort key requires a sort even if SQLite
        # would normally choose an ordered scan. Observe rows, not plan text.
        db.create_function("observe", 2, observe)
        db.execute(
            "CREATE TEMP VIEW requests AS SELECT rowid AS rowid, request_id, "
            "started_at + 0 AS started_at, model, account_id, key_id, result, "
            "status_code, observe(request_id, payload) AS payload FROM main.requests"
        )

    _on_read_connection(history, monkeypatch, instrument)
    for page in (6, 30):
        expected = matches[(page - 1) * 5 : page * 5]
        ids = [record["request_id"] for record in expected]
        projected_ids.clear()
        data = history.query(**filters, page=page, page_size=5, summary=summary)
        assert [item["request_id"] for item in data["items"]] == ids
        assert data["total"] == len(matches)
        assert set(projected_ids) == set(ids)
        if not summary:
            assert data["items"] == expected
            assert len(projected_ids) == len(expected)


@pytest.mark.parametrize(
    "filters", [{"result": "success"}, {"model": "m"}], ids=["result", "model"]
)
def test_commit_between_count_and_page_does_not_shift_the_current_page(
    history, monkeypatch, filters
):
    now = time.time()
    records = [_record(i, now) for i in range(9)]
    for record in records:
        history.insert(record)
    added = _record(9, now + 1)
    after_count = inserted = False

    with closing(RequestHistory(history.path)) as writer:

        def trace(sql):
            nonlocal after_count, inserted
            if after_count:
                # This is a separate WAL connection. The count has been fetched;
                # commit just before the reader executes its next statement.
                after_count = False
                writer.insert(added)
                inserted = True
            elif not inserted and sql.startswith("SELECT COUNT("):
                after_count = True

        _on_read_connection(
            history, monkeypatch, lambda db: db.set_trace_callback(trace)
        )
        before = history.query(**filters, page=2, page_size=3)
        assert inserted
        assert (before["total"], before["items"]) == (9, records[5:2:-1])
        after = history.query(**filters, page=2, page_size=3)
        assert (after["total"], after["items"]) == (10, records[6:3:-1])


def _dominant_result_history(history, other_count):
    now = time.time()
    # Even the nonmatches are newer than every match. Tied timestamps and
    # shuffled insertion order make request_id the necessary second sort key.
    statuses = ["stratus"] * 102 + [
        ("error", "running", "timeout")[i % 3] for i in range(other_count)
    ]
    records = [_record(i, now + i // 9, status) for i, status in enumerate(statuses)]
    for record in chain(records[1::2], records[::2]):
        history.insert(record)
    return records


@pytest.mark.parametrize(
    ("other_count", "result", "page", "probe", "ordered_scan"),
    [
        (6, "stratus", 3, True, True),  # 6 page entries + 6 nonmatches == 102 // 8.
        (7, "stratus", 3, True, False),  # Running rows also consume the budget.
        (0, "stratus", 6, True, True),  # Zero budget, no nonmatches.
        (0, "stratus", 7, False, False),  # Too deep before probing.
        (60, "timeout", 1, True, False),  # Rare result, but enough matches to probe.
    ],
)
async def test_dashboard_exact_result_plan_bound(
    history, monkeypatch, other_count, result, page, probe, ordered_scan
):
    records = _dominant_result_history(history, other_count)
    matches = [row for row in reversed(records) if row["result"] == result]
    statements = []
    _on_read_connection(
        history, monkeypatch, lambda db: db.set_trace_callback(statements.append)
    )
    monkeypatch.setattr(routes_operations, "request_history", lambda: history)
    app = FastAPI()
    app.include_router(routes_operations.router)
    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app), base_url="http://test"
    ) as client:
        response = await client.get(
            "/api/requests", params={"page": page, "page_size": 2, "result": result}
        )

    assert response.status_code == 200
    assert response.json() == {
        "items": matches[(page - 1) * 2 : page * 2],
        "total": len(matches),
        "page": page,
        "page_size": 2,
    }
    assert statements[1].startswith("SELECT COUNT(*)")
    assert any(sql.startswith("SELECT 1 ") for sql in statements) == probe
    prefix = "SELECT payload " if ordered_scan else "SELECT r.payload "
    assert statements[-2].startswith(prefix)


@pytest.mark.parametrize("write_before", ["SELECT 1 ", "SELECT payload "])
def test_dominance_probe_and_page_share_count_snapshot(
    history, monkeypatch, write_before
):
    records = _dominant_result_history(history, 6)
    matches = [row for row in reversed(records) if row["result"] == "stratus"]
    added = _record(110, time.time() + 100, "stratus")
    wrote = False
    statements = []
    with closing(RequestHistory(history.path)) as writer:

        def trace(sql):
            nonlocal wrote
            statements.append(sql)
            if not wrote and sql.startswith(write_before):
                # These commits both break the bound and shift the expected page.
                writer.insert(_record(109, time.time() + 100, "timeout"))
                writer.insert(added)
                wrote = True

        _on_read_connection(
            history, monkeypatch, lambda db: db.set_trace_callback(trace)
        )
        query = {"page": 3, "page_size": 2, "result": "stratus"}
        before = history.query(**query)
        assert wrote
        assert statements[0] == "BEGIN DEFERRED" and statements[-1] == "COMMIT"
        assert statements[-2].startswith("SELECT payload ")
        assert (before["total"], before["items"]) == (len(matches), matches[4:6])
        matches.insert(0, added)
        after = history.query(**query)
        assert statements[-2].startswith("SELECT r.payload ")
        assert (after["total"], after["items"]) == (len(matches), matches[4:6])
