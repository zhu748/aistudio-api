"""Append order, not subscriber delivery order, separates log history from live SSE."""

import asyncio
import json
import logging
import threading
from collections import deque
from collections.abc import Awaitable, Callable
from datetime import datetime

import pytest
from fastapi import FastAPI
from starlette.types import Message, Scope

from aistudio_api.api.routes_logs import protected_router
from aistudio_api.infrastructure.utils import logger as store


@pytest.fixture(autouse=True)
def _isolated_ring(monkeypatch):
    monkeypatch.setattr(store, "_log_ring", deque(maxlen=4))
    monkeypatch.setattr(store, "_LOG_RING_CAPACITY", 4)

    class Clock:
        @staticmethod
        def now():
            return datetime(2020, 1, 1)

    # Several distinct appends below are deliberately identical *on the wire*.
    monkeypatch.setattr(store, "datetime", Clock)


def _producer():
    source = logging.Logger("synthetic.handoff")
    source.addHandler(store.RingBufferHandler())

    def emit(message: str, *, category: str = "model", stamp: int = 1000) -> None:
        record = source.makeRecord(
            source.name,
            logging.WARNING,
            "",
            0,
            message,
            (),
            None,
            extra={"category": category},
        )
        record.created = stamp
        source.handle(record)

    return emit


async def _stream(
    before_snapshot: Callable[[], Awaitable[None]],
    after_backlog: Callable[[], Awaitable[None]],
):
    """Run the actual HTTP route with a slow ready send and a real disconnect."""
    app = FastAPI()
    app.include_router(protected_router)
    scope: Scope = {
        "type": "http",
        "asgi": {"version": "3.0", "spec_version": "2.4"},
        "http_version": "1.1",
        "scheme": "http",
        "method": "GET",
        "path": "/api/logs/stream",
        "root_path": "",
        "headers": [],
        "query_string": b"level=WARNING&limit=1&category=model",
    }
    waiting_for_live = asyncio.Event()
    done = asyncio.Event()
    events = []

    async def receive() -> Message:
        # The route polls the socket only after sending snapshot and backlog.
        waiting_for_live.set()
        await done.wait()
        return {"type": "http.disconnect"}

    async def send(message: Message) -> None:
        if message["type"] == "http.response.start":
            assert message["status"] == 200
        elif body := message.get("body"):
            kind, data = body.decode().strip().split("\ndata: ")
            kind = kind.removeprefix("event: ")
            payload = json.loads(data)
            events.append((kind, payload))
            if kind == "ready":
                await before_snapshot()
            elif kind == "log" and payload["message"] == "end":
                done.set()

    async def publish() -> None:
        await waiting_for_live.wait()
        await after_backlog()
        _producer()("end", stamp=1)

    subscribers = store.get_log_subscriber_count()
    async with asyncio.timeout(5), asyncio.TaskGroup() as group:
        group.create_task(app(scope, receive, send))
        group.create_task(publish())
    assert store.get_log_subscriber_count() == subscribers
    assert [kind for kind, _ in events[:2]] == ["ready", "snapshot"]
    assert all(kind == "log" for kind, _ in events[2:])
    snapshot = events[1][1]
    assert snapshot["count"] == len(snapshot["logs"])
    return snapshot["logs"], [row for _, row in events[2:]]


@pytest.mark.parametrize(
    "history", ["limited", "filtered", "cleared", "evicted", "empty"]
)
async def test_snapshot_limit_covers_all_prior_appends(history):
    emit = _producer()

    async def before() -> None:
        if history == "limited":
            emit("too early")
            emit("same")
            emit("ineligible tail", category="system")
        elif history == "filtered":
            emit("ineligible", category="system")
        elif history == "cleared":
            emit("removed")
            store.clear_recent_logs()
        elif history == "evicted":
            emit("evicted")
            for _ in range(store.get_log_buffer_stats()["capacity"]):
                emit("ineligible", category="system")
        else:
            store.clear_recent_logs()  # Nothing in the ring at the cut.

    async def after() -> None:
        store.clear_recent_logs()  # Must not rewind a connection's append sequence.
        emit("same")
        emit("not live", category="system")

    snapshot, live = await _stream(before, after)
    assert [row["message"] for row in snapshot] == (
        ["same"] if history == "limited" else []
    )
    assert [row["message"] for row in live] == ["same", "end"]
    assert live[-1]["ts_ms"] < live[0]["ts_ms"]
    if history == "limited":
        assert snapshot == [live[0]]


async def test_late_publication_uses_fixed_cut_not_last_delivered_sequence():
    # Independent handlers can append while another is delivering to a slow
    # subscriber. Completion order deliberately differs from append order.
    emit = _producer()
    loop = asyncio.get_running_loop()
    entered = {name: asyncio.Event() for name in ("in snapshot", "slow live")}
    release = {name: threading.Event() for name in entered}
    workers = []

    def stopper(entry: dict[str, object]) -> None:
        label = str(entry["message"])
        if label in entered:
            loop.call_soon_threadsafe(entered[label].set)
            release[label].wait()  # The test's finally block also releases both.

    async def stall(label: str) -> None:
        workers.append(asyncio.create_task(asyncio.to_thread(_producer(), label)))
        await entered[label].wait()

    async def before() -> None:
        await stall("in snapshot")

    async def after() -> None:
        await stall("slow live")
        emit("fast live")  # Later append delivered first.
        release["in snapshot"].set()
        await workers[0]  # Old callback arrives *after* snapshot and backlog.
        release["slow live"].set()
        await workers[1]  # This earlier live append must still be sent.

    handle = store.subscribe_log_entries(stopper)
    try:
        snapshot, live = await _stream(before, after)
    finally:
        for gate in release.values():
            gate.set()
        await asyncio.gather(*workers)
        store.unsubscribe_log_entries(handle)
    assert [row["message"] for row in snapshot] == ["in snapshot"]
    assert [row["message"] for row in live] == ["fast live", "slow live", "end"]
