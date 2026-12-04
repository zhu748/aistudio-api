"""Inert ASGI transport around production admission, timeouts and SQLite history."""

from __future__ import annotations

import asyncio
import logging
from types import SimpleNamespace
from uuid import uuid4

import httpx
import pytest
from fastapi import Depends, FastAPI
from starlette.requests import Request

from aistudio_api import config
from aistudio_api.api import dependencies, request_middleware, request_resume
from aistudio_api.api.request_middleware import RequestMiddleware
from aistudio_api.api.request_resume import ResumeRegistry, activate_resume
from aistudio_api.infrastructure.request_context import current_request
from aistudio_api.infrastructure.request_history import RequestHistory
from aistudio_api.infrastructure.request_memory import current_request_memory

POST = "/v1/chat/completions"
ATTACH = "/v1/request-resume"
BODY = {"type": "http.request", "body": b"{}"}
END = {"type": "http.disconnect"}


class Connection:
    def __init__(
        self,
        app,
        key,
        *,
        method="POST",
        query=b"",
        owner=b"owner",
        body=BODY,
        fail=False,
        sink=None,
    ):
        self.input = asyncio.Queue()
        self.output = []
        if body is not None:
            self.input.put_nowait(
                {"type": "http.request", "body": b""}
                if method != "POST" and body is BODY
                else body
            )
        self.head = asyncio.Event()
        self.scope = {
            "type": "http",
            "method": method,
            "path": POST if method == "POST" else ATTACH,
            "query_string": query,
            "headers": [
                *([(b"x-aistudio-run-key", key)] if key is not None else []),
                (b"authorization", b"Bearer " + owner),
                *([(b"content-type", b"application/json")] if method == "POST" else []),
            ],
        }

        async def send(message):
            if fail:
                raise OSError("test socket closed")
            if sink is not None:
                await sink(message)
            self.output.append(message)
            if message["type"] == "http.response.start":
                self.head.set()

        self.task = asyncio.create_task(app(self.scope, self.input.get, send))

    @property
    def status(self):
        return self.output[0]["status"]

    @property
    def body(self):
        return b"".join(m.get("body", b"") for m in self.output)

    async def close(self):
        self.input.put_nowait(END)
        await self.task


@pytest.fixture
async def harness(monkeypatch, tmp_path):
    started = asyncio.Event()
    release = asyncio.Event()
    finalized = asyncio.Event()
    calls = []
    clock = [1000.0]
    grace = [30]
    history = RequestHistory(tmp_path / "requests.sqlite3")
    registry = ResumeRegistry(now=lambda: clock[0])
    monkeypatch.setattr(config, "get_disconnect_grace_seconds", lambda: grace[0])
    monkeypatch.setattr(config.settings, "request_history", True)
    monkeypatch.setattr(config.settings, "request_timeout", 2)
    monkeypatch.setattr(config.settings, "max_concurrent_requests", 1)
    monkeypatch.setattr(
        dependencies, "_all_configured_api_keys", lambda: frozenset({"owner", "other"})
    )
    monkeypatch.setattr(request_middleware, "request_history", lambda: history)
    monkeypatch.setattr(request_resume, "request_history", lambda: history)
    scenario = SimpleNamespace(early_head=False, stream=False, activate_after=None)
    uploaded = asyncio.Event()

    async def endpoint(scope, receive, send):
        await Request(scope, receive).body()
        uploaded.set()
        if scenario.activate_after is not None:
            await scenario.activate_after.wait()
        activate_resume(Request(scope))
        context = current_request.get()
        assert context is not None
        calls.append(context.request_id)
        started.set()

        async def head():
            mime = b"text/event-stream" if scenario.stream else b"application/json"
            await send(
                {
                    "type": "http.response.start",
                    "status": 200,
                    "headers": [(b"content-type", mime)],
                }
            )

        try:
            if scenario.early_head:
                await head()
            await release.wait()
            assert current_request.get() is context
            assert current_request_memory.get() is not None
            if not scenario.early_head:
                await head()
            await send(
                {
                    "type": "http.response.body",
                    "body": b"data: [DONE]\n\n" if scenario.stream else b'{"ok":true}',
                }
            )
        finally:
            finalized.set()

    app = RequestMiddleware(endpoint, resume_registry=registry)
    harness = SimpleNamespace(
        app=app,
        scenario=scenario,
        history=history,
        registry=registry,
        clock=clock,
        grace=grace,
        started=started,
        uploaded=uploaded,
        release=release,
        finalized=finalized,
        calls=calls,
        key=str(uuid4()).encode(),
    )
    try:
        yield harness
    finally:
        release.set()
        await registry.drain()
        history.close()


async def _row(h, result):
    async with asyncio.timeout(1):
        while True:
            row = h.history.get(h.calls[0])
            if row and row["result"] == result:
                return row
            await asyncio.sleep(0.001)


async def test_detached_slot_and_receipts_are_owned_by_one_producer(harness, caplog):
    h = harness
    first = Connection(h.app, h.key)
    await h.started.wait()
    await first.close()
    assert h.app.active == 1 and not h.finalized.is_set()
    assert (await _row(h, "running"))["status_code"] == 0

    denied = Connection(h.app, str(uuid4()).encode())
    await denied.task
    assert denied.status == 429
    for owner, method, query, expected in (
        (b"other", "GET", b"after=0", 404),
        (b"owner", "POST", b"", 409),
        (b"owner", "GET", b"after=00", 400),
        (b"owner", "GET", b"after=0&after=0", 400),
    ):
        probe = Connection(h.app, h.key, method=method, owner=owner, query=query)
        await probe.task
        assert probe.status == expected

    h.grace[0] = 0  # Old snapshot survives a settings edit.
    caplog.set_level(logging.INFO, request_middleware.logger.name)
    h.release.set()
    record = await _row(h, "awaiting_delivery")
    async with asyncio.timeout(1):
        while h.app.active:
            await asyncio.sleep(0.001)
    request_id = h.calls[0]
    (primary,) = (
        entry.getMessage()
        for entry in caplog.records
        if f"request_id={request_id}" in entry.getMessage()
        and "result=" in entry.getMessage()
    )
    assert "physical_status=not_sent" in primary and " -> 200 " not in primary
    assert " result=awaiting_delivery " in primary
    assert " producer_result=success delivery_state=awaiting_delivery " in primary
    (timeline,) = (
        event["message"] for event in record["events"] if event["stage"] == "finished"
    )
    assert timeline == "生产结束 · 生产结果=success · 下行状态=awaiting_delivery"
    assert record["producer_result"] == "success"
    assert record["status_code"] == 0 and record["first_byte_ms"] is None
    h.history.clear()
    attach = Connection(h.app, h.key, method="GET")
    await attach.task
    assert attach.status == 200 and attach.body == b'{"ok":true}'
    # A late receipt never re-inserts a manually removed history row.
    await h.registry.drain()
    assert h.history.get(h.calls[0]) is None
    assert len(h.calls) == 1 and h.app.active == 0 and h.app.memory_budget.used == 0
    assert h.registry.bytes == 0


async def test_cursor_at_eof_is_not_a_delivery_receipt(harness):
    h = harness
    h.scenario.stream = True
    post = Connection(h.app, h.key)
    await h.started.wait()
    await post.close()
    h.release.set()
    assert (await _row(h, "awaiting_delivery"))["status_code"] == 0
    no_data = Connection(h.app, h.key, method="GET", query=b"after=1")
    await no_data.task
    assert no_data.status == 200 and no_data.body == b""
    record = await _row(h, "awaiting_delivery")
    assert record["first_byte_ms"] is None
    payload = Connection(h.app, h.key, method="GET", query=b"after=0")
    await payload.task
    assert payload.body == b"data: [DONE]\n\n"
    record = await _row(h, "success")
    assert record["delivery_state"] == "delivered" and record["status_code"] == 200
    assert record["first_byte_ms"] is not None


async def test_expiry_is_exact_and_cannot_restart_a_run(harness):
    h = harness
    post = Connection(h.app, h.key)
    await h.started.wait()
    await post.close()
    h.clock[0] += 30
    expired = Connection(h.app, h.key, method="GET")
    await expired.task
    assert expired.status == 410
    await h.finalized.wait()
    record = await _row(h, "cancelled")
    assert record["delivery_state"] == "expired"
    retry = Connection(h.app, h.key)
    await retry.task
    assert retry.status == 410 and len(h.calls) == 1
    assert h.registry.bytes == 0


async def test_takeover_fences_old_socket_and_rearms_grace(harness):
    h = harness
    h.scenario.early_head = True
    h.registry.now = asyncio.get_running_loop().time
    h.grace[0] = 1
    async with asyncio.timeout(2):
        first = Connection(h.app, h.key)
        await first.head.wait()
        for query, status in ((b"after=0", 409), (b"after=1&replace=1", 400)):
            denied = Connection(h.app, h.key, method="GET", query=query)
            await denied.task
            assert denied.status == status and not first.task.done()

        second = Connection(h.app, h.key, method="GET", query=b"after=0&replace=1")
        await second.head.wait()
        with pytest.raises(OSError, match="attachment replaced"):
            await first.task
        assert len(h.calls) == 1 and not h.finalized.is_set()
        for socket in (first, second):
            assert (
                dict(socket.output[0]["headers"])[b"x-request-id"].decode()
                == h.calls[0]
            )
        (run,) = h.registry.runs.values()
        producer = run.task
        assert producer is not None
        await second.close()
        assert h.app.active == 1
        await h.finalized.wait()  # The timer cancels without any further requests.
        with pytest.raises(asyncio.CancelledError):
            await producer
        row = await _row(h, "cancelled")
    assert row["error"] == "Reconnect grace period elapsed"
    assert h.app.active == 0 and h.registry.bytes == 0


async def test_cancel_is_keyed_and_stops_generation_before_grace(harness):
    h = harness
    initial = Connection(h.app, h.key)
    async with asyncio.timeout(1):
        await h.started.wait()
        other = Connection(h.app, h.key, method="DELETE", owner=b"other")
        await other.task
        assert other.status == 404 and not h.finalized.is_set()

        for _ in range(2):
            cancel = Connection(h.app, h.key, method="DELETE")
            await cancel.task
            assert cancel.status == 204
        await initial.task
        assert initial.status == 410
        row = await _row(h, "cancelled")
        retry = Connection(h.app, h.key)
        await retry.task
    assert row["error"] == "Cancelled by client"
    assert retry.status == 410 and len(h.calls) == 1
    assert h.app.active == 0 and h.app.memory_budget.used == 0


async def test_disconnect_releases_attachment_before_stalled_write_finishes(harness):
    h = harness
    h.scenario.early_head = True
    writing, interrupted, unblock = asyncio.Event(), asyncio.Event(), asyncio.Event()

    async def sink(_message):
        writing.set()
        try:
            await unblock.wait()
        except asyncio.CancelledError:
            interrupted.set()
            await unblock.wait()

    first = Connection(h.app, h.key, sink=sink)
    try:
        async with asyncio.timeout(1):
            await writing.wait()
            first.input.put_nowait(END)
            await interrupted.wait()
            assert not first.task.done()
            second = Connection(h.app, h.key, method="GET")
            await second.head.wait()
            h.release.set()
            await second.task
            assert second.status == 200 and second.body == b'{"ok":true}'
    finally:
        unblock.set()
        await first.task
    assert len(h.calls) == 1
    assert (await _row(h, "success"))["delivery_state"] == "delivered"


async def test_disconnect_between_upload_and_validation_can_resume(harness):
    h = harness
    h.scenario.activate_after = asyncio.Event()
    async with asyncio.timeout(1):
        first = Connection(h.app, h.key)
        await h.uploaded.wait()
        await first.close()
        pending = Connection(h.app, h.key, method="GET")
        await pending.task
        assert pending.status == 409 and b"run_pending" in pending.body
        h.scenario.activate_after.set()
        await h.started.wait()
        h.release.set()
        second = Connection(h.app, h.key, method="GET")
        await second.task
    assert second.status == 200 and second.body == b'{"ok":true}'
    assert len(h.calls) == 1


async def test_zero_grace_cancels_and_still_rejects_duplicate_post(harness):
    h = harness
    h.grace[0] = 0
    async with asyncio.timeout(1):
        initial = Connection(h.app, h.key)
        await h.started.wait()
        duplicate = Connection(h.app, h.key)
        await duplicate.task
        assert duplicate.status == 409
        await initial.close()
        await h.finalized.wait()
        retry = Connection(h.app, h.key)
        await retry.task
    assert retry.status == 410 and len(h.calls) == 1
    assert h.app.active == 0 and h.app.memory_budget.used == 0


async def test_partial_upload_does_not_make_an_attachable_job(harness):
    h = harness
    post = Connection(
        h.app, h.key, body={"type": "http.request", "body": b"{", "more_body": True}
    )
    async with asyncio.timeout(1):
        while h.app.active == 0:
            await asyncio.sleep(0.001)
        await post.close()
    attach = Connection(h.app, h.key, method="GET")
    await attach.task
    assert attach.status == 404 and not h.calls and not h.registry.runs
    assert h.app.active == 0 and h.app.memory_budget.used == 0


async def test_send_only_failure_detaches_and_keeps_producer(harness):
    h = harness
    h.scenario.early_head = True
    post = Connection(h.app, h.key, fail=True)
    with pytest.raises(OSError, match="test socket closed"):
        await post.task
    assert h.app.active == 1 and not h.finalized.is_set()
    replay = Connection(h.app, h.key, method="GET")
    await replay.head.wait()
    h.release.set()
    await replay.task
    assert replay.status == 200 and replay.body == b'{"ok":true}'
    assert (await _row(h, "success"))["delivery_state"] == "delivered"
    assert len(h.calls) == 1


@pytest.mark.parametrize("keyed", [False, True])
async def test_disabled_deadline_allows_generation_past_old_limit(
    harness, monkeypatch, keyed
):
    h = harness
    monkeypatch.setattr(config.settings, "request_timeout", 0)
    loop = asyncio.get_running_loop()
    clock = loop.time
    async with asyncio.timeout(1):
        post = Connection(h.app, h.key if keyed else None)
        await h.started.wait()
    with monkeypatch.context() as patch:
        patch.setattr(loop, "time", lambda: clock() + 601)
        await asyncio.sleep(0)
        await asyncio.sleep(0)
        assert not h.finalized.is_set()
        h.release.set()
        async with asyncio.timeout(1):
            await post.task
    assert post.status == 200 and post.body == b'{"ok":true}'


async def test_original_deadline_applies_while_away(harness, monkeypatch):
    h = harness
    monkeypatch.setattr(config.settings, "request_timeout", 0.06)
    post = Connection(h.app, h.key)
    await h.started.wait()
    await post.close()
    await h.finalized.wait()
    record = await _row(h, "awaiting_delivery")
    assert record["producer_result"] == "timeout" and record["status_code"] == 0
    attach = Connection(h.app, h.key, method="GET")
    await attach.task
    assert attach.status == 504 and b"Request exceeded total timeout" in attach.body
    assert (await _row(h, "timeout"))["delivery_state"] == "delivered"
    assert len(h.calls) == 1


async def test_shutdown_drains_detached_generation(harness):
    h = harness
    first = Connection(h.app, h.key)
    await h.started.wait()
    await first.close()
    await h.registry.drain()
    assert h.finalized.is_set() and h.app.active == 0 and h.app.memory_budget.used == 0
    assert not h.registry.tasks and not h.registry.runs and h.registry.bytes == 0
    assert (await _row(h, "cancelled"))["delivery_state"] == "expired"


@pytest.mark.parametrize("at_expiry", [False, True])
async def test_retirement_fences_late_physical_receipt(harness, monkeypatch, at_expiry):
    h = harness
    h.scenario.stream = True  # SSE terminal data and HTTP EOF are separate writes.
    persisted, release_persist = asyncio.Event(), asyncio.Event()
    real_persist = h.app._persist

    if at_expiry:

        async def hold_after_persist(*args):
            await real_persist(*args)
            persisted.set()
            await release_persist.wait()

        # The result and canonical EOF are retained, but producer bookkeeping
        # has not yet returned. A GET must not replace the original result TTL.
        monkeypatch.setattr(h.app, "_persist", hold_after_persist)

    first = Connection(h.app, h.key)
    await h.started.wait()
    await first.close()
    h.release.set()
    if at_expiry:
        async with asyncio.timeout(1):
            await persisted.wait()
    await _row(h, "awaiting_delivery")
    (run,) = h.registry.runs.values()

    writes = []
    real_update = h.history.update_delivery

    def track_update(*args):
        writes.append(args)
        return real_update(*args)

    monkeypatch.setattr(h.history, "update_delivery", track_update)
    blocking, released = asyncio.Event(), asyncio.Event()

    async def stalled_socket(message):
        if message.get("body"):
            blocking.set()
            try:
                await released.wait()
            except asyncio.CancelledError:
                # The physical implementation can ignore a cancellation, but
                # that does not make this lease live or its receipt trustworthy.
                await released.wait()

    attach = Connection(h.app, h.key, method="GET", sink=stalled_socket)
    try:
        async with asyncio.timeout(1):
            await blocking.wait()
        if at_expiry:
            assert run.replay.complete and not run.finished
            assert run.expires == h.clock[0] + 30
            h.clock[0] += 30
            expired = Connection(h.app, h.key, method="GET")
            await expired.task
            assert expired.status == 410
            release_persist.set()
        else:
            await h.registry.drain()
        row = await _row(h, "cancelled")
        assert run.closed and row["delivery_state"] == "expired"
        assert not run.delivered and row["first_byte_ms"] is None
        # Visibility of the SQLite row can precede completion of its waiter.
        if run.history_job is not None:
            await run.history_job
        before = len(writes)
        # A stray callback after the logical fence cannot reopen history.
        run.accepted({"type": "http.response.body", "body": b"data: [DONE]\n\n"})
        assert run.history_job is None and not run.delivered
    finally:
        release_persist.set()
        released.set()
        (terminal,) = await asyncio.gather(attach.task, return_exceptions=True)

    assert isinstance(terminal, OSError) and str(terminal) == "incomplete replay"
    assert [
        message["status"]
        for message in attach.output
        if message["type"] == "http.response.start"
    ] == [200]
    # The deliberately noncooperative sink may let a late SSE data write
    # return. The gateway must still abort and never send a clean HTTP EOF.
    assert not any(
        message["type"] == "http.response.body" and not message.get("more_body", False)
        for message in attach.output
    )
    assert h.history.get(h.calls[0]) == row and len(writes) == before
    assert not h.registry.tasks


async def test_unkeyed_completion_keeps_legacy_log_and_timeline(harness, caplog):
    h = harness
    caplog.set_level(logging.INFO, request_middleware.logger.name)
    post = Connection(h.app, None)
    await h.started.wait()
    h.release.set()
    await post.task
    record = await _row(h, "success")
    (primary,) = (
        entry.getMessage()
        for entry in caplog.records
        if f"request_id={h.calls[0]}" in entry.getMessage()
        and "result=" in entry.getMessage()
    )
    assert " -> 200 " in primary and " result=success " in primary
    assert "producer_result=" not in primary and "delivery_state=" not in record
    (timeline,) = (
        event["message"] for event in record["events"] if event["stage"] == "finished"
    )
    assert timeline == "调用结束 · success"


async def test_httpx_attach_accepts_fragmented_empty_upload(harness, monkeypatch):
    h = harness
    h.release.set()
    headers = {"Authorization": "Bearer owner", "X-AIStudio-Run-Key": h.key.decode()}
    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app=h.app), base_url="http://inert.local"
    ) as client:
        posted = await client.post(POST, headers=headers, json={})
        assert posted.status_code == 200
        attached = await client.get(ATTACH, headers=headers)
        assert attached.status_code == 200 and attached.content == posted.content
        assert attached.headers["x-request-id"] == posted.headers["x-request-id"]

    fragment = {"type": "http.request", "body": b"", "more_body": True}
    for incoming, status, code in (
        ([fragment, END], None, None),
        ([fragment, BODY], 400, b"attach_has_body"),
        ([fragment] * 16, 400, b"attach_body_fragment_limit"),
        ([fragment], 408, b"attach_timed_out"),
    ):
        monkeypatch.setattr(config.settings, "stream_send_timeout", 0.02)
        invalid = Connection(h.app, h.key, method="GET", body=None)
        for message in incoming:
            invalid.input.put_nowait(message)
        await invalid.task
        if status is None:
            assert not invalid.output
        else:
            assert code is not None
            assert invalid.status == status and code in invalid.body
        assert not h.registry.checks
        (run,) = h.registry.runs.values()
        assert run.epoch is None and not run.closed


async def test_pregeneration_validation_is_not_replayed(harness, monkeypatch):
    from aistudio_api.api.app import app as main_app
    from aistudio_api.api.routes_compat import router

    h = harness
    monkeypatch.setattr(config.settings, "nonstream_keepalive", False)
    inner = FastAPI()
    inner.exception_handlers.update(main_app.exception_handlers)
    inner.include_router(router, dependencies=[Depends(dependencies.require_api_key)])
    inner.dependency_overrides[dependencies.get_client] = lambda: SimpleNamespace()
    app = RequestMiddleware(inner, resume_registry=h.registry)
    chat, responses, claude = POST, "/v1/responses", "/v1/messages"
    basic = {"model": "gemini-2.5-flash", "input": "hello"}
    messages = {"model": "gemini-2.5-flash", "messages": []}
    cases = (
        (responses, {**basic, "previous_response_id": "resp_missing"}),
        (responses, {**basic, "conversation": {"id": "conv_missing"}}),
        (responses, {**basic, "background": True}),
        (responses, {**basic, "store": True}),
        (responses, {"input": "hello"}),
        (chat, messages),
        (chat, {**messages, "messages": [{"role": "system", "content": "only"}]}),
        (
            claude,
            {
                "model": "gemini-2.5-flash",
                "max_tokens": 10,
                "messages": [{"role": "user", "content": "hello"}],
                "thread": {"type": "create"},
            },
        ),
    )
    auth = {"Authorization": "Bearer owner"}
    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app), base_url="http://inert.local"
    ) as client:
        for path, body in cases:
            keyed = {**auth, "X-AIStudio-Run-Key": str(uuid4())}
            original = await client.post(path, headers=auth, json=body)
            h.grace[0] = 0
            disabled = await client.post(path, headers=keyed, json=body)
            h.grace[0] = 30
            rejected = await client.post(path, headers=keyed, json=body)
            replay = await client.get(ATTACH, headers=keyed)
            assert (
                original.status_code
                == disabled.status_code
                == rejected.status_code
                == 400
            )
            assert original.content == disabled.content == rejected.content
            assert (
                replay.status_code == 404
                and not h.registry.runs
                and h.registry.bytes == 0
            )
    await h.registry.drain()
    assert app.active == 0 and app.memory_budget.used == 0


async def test_slow_preparation_can_reattach_but_late_validation_retires(
    harness, monkeypatch
):
    from aistudio_api.api import routes_compat
    from aistudio_api.api.app import app as main_app

    h = harness
    entered, finish = asyncio.Event(), asyncio.Event()

    async def delayed_validation(_req):
        entered.set()
        await finish.wait()
        raise ValueError("late fixture validation")

    monkeypatch.setattr(routes_compat, "openai_to_gemini_request", delayed_validation)
    monkeypatch.setattr(config.settings, "nonstream_keepalive", False)
    inner = FastAPI()
    inner.exception_handlers.update(main_app.exception_handlers)
    inner.include_router(
        routes_compat.router, dependencies=[Depends(dependencies.require_api_key)]
    )
    inner.dependency_overrides[dependencies.get_client] = lambda: SimpleNamespace()
    app = RequestMiddleware(inner, resume_registry=h.registry)
    post = Connection(
        app,
        h.key,
        body={
            "type": "http.request",
            "body": b'{"model":"gemini-2.5-flash","messages":[{"role":"user","content":"hello"}]}',
        },
    )
    async with asyncio.timeout(1):
        await entered.wait()
        await post.close()
        (run,) = h.registry.runs.values()
        assert run.activated and app.active == 1
        waiting = Connection(app, h.key, method="GET")
        while run.epoch is None:
            await asyncio.sleep(0.001)
        assert not run.replay.complete and run.expires is None
        h.clock[0] += 5
        await waiting.close()
        assert app.active == 1 and run.expires == h.clock[0] + 30
        finish.set()
        while h.registry.tasks:
            await asyncio.sleep(0.001)
        rejected = Connection(app, h.key, method="GET")
        await rejected.task
    assert rejected.status == 404 and run.closed
    assert app.active == 0 and not h.registry.runs and h.registry.bytes == 0
