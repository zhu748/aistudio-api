"""Abandoning a history download stops preparation, not just the response send."""

import asyncio
import json
import logging
import sqlite3
import threading
from contextlib import closing, contextmanager
from types import SimpleNamespace

import pytest
from starlette.types import Message
from test_responses_scope_lifetime import _InMemoryTransport
from uvicorn import Config
from uvicorn.protocols.http.h11_impl import H11Protocol
from uvicorn.server import ServerState

from aistudio_api.api import routes_operations
from aistudio_api.api.app import app
from aistudio_api.infrastructure import request_history

_URL = "/api/requests/export"
_SCOPE = {"type": "http", "method": "GET", "http_version": "1.1", "headers": []}


@pytest.fixture
def store(monkeypatch, tmp_path):
    with closing(request_history.RequestHistory(tmp_path / "history.db")) as history:
        with history._connect() as db:
            db.executemany(
                "INSERT INTO requests VALUES (?, ?, 'm', 'a', 'k', 'success', 200, ?)",
                (
                    (str(i), i, json.dumps({"row": i, "protocol": "local"}))
                    for i in range(2048)
                ),
            )
        monkeypatch.setattr(routes_operations, "request_history", lambda: history)
        yield history


class _Gate:
    def __init__(self):
        self.loop = asyncio.get_running_loop()
        self.entered = asyncio.Event()
        self.resume = threading.Event()

    def pause(self):
        self.loop.call_soon_threadsafe(self.entered.set)
        assert self.resume.wait(5), "test never released the export worker"


@contextmanager
def _peer(url, *, lose_on_headers=False, framing=b"", on_receive=None):
    """Drive the real production stack and H11Protocol without an open socket."""
    sent = []

    async def tapped(scope, receive, send):
        receiving = False

        async def checked_receive():
            nonlocal receiving
            assert not receiving, "two consumers on the server's receive channel"
            receiving = True
            if on_receive is not None:
                on_receive()
            try:
                return await receive()
            finally:
                receiving = False

        async def checked_send(message):
            sent.append(message["type"])
            await send(message)
            if lose_on_headers and message["type"] == "http.response.start":
                protocol.connection_lost(None)
                await asyncio.sleep(0)

        await app(scope, checked_receive, checked_send)

    server = ServerState()
    protocol = H11Protocol(
        Config(
            tapped,
            http="h11",
            ws="none",
            lifespan="off",
            access_log=False,
            proxy_headers=False,
            log_config=None,
        ),
        server,
        {},
        _loop=asyncio.get_running_loop(),
    )
    transport = _InMemoryTransport(lambda _: None)
    protocol.connection_made(transport)
    try:
        protocol.data_received(
            f"GET {url} HTTP/1.1\r\nHost: fixture\r\n".encode() + framing + b"\r\n"
        )
        yield protocol, next(iter(server.tasks)), sent, transport.output
    finally:
        transport.close()
        if not protocol.cycle.disconnected:
            protocol.connection_lost(None)


@pytest.fixture
def spools(monkeypatch):
    opened = []
    factory = request_history.tempfile.TemporaryFile

    def track(*args, **kwargs):
        result = factory(*args, **kwargs)
        opened.append(result)
        return result

    monkeypatch.setattr(request_history.tempfile, "TemporaryFile", track)
    return opened


@pytest.mark.parametrize("phase", ["row", "no_match_sql", "post_cap_count"])
async def test_closed_h11_peer_stops_preparation(
    store, spools, monkeypatch, caplog, phase
):
    for name in ("aistudio.requests", "uvicorn.error"):
        monkeypatch.setattr(logging.getLogger(name), "handlers", [caplog.handler])
    gate = _Gate()
    flags, stopped, decoded = [], [], []
    prepare = store.export
    connect = store._connect
    if phase == "post_cap_count":
        monkeypatch.setattr(request_history.settings, "history_export_max_bytes", 180)

    def track(filters, items_only, stop):
        flags.append(stop)
        try:
            return prepare(filters, items_only, stop)
        except request_history.HistoryExportStopped as exc:
            stopped.append(exc.__cause__)
            raise

    def decode(raw):
        decoded.append(raw)
        if phase == "row" and len(decoded) == 2:
            gate.pause()
        return json.loads(raw)

    @contextmanager
    def traced_connect():
        with connect() as db:

            def trace(sql):
                if (
                    phase == "no_match_sql" and sql.startswith("SELECT payload FROM")
                ) or (
                    phase == "post_cap_count"
                    and sql.startswith("SELECT COUNT(*) FROM requests WHERE")
                ):
                    gate.pause()

            db.set_trace_callback(trace)
            yield db

    monkeypatch.setattr(store, "export", track)
    monkeypatch.setattr(store, "_connect", traced_connect)
    monkeypatch.setattr(
        request_history, "json", SimpleNamespace(loads=decode, dumps=json.dumps)
    )
    query = {
        "row": "?items_only=true",
        "no_match_sql": "?search=absent",
        "post_cap_count": "?protocol=local",
    }[phase]
    with _peer(_URL + query) as (protocol, first, sent, wire):
        try:
            await asyncio.wait_for(gate.entered.wait(), 5)
            protocol.connection_lost(None)  # Uvicorn itself emits http.disconnect.
            assert await asyncio.to_thread(flags[0].wait, 5)
            with _peer(_URL) as (_, busy, _, busy_wire):
                await asyncio.wait_for(busy, 5)
                assert busy_wire.startswith(b"HTTP/1.1 429")
                assert b"retry-after: 1\r\n" in busy_wire.lower()
        finally:
            gate.resume.set()
        await asyncio.wait_for(first, 5)
        assert sent == [] and not wire
    assert len(spools) == 1 and spools[0].closed
    if phase == "row":
        assert len(decoded) == 2 and stopped == [None]
    else:
        assert len(decoded) == (2 if phase == "post_cap_count" else 0)
        assert len(stopped) == 1 and isinstance(stopped[0], sqlite3.OperationalError)
        assert stopped[0].sqlite_errorcode == sqlite3.SQLITE_INTERRUPT
    with _peer(_URL + "?key_id=absent&items_only=true") as (_, retry, _, retry_wire):
        await asyncio.wait_for(retry, 5)
        assert retry_wire.startswith(b"HTTP/1.1 200") and retry_wire.endswith(b"[]")
    assert not [r for r in caplog.records if r.levelno >= logging.ERROR]


async def test_disconnect_after_headers_leaves_stream_in_charge(store, spools):
    with _peer(_URL, lose_on_headers=True) as (_, task, sent, wire):
        await asyncio.wait_for(task, 5)
        assert sent.count("http.response.start") == 1
        assert wire.startswith(b"HTTP/1.1 200") and wire.endswith(b"\r\n\r\n")
    assert len(spools) == 1 and spools[0].closed


@pytest.mark.parametrize("phase", ["before_prepare", "file_ready"])
@pytest.mark.parametrize("http_version", ["1.1", "2"])
async def test_repeated_host_cancellation_joins_worker_before_releasing_slot(
    store, spools, monkeypatch, phase, http_version
):
    gate = _Gate()
    prepare = store.export
    flags = []
    receiver_finished = asyncio.Event()

    def paused(filters, items_only, stop):
        flags.append(stop)
        if phase == "before_prepare":
            gate.pause()
        result = prepare(filters, items_only, stop)
        if phase == "file_ready":
            gate.pause()
        return result

    async def receive() -> Message:
        try:
            return await asyncio.Future[Message]()
        finally:
            receiver_finished.set()

    async def send(_message):
        pytest.fail("cancelled request tried to send a response")

    monkeypatch.setattr(store, "export", paused)
    response = routes_operations._HistoryExportResponse(
        request_history.RequestHistoryFilters(key_id="absent"), True
    )
    scope = {**_SCOPE, "http_version": http_version}
    task = asyncio.create_task(response(scope, receive, send))
    try:
        await asyncio.wait_for(gate.entered.wait(), 5)
        task.cancel()
        assert await asyncio.to_thread(flags[0].wait, 5)
        task.cancel()
        await asyncio.sleep(0)
        assert not task.done()
        assert routes_operations._history_export_slot.borrowed_tokens == 1
    finally:
        gate.resume.set()
    with pytest.raises(asyncio.CancelledError):
        await asyncio.wait_for(task, 5)
    # Unframed HTTP/2 may still carry DATA; it does not start a receive.
    assert receiver_finished.is_set() == (http_version == "1.1")
    assert len(spools) == int(phase == "file_ready") and all(f.closed for f in spools)
    assert routes_operations._history_export_slot.borrowed_tokens == 0


@pytest.mark.parametrize(
    "failure", ["other_error", "external_interrupt", "coincident_interrupt"]
)
def test_database_errors_are_not_assumed_to_be_owner_cancellation(
    store, spools, monkeypatch, failure
):
    stop = threading.Event()

    def fault(cursor, *_args):
        if failure != "external_interrupt":
            stop.set()
        if failure != "other_error":
            cursor.connection.set_progress_handler(lambda: 1, 1)
            cursor.execute("SELECT count(*) FROM requests")
        else:
            cursor.execute("SELECT missing_column FROM requests")

    monkeypatch.setattr(request_history, "_sparse_export_rowids", fault)
    with pytest.raises(sqlite3.OperationalError) as error:
        store.export(request_history.RequestHistoryFilters(), True, stop)
    assert error.value.sqlite_errorcode == (
        sqlite3.SQLITE_ERROR if failure == "other_error" else sqlite3.SQLITE_INTERRUPT
    )
    assert len(spools) == 1 and spools[0].closed


@pytest.mark.parametrize(
    "peer_ended", ["disconnect", "receive_error", "receive_cancel"]
)
async def test_preparation_does_not_hide_unrelated_worker_or_receive_errors(
    store, spools, monkeypatch, peer_ended
):
    gate = _Gate()
    flags = []
    prepare = store.export

    async def receive():
        await gate.entered.wait()
        if peer_ended == "receive_error":
            raise ValueError("fixture receive failed")
        if peer_ended == "receive_cancel":
            raise asyncio.CancelledError
        return {"type": "http.disconnect"}

    async def send(_message):
        pytest.fail("response started after the receive channel ended")

    def worker(filters, items_only, stop):
        flags.append(stop)
        result = prepare(filters, items_only, stop)
        gate.pause()
        if peer_ended == "disconnect":
            result.file.close()
            raise ValueError("fixture worker failed")
        return result

    monkeypatch.setattr(store, "export", worker)
    response = routes_operations._HistoryExportResponse(
        request_history.RequestHistoryFilters(key_id="absent"), True
    )
    task = asyncio.create_task(response(_SCOPE, receive, send))
    try:
        await asyncio.wait_for(gate.entered.wait(), 5)
        assert await asyncio.to_thread(flags[0].wait, 5)
    finally:
        gate.resume.set()
    if peer_ended == "receive_cancel":
        with pytest.raises(asyncio.CancelledError):
            await asyncio.wait_for(task, 5)
    else:
        expected = "receive" if peer_ended == "receive_error" else "worker"
        with pytest.raises(ValueError, match=f"fixture {expected} failed"):
            await asyncio.wait_for(task, 5)
    assert len(spools) == 1 and spools[0].closed
    assert routes_operations._history_export_slot.borrowed_tokens == 0


@pytest.mark.parametrize(
    ("framing", "body"),
    [
        (b"Expect: 100-continue\r\n", b""),
        (b"Expect: 100-continue\r\nContent-Length: 0\r\n", b""),
        (b"Expect: 100-continue\r\nContent-Length: 4\r\n", b"data"),
        (b"Content-Length: 4\r\n", b"data"),
        (b"Transfer-Encoding: chunked\r\n", b"4\r\ndata\r\n0\r\n\r\n"),
    ],
)
async def test_framed_get_is_not_solicited_while_spooling(
    store, monkeypatch, framing, body
):
    gate = _Gate()
    prepare = store.export
    reads = []

    def paused(*args):
        gate.pause()
        return prepare(*args)

    monkeypatch.setattr(store, "export", paused)
    with _peer(
        _URL + "?key_id=absent&items_only=true",
        framing=framing,
        on_receive=lambda: reads.append(True),
    ) as (protocol, task, _, wire):
        try:
            await asyncio.wait_for(gate.entered.wait(), 5)
            with _peer(_URL) as (_, busy, _, busy_wire):
                await asyncio.wait_for(busy, 5)
                assert busy_wire.startswith(b"HTTP/1.1 429")
            # Even with an open body and Uvicorn ready to send 100 Continue,
            # the first real receive belongs to streaming, not preparation.
            assert not reads and not wire
            if body:
                protocol.data_received(body)
        finally:
            gate.resume.set()
        await asyncio.wait_for(task, 5)
    assert b"HTTP/1.1 200 OK\r\n" in wire and wire.endswith(b"[]")
