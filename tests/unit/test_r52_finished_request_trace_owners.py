"""A completed request may retain its diagnostics, but not its tagged Parts."""

import asyncio
import json
import weakref
from contextvars import Context, copy_context
from copy import deepcopy

import pytest
from fastapi import FastAPI
from test_responses_scope_lifetime import _InMemoryTransport
from uvicorn import Config
from uvicorn.protocols.http.h11_impl import H11Protocol
from uvicorn.server import ServerState

from aistudio_api.api import request_middleware, routes_compat
from aistudio_api.api.dependencies import get_client
from aistudio_api.api.response_models import GeminiGenerateContentResponse
from aistudio_api.api.schemas import GeminiPart
from aistudio_api.config import settings
from aistudio_api.infrastructure.request_context import (
    active_request_count,
    current_request,
)
from aistudio_api.infrastructure.signature_trace import get_signature_trace


@pytest.mark.parametrize("history", [True, False])
async def test_completed_trace_releases_only_owners_on_idle_connection(
    monkeypatch: pytest.MonkeyPatch, history: bool
) -> None:
    monkeypatch.setattr(settings, "request_history", history)
    monkeypatch.setattr(settings, "nonstream_keepalive", False)
    monkeypatch.setattr(request_middleware, "is_dump_to_file_enabled", lambda: False)
    monkeypatch.setattr(request_middleware, "is_dump_requests_enabled", lambda: False)
    contexts: list[Context] = []
    owners: list[weakref.ReferenceType[GeminiPart]] = []
    expected: list[dict[str, object]] = []
    final_writes: list[tuple[object, object, str]] = []
    at_trim: list[tuple[int, bool]] = []

    async def local_reply(*args, **kwargs):
        trace = get_signature_trace()
        assert trace is not None
        # A small, internally owned fixture suffices: its lifetime, not its
        # size or the process RSS, is the contract under test.
        part = GeminiPart(
            text="Fixture thought.", thought=True, thoughtSignature="c2ln"
        )
        trace.tag_inbound_source(part, "fixture_carrier")
        trace.record_client_part(
            carrier="thought",
            raw_signature=part.thoughtSignature,
            source=trace.lookup_inbound_source(part),
            turn_index=0,
        )
        owners.append(weakref.ref(part))
        expected.append(deepcopy(trace.to_dict()))
        return GeminiGenerateContentResponse.model_validate(
            {"candidates": [{"content": {"parts": [{"text": "Hello!"}]}}]}
        )

    class History:
        def insert(self, record: dict[str, object]) -> None:
            if "finished_at" in record:
                trace = get_signature_trace()
                source = trace.lookup_inbound_source(owners[0]()) if trace else ""
                final_writes.append(
                    (record["result"], record["thought_signature"], source)
                )

    monkeypatch.setattr(routes_compat, "handle_gemini_generate_content", local_reply)
    monkeypatch.setattr(request_middleware, "request_history", History)
    monkeypatch.setattr(request_middleware, "_MALLOC_TRIM_THRESHOLD_BYTES", 1)
    monkeypatch.setattr(
        request_middleware,
        "_release_allocator_memory",
        lambda *_: at_trim.append((active_request_count(), owners[0]() is None)),
    )
    app = FastAPI()
    app.include_router(routes_compat.router)
    app.add_middleware(request_middleware.RequestMiddleware)
    app.dependency_overrides[get_client] = object

    @app.post("/v1beta/models/fixture:generateContent")
    async def untraced_reply():
        return {"ok": True}

    server = ServerState()
    protocol = H11Protocol(
        Config(
            app,
            http="h11",
            ws="none",
            lifespan="off",
            access_log=False,
            log_config=None,
        ),
        server,
        {},
        _loop=asyncio.get_running_loop(),
    )

    def observe(packet: bytes) -> None:
        if packet.startswith(b"HTTP/1.1 "):
            # Keep a copy of the context at the actual transport send. Do not
            # introspect an asyncio TimerHandle or depend on its expiry time.
            contexts.append(copy_context())

    transport = _InMemoryTransport(observe)
    protocol.connection_made(transport)

    async def post(path: str, payload: dict[str, object]):
        body = json.dumps(payload).encode()
        transport.output.clear()
        protocol.data_received(
            f"POST {path} HTTP/1.1\r\nHost: fixture\r\nContent-Type: application/json\r\n"
            f"Content-Length: {len(body)}\r\n\r\n".encode()
            + body
        )
        async with asyncio.timeout(3):
            await asyncio.gather(*server.tasks)
        assert not transport.closed and protocol.cycle.response_complete
        assert protocol.timeout_keep_alive_task is not None
        headers, _, data = bytes(transport.output).partition(b"\r\n\r\n")
        assert headers.splitlines()[0] == b"HTTP/1.1 200 OK"
        return json.loads(data)

    try:
        reply = await post(
            "/v1/chat/completions",
            {"model": "fixture", "messages": [{"role": "user", "content": "Hello."}]},
        )
        assert reply["choices"][0]["message"]["content"] == "Hello!"
        assert final_writes == (
            [("success", expected[0], "fixture_carrier")] if history else []
        )
        ctx = contexts[0].get(current_request)
        trace = contexts[0].run(get_signature_trace)
        assert ctx is not None and trace is not None
        assert trace.to_dict() == ctx.thought_signature == expected[0]
        assert owners[0]() is None
        assert at_trim == [(0, True)]

        assert await post("/v1beta/models/fixture:generateContent", {}) == {"ok": True}
        assert contexts[1].get(current_request) is not ctx
        assert (
            contexts[1].run(get_signature_trace) is None
        )  # Teardown must not create one.
        assert contexts[0].run(get_signature_trace) is trace
        assert at_trim == [(0, True), (0, True)]
        assert not active_request_count()
    finally:
        transport.close()
        protocol.connection_lost(None)
