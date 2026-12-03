"""The Requests keyword is a literal substring in lists, counts and downloads."""

from __future__ import annotations

import time
from contextlib import closing

import httpx
import pytest
from fastapi import FastAPI

from aistudio_api.api import routes_operations
from aistudio_api.infrastructure.request_history import RequestHistory, settings

_FIELDS = ("request_id", "model", "account_id", "account_name", "key_id")


@pytest.mark.parametrize(
    ("term", "lookalikes"),
    [
        ("team_blue", ["team-blue", "teamXblue"]),
        ("98%", ["98th", "98"]),
        ("rate!%_ok", ["rate%_ok", "rate!99-ok", "rate!%Xok"]),
        (r"ab\_%", [r"ab\x%", r"ab\_pct", "ab_%"]),
        ("regular", ["reglar"]),
    ],
)
async def test_literal_search_across_fields_and_export_count(
    tmp_path, monkeypatch, term, lookalikes
):
    now = time.time()
    matches = []
    with closing(RequestHistory(tmp_path / "history.sqlite3")) as history:
        for index, field in enumerate(_FIELDS):
            for number, token in enumerate([term, *lookalikes]):
                record = {
                    "request_id": f"row-{index}-{number}",
                    "started_at": now + index,
                    "model": "",
                    "account_id": "",
                    "account_name": "",
                    "key_id": "",
                    "result": "success",
                    "status_code": 200,
                }
                record[field] = f"prefix-{token.upper()}-suffix"
                history.insert(record)
                if number == 0:
                    matches.insert(0, record["request_id"])
        monkeypatch.setattr(routes_operations, "request_history", lambda: history)
        app = FastAPI()
        app.include_router(routes_operations.router)
        async with httpx.AsyncClient(
            transport=httpx.ASGITransport(app=app), base_url="http://test"
        ) as client:
            for summary in (False, True):
                for page in (1, 2, 4):
                    response = await client.get(
                        "/api/requests",
                        params={
                            "search": term,
                            "summary": summary,
                            "page": page,
                            "page_size": 2,
                        },
                    )
                    assert response.status_code == 200
                    body = response.json()
                    assert body["total"] == len(matches)
                    assert [row["request_id"] for row in body["items"]] == matches[
                        (page - 1) * 2 : page * 2
                    ]

            for cap in (None, 1):
                if cap is not None:
                    # No row fits: total must now come from the separate COUNT.
                    monkeypatch.setattr(settings, "history_export_max_bytes", cap)
                for items_only in (False, True):
                    response = await client.get(
                        "/api/requests/export",
                        params={"search": term, "items_only": items_only},
                    )
                    assert response.status_code == 200
                    body = response.json()
                    rows = body if items_only else body["items"]
                    if not items_only:
                        assert body["total"] == len(matches)
                    assert [row["request_id"] for row in rows] == (
                        matches if cap is None else []
                    )
                    assert int(response.headers["X-AIStudio-Export-Count"]) == len(rows)
                    assert int(response.headers["X-AIStudio-Export-Total"]) == len(
                        matches
                    )
