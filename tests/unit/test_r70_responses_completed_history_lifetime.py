"""Only a normally closed Responses success sheds its recovery hook before history."""

import asyncio
import gc
import json
import threading
from collections.abc import AsyncGenerator
from contextlib import nullcontext, suppress
from weakref import ref

import pytest
from fastapi import FastAPI
from test_client_disconnect import _Client

from aistudio_api.api import request_middleware as middleware, routes_compat
from aistudio_api.api.dependencies import get_client
from aistudio_api.application.api_service_gemini import GeminiStreamResponse
from aistudio_api.application.responses_service import _ResponsesStreamEmitter
from aistudio_api.config import settings
from aistudio_api.infrastructure.request_context import active_requests

_TEXT = "Green leaves 🌿.\n" * 64


class _Items(list):
    """Weak-referenceable version of the producer's actual output snapshot."""


class _Gate:
    def __init__(self):
        self.entered, self.resume = asyncio.Event(), asyncio.Event()

    async def pause(self):
        self.entered.set()
        await self.resume.wait()


@pytest.mark.parametrize("outcome", ["completed", "incomplete", "failed"])
async def test_owner_at_outer_send_return_and_history(monkeypatch, tmp_path, outcome):
    monkeypatch.setenv("AISTUDIO_DATA_DIR", str(tmp_path))
    monkeypatch.setattr(settings, "request_history", True)
    monkeypatch.setattr(settings, "stream_heartbeat_interval", 60)
    monkeypatch.setattr(middleware, "is_dump_to_file_enabled", lambda: False)
    monkeypatch.setattr(middleware, "is_dump_requests_enabled", lambda: False)
    history = middleware.request_history()
    normalize = middleware._mask_json_value
    normalizing, resume_history = asyncio.Event(), threading.Event()
    loop = asyncio.get_running_loop()

    def gated_normalize(record):
        loop.call_soon_threadsafe(normalizing.set)
        assert resume_history.wait(10)
        return normalize(record)

    monkeypatch.setattr(middleware, "_mask_json_value", gated_normalize)
    encoded, owners = [], []
    encode = _ResponsesStreamEmitter.sse

    def watch(emitter, kind, payload):
        if kind == "response.created":
            emitter.item_order = _Items(emitter.item_order)
            owners.append((ref(emitter), ref(emitter.item_order)))
        frame = encode(emitter, kind, payload)
        encoded.append(frame.encode())
        return frame

    monkeypatch.setattr(_ResponsesStreamEmitter, "sse", watch)
    closed = 0

    async def frames() -> AsyncGenerator[dict[str, object], None]:
        nonlocal closed
        try:
            yield {"candidates": [{"content": {"parts": [{"text": _TEXT}]}}]}
            if outcome == "failed":
                raise ValueError("local source stopped")
            reason = "STOP" if outcome == "completed" else "MAX_TOKENS"
            yield {"candidates": [{"finishReason": reason}]}
        finally:
            closed += 1

    async def generate(*_args, **_kwargs):
        return GeminiStreamResponse(frames())

    monkeypatch.setattr(routes_compat, "handle_gemini_generate_content", generate)
    route = FastAPI()
    route.include_router(routes_compat.router)
    route.dependency_overrides[get_client] = object
    terminal, eof, app_return = _Gate(), _Gate(), _Gate()

    async def inner(scope, receive, send):
        await route(scope, receive, send)
        await app_return.pause()

    app = middleware.RequestMiddleware(inner)
    client = _Client("responses", stream=True, spec_version="2.4")
    marker = object()
    state = client.scope.setdefault("state", {})
    state.update(other=marker, json_keepalive_failure=marker)
    last = f"response.{outcome}"

    async def sink(message):
        body = message.get("body")
        if body is not None and body.startswith(f"event: {last}\n".encode()):
            await terminal.pause()
        elif body == b"":
            assert not message.get("more_body", False)
            await eof.pause()
        await client.send(message)

    async with asyncio.timeout(5), asyncio.TaskGroup() as group:
        task = group.create_task(app(client.scope, client.receive, sink))
        try:
            await terminal.entered.wait()
            ((emitter, items),) = owners
            cursor = state["responses_accept_event"].__self__
            reserved = app.memory_budget.used
            snapshot = json.loads(encoded[-1].split(b"\ndata: ", 1)[1])["response"][
                "output"
            ]
            for gate, accepted in (
                (terminal, b"response.output_item.done"),
                (eof, last.encode()),
                (app_return, last.encode()),
            ):
                await gate.entered.wait()
                assert cursor.last == accepted and not normalizing.is_set()
                assert state["stream_failure"].__self__ is emitter()
                assert items() == snapshot
                gate.resume.set()

            await normalizing.wait()
            gc.collect()
            # The SQLite start write has finished. Masking/inserting the final
            # record, the admission slot and the reservation are still pending.
            req_id = dict(client.messages[0]["headers"])[b"x-request-id"].decode()
            running = history.get(req_id)
            assert running and running["result"] == "running"
            assert [(r["request_id"], r["stage"]) for r in active_requests()] == [
                (req_id, "finished")
            ]
            assert app.active == 1 and app.memory_budget.used == reserved > 0
            assert not task.done() and closed == 1
            retained = outcome != "completed"
            assert (emitter() is not None) == (items() is not None) == retained
            assert ("stream_failure" in state) == retained
            assert state["responses_accept_event"].__self__ is cursor
            assert state["json_keepalive_failure"] is state["other"] is marker
        finally:
            for gate in (terminal, eof, app_return):
                gate.resume.set()
            resume_history.set()

    start, *bodies = client.messages
    assert (start["type"], start["status"]) == ("http.response.start", 200)
    assert [(m["body"], m["more_body"]) for m in bodies] == [
        (b": keepalive\n\n", True),
        *((frame, True) for frame in encoded),
        (b"", False),
    ]
    events = [json.loads(frame.split(b"\ndata: ", 1)[1]) for frame in encoded]
    assert [e["type"] for e in events] == [
        "response.created",
        "response.in_progress",
        "response.output_item.added",
        "response.content_part.added",
        "response.output_text.delta",
        "response.output_text.done",
        "response.content_part.done",
        "response.output_item.done",
        last,
    ]
    assert [e["sequence_number"] for e in events] == list(range(len(events)))
    result = events[-1]["response"]
    assert result["status"] == outcome and result["output"] == [events[-2]["item"]]
    assert result["output"][0]["content"] == [
        {"type": "output_text", "text": _TEXT, "annotations": []}
    ]
    stored = history.get(req_id)
    assert stored and (stored["status_code"], stored["stage"], stored["result"]) == (
        200,
        "finished",
        "error" if outcome == "failed" else "success",
    )
    gc.collect()
    assert emitter() is items() is None and state == {"other": marker}
    assert not active_requests() and app.active == app.memory_budget.used == 0


@pytest.mark.parametrize(
    ("cut", "raises"),
    [
        ("reject-terminal", None),
        ("reject-eof", None),
        ("deadline-before-terminal", None),
        ("deadline-before-eof", None),
        ("deadline-handled-by-app", None),
        ("disconnect-handled-by-app", None),
        ("non-200", None),
        ("cancel-after-eof", asyncio.CancelledError),
        ("error-after-eof", RuntimeError),
    ],
)
async def test_other_exits_keep_recovery_until_final_cleanup(monkeypatch, cut, raises):
    monkeypatch.setattr(settings, "request_history", False)
    client = _Client("responses", stream=True, spec_version="2.4")
    completed = b'event: response.completed\ndata: {"type":"response.completed"}\n\n'
    failed = 'event: response.failed\ndata: {"type":"response.failed"}\n\n'
    recovered, at_persist = [], []
    http_status = 503 if cut == "non-200" else 200

    def recovery(message):
        recovered.append(message)
        return [failed]

    async def inner(scope, receive, send):
        scope["state"]["stream_failure"] = recovery
        if cut == "disconnect-handled-by-app":
            while (await receive()).get("more_body", False):
                pass  # Hand the channel to the middleware's disconnect watcher.
        await send(
            {
                "type": "http.response.start",
                "status": http_status,
                "headers": [(b"content-type", b"text/event-stream")],
            }
        )
        if cut == "deadline-before-terminal":
            await asyncio.Event().wait()
        # A writer can handle a rejection and return normally. Attempted
        # writes must not qualify it for successful-stream cleanup.
        with suppress(OSError):
            await send(
                {"type": "http.response.body", "body": completed, "more_body": True}
            )
        if cut == "deadline-before-eof":
            await asyncio.Event().wait()
        if cut in ("deadline-handled-by-app", "disconnect-handled-by-app"):
            # A delivered terminal keeps its original outcome even if the
            # writer catches cancellation and manages a trailing empty write.
            if cut == "disconnect-handled-by-app":
                client.disconnect.set()
            with suppress(asyncio.CancelledError):
                await asyncio.Event().wait()
        with suppress(OSError):
            await send({"type": "http.response.body", "body": b""})
        if raises is not None:
            raise raises("test interruption")

    async def sink(message):
        body = message.get("body")
        if (cut == "reject-terminal" and body == completed) or (
            cut == "reject-eof" and body == b""
        ):
            raise OSError("test write rejected")
        await client.send(message)

    async def inspect_persist(self, *_args):
        at_persist.append(client.scope["state"].get("stream_failure") is recovery)

    monkeypatch.setattr(middleware.RequestMiddleware, "_persist", inspect_persist)
    if cut.startswith("deadline-"):
        # The in-process sends don't suspend; expire at the deliberate wait.
        monkeypatch.setattr(settings, "request_timeout", 0.01)
    async with asyncio.timeout(5):
        with pytest.raises(raises) if raises else nullcontext():
            await middleware.RequestMiddleware(inner)(
                client.scope, client.receive, sink
            )

    assert at_persist == [True] and "stream_failure" not in client.scope["state"]
    start, *bodies = client.messages
    assert start["status"] == http_status
    if cut == "deadline-before-terminal":
        assert recovered == ["Request exceeded total timeout"]
        assert [(m["body"], m.get("more_body", False)) for m in bodies] == [
            (failed.encode(), False)
        ]
    else:
        assert not recovered
        assert [(m["body"], m.get("more_body", False)) for m in bodies] == (
            ([] if cut == "reject-terminal" else [(completed, True)])
            + ([] if cut == "reject-eof" else [(b"", False)])
        )
