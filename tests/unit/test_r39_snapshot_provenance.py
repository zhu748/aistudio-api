"""The dashboard identifies a model dispatch, not the client's committed HTTP status."""

from __future__ import annotations

import io
import json
import os
from collections import deque
from typing import Any
from unittest.mock import AsyncMock

import httpx
import pytest
from starlette.requests import ClientDisconnect

from aistudio_api.api import routes_operations as admin
from aistudio_api.api.app import app
from aistudio_api.api.dependencies import get_client
from aistudio_api.application import api_service_gemini as service
from aistudio_api.config import settings
from aistudio_api.domain.errors import TransportError
from aistudio_api.infrastructure.gateway import transport as tr
from aistudio_api.infrastructure.gateway.client import AIStudioClient, PreparedRequest
from aistudio_api.infrastructure.gateway.session import GatewaySession, SessionContext
from aistudio_api.infrastructure.gateway.streaming import StreamingGateway
from aistudio_api.infrastructure.request_context import (
    RequestContext,
    current_request,
    request_snapshot,
)
from aistudio_api.infrastructure.request_history import request_history
from aistudio_api.infrastructure.utils import upstream_dump as dump
from aistudio_api.infrastructure.utils.logger import set_dump_dir

BASE = "http://offline.invalid/$rpc/Fixture/"
MODEL = BASE + "GenerateContent"
HEADER = "x-aistudio-snapshot-match"


@pytest.fixture
async def offline(tmp_path, monkeypatch):
    set_dump_dir(tmp_path)
    replies: deque[tuple[int, bytes] | Exception] = deque()

    def respond(request):
        assert request.method == "POST" and request.url.host == "offline.invalid"
        reply = replies.popleft()
        if isinstance(reply, Exception):
            raise reply
        status, body = reply
        return httpx.Response(status, content=body)

    # No signer, credential lookup, external service, or browser preflight.
    transport = tr.HTTPStreamTransport()
    transport._clients[""] = httpx.AsyncClient(
        transport=httpx.MockTransport(respond), trust_env=False
    )
    monkeypatch.setattr(
        transport, "_ensure_cors_preflight", AsyncMock(return_value=None)
    )
    monkeypatch.setattr(
        tr, "_prepare_wire_exchange", lambda **kw: ({}, kw["body"].encode(), [], "")
    )
    session = GatewaySession.__new__(GatewaySession)
    session._closed = False
    session._transport = transport
    monkeypatch.setattr(
        session, "schedule_browser_counttokens_followup", lambda *_: None
    )
    ctx = SessionContext(proxy_url="", cookies={})
    ai = AIStudioClient.__new__(AIStudioClient)
    ai._session = session
    ai._streaming_gateway = StreamingGateway(session)
    prep = PreparedRequest(
        url=MODEL,
        headers={"X-AIStudio-Visit-Id": "fixture"},
        body="[]",
        model="fixture",
        ctx=ctx,
    )
    monkeypatch.setattr(ai, "prepare_request", AsyncMock(return_value=prep))
    monkeypatch.setitem(app.dependency_overrides, get_client, lambda: ai)
    try:
        async with httpx.AsyncClient(
            transport=httpx.ASGITransport(app), base_url="http://test"
        ) as client:
            yield client, replies, session, ctx, transport
    finally:
        await transport.close()
        set_dump_dir(None)


@pytest.mark.parametrize("stream", [False, True], ids=["buffered-keepalive", "sse"])
@pytest.mark.parametrize(("last_status", "keep"), [(503, 10), (200, 10), (200, 0)])
async def test_actual_retry_snapshot(
    offline, monkeypatch, tmp_path, stream, last_status, keep
):
    client, replies, *_ = offline
    monkeypatch.setenv("AISTUDIO_UPSTREAM_SNAPSHOT_KEEP", str(keep))
    monkeypatch.setattr(settings, "nonstream_keepalive", True)
    monkeypatch.setattr(settings, "stream_heartbeat_interval", 0.005)
    monkeypatch.setattr(service, "get_max_retries", lambda: 2)
    monkeypatch.setattr(service, "ensure_active_account", AsyncMock())
    monkeypatch.setattr(service, "try_switch_account", AsyncMock(return_value=False))
    content = [[[None, "fixture answer"]], "model"]
    ok = json.dumps([[[[[content, 1]]]]]).encode()
    failure = (503, b"offline fixture error")
    replies.extend(
        [(200, b""), failure] if last_status == 503 else [failure, (200, ok)]
    )
    response = await client.post(
        "/v1/chat/completions",
        json={
            "model": "fixture",
            "messages": [{"role": "user", "content": "hi"}],
            "stream": stream,
        },
        headers={"X-Anti-Truncation": "false"},
    )
    rid = response.headers["x-request-id"]
    base = f"/api/requests/{rid}"
    record = (await client.get(base)).json()
    assert response.status_code == record["status_code"] == 200 and not replies
    assert record["result"] == ("error" if last_status == 503 else "success")
    assert [v["status_code"] for v in record["attempts"]] == (
        [200, 503] if last_status == 503 else [503, 200]
    )
    preview = await client.get(base + "/upstream")
    download = await client.get(base + "/upstream", params={"download": 1})
    assert preview.status_code == download.status_code == 200
    status = last_status if keep else 503
    assert (
        preview.json()["response"]["status"]
        == download.json()["response"]["status"]
        == status
    )
    assert record["last_model_exchange"] == 2
    assert download.json()["model_exchange"] == f"{rid}:{2 if keep else 1}"
    assert download.headers.get(HEADER) == (None if keep else "fallback")
    assert ("未确认" in preview.json().get("note", "")) == (not keep)
    suffix = ".upstream.ok.json" if status == 200 else ".upstream.json"
    assert download.content == (tmp_path / f"{rid}{suffix}").read_bytes()
    assert (
        download.headers["content-disposition"]
        == f'attachment; filename="{rid}.upstream.json"'
    )


@pytest.mark.parametrize("stream", [False, True])
async def test_count_only_actual_model_sends_after_attempt_cap(
    offline, monkeypatch, stream
):
    _, replies, session, ctx, transport = offline
    monkeypatch.setenv("AISTUDIO_UPSTREAM_SNAPSHOT_KEEP", "0")
    record = RequestContext("req_dispatch", category="model")
    assert "last_model_exchange" not in request_snapshot(record)
    token = current_request.set(record)

    async def send(url=MODEL):
        args: dict[str, Any] = {
            "url": url,
            "ctx": ctx,
            "body": "[]",
            "headers": {"X-AIStudio-Visit-Id": "fixture"},
        }
        if stream:
            return [event async for event in session.send_streaming_request(**args)]
        return await session.send_request(**args)

    try:
        for _ in range(33):
            replies.append((200, b"ok"))
            await send()
        replies.append((200, b"ignored"))
        await send(BASE + "CountTokens")
        with monkeypatch.context() as patch:
            patch.setattr(
                transport,
                "_ensure_cors_preflight",
                AsyncMock(side_effect=RuntimeError("no preflight")),
            )
            with pytest.raises(RuntimeError, match="no preflight"):
                await send()
        with monkeypatch.context() as patch:

            def bad_build(*args):
                raise ValueError("before send")

            patch.setattr(tr, "_build_rpc_request", bad_build)
            if stream:
                assert any(kind == "error" for kind, _ in await send())
            else:
                with pytest.raises(TransportError, match="before send"):
                    await send()
        assert len(record.attempts) == 32 and record.last_model_exchange == 33
        replies.append(RuntimeError("lost after dispatch"))
        if stream:
            assert any(kind == "error" for kind, _ in await send())
        else:
            with pytest.raises(TransportError, match="lost after dispatch"):
                await send()
        assert record.last_model_exchange == 34 and not replies
        assert "last_model_exchange" not in request_snapshot(record, running=True)
        assert request_snapshot(record)["last_model_exchange"] == 34
        record.category = "system"
        assert (
            dump.begin_model_exchange(MODEL) is None
            and record.last_model_exchange == 34
        )
    finally:
        current_request.reset(token)


async def test_late_stream_capture_cannot_claim_a_newer_same_status_dispatch(offline):
    client, replies, session, ctx, _ = offline
    rid = "req_overlap"
    record = RequestContext(rid, category="model", status_code=503)
    token = current_request.set(record)
    args: dict[str, Any] = {
        "url": MODEL,
        "body": "[]",
        "ctx": ctx,
        "headers": {"X-AIStudio-Visit-Id": "fixture"},
    }
    replies.extend([(503, b"first"), (503, b"last")])
    first = session.send_streaming_request(**args)
    try:
        assert await anext(first) == ("status", 503)  # capture still pending
        assert await session.send_request(**args) == (503, b"last")
        assert ("chunk", b"first") in [event async for event in first]
    finally:
        await first.aclose()
        current_request.reset(token)
    assert record.last_model_exchange == 2
    request_history().insert(request_snapshot(record))
    response = await client.get(f"/api/requests/{rid}/upstream", params={"download": 1})
    assert response.headers[HEADER] == "fallback"
    assert response.json()["model_exchange"] == f"{rid}:1"
    assert response.json()["response"]["body"] == "first"


@pytest.mark.parametrize("download", [False, True])
async def test_matched_file_is_not_reopened(offline, monkeypatch, tmp_path, download):
    client, *_ = offline
    rid = "req_replaced"
    request_history().insert(
        request_snapshot(
            RequestContext(
                rid, category="model", status_code=200, last_model_exchange=2
            )
        )
    )
    primary = tmp_path / f"{rid}.upstream.ok.json"
    primary.write_text(
        json.dumps({"captured_at": "now", "upstream": {"model_exchange": f"{rid}:2"}})
    )
    target = tmp_path / f"{rid}.upstream.json"
    original = json.dumps(
        {"model_exchange": f"{rid}:2", "response": {"status": 503}}
    ).encode()
    target.write_bytes(original)
    check = admin.matches_model_exchange
    seen = []

    def replace(source, marker):
        seen.append(source)
        matched = check(source, marker)
        if matched:
            other = tmp_path / "replacement"
            other.write_bytes(b'{"different":true}')
            os.replace(other, target)
        return matched

    monkeypatch.setattr(admin, "matches_model_exchange", replace)
    if download:
        monkeypatch.setattr(
            admin,
            "read_upstream_snapshot_preview",
            lambda *_a, **_kw: pytest.fail("download must not parse the archive"),
        )
    response = await client.get(
        f"/api/requests/{rid}/upstream", params={"download": int(download)}
    )
    assert response.status_code == 200 and HEADER not in response.headers
    assert response.json()["response"]["status"] == 503
    if download:
        assert response.content == original
    assert len(seen) == 2 and all(f.closed for f in seen)


async def test_snapshot_download_closes_file_when_client_disconnects(offline, tmp_path):
    rid = "req_disconnect_download"
    request_history().insert(
        request_snapshot(RequestContext(rid, category="model", status_code=200))
    )
    (tmp_path / f"{rid}.upstream.ok.json").write_bytes(b"x" * 100_000)
    response = await admin.request_upstream_exchange(rid, download=True)
    assert isinstance(response, admin._CaptureFileResponse)

    async def send(message):
        if message["type"] == "http.response.body":
            raise OSError("connection closed")

    async def receive():
        pytest.fail("ASGI 2.4 reports disconnects through send")

    with pytest.raises(ClientDisconnect):
        await response({"type": "http", "asgi": {"spec_version": "2.4"}}, receive, send)
    assert response.source.closed


@pytest.mark.parametrize("ordinal", [None, 3], ids=["legacy", "stale-same-status"])
@pytest.mark.parametrize("contents", ["truncated", "oversize", "malformed"])
async def test_unverified_archive_keeps_historical_preview_and_raw_file(
    offline, monkeypatch, tmp_path, ordinal, contents
):
    client, *_ = offline
    monkeypatch.setattr(settings, "dump_max_bytes", 128)
    rid = "req_fallback"
    row = request_snapshot(RequestContext(rid, status_code=503))
    if ordinal is not None:
        row["last_model_exchange"] = ordinal
    request_history().insert(row)
    old = tmp_path / f"{rid}.upstream.json"
    body = {
        "model_exchange": f"{rid}:1",
        "response": {"status": 503},
        "upstream": {"wire_body": "<wire body truncated len=100>"},
    }
    if contents == "oversize":
        body["upstream"] = {"wire_body": "x" * (2 * 1024**2)}
    raw = json.dumps(body, indent=1).encode()
    old.write_bytes(raw if contents != "malformed" else raw[:75])
    other = tmp_path / f"{rid}.upstream.ok.json"
    other.write_text('{"rpc":"fixture","response":{"status":200}}')
    url = f"/api/requests/{rid}/upstream"
    preview = (await client.get(url)).json()
    download = await client.get(url, params={"download": 1})
    assert download.status_code == 200 and download.content == old.read_bytes()
    assert download.headers.get(HEADER) == ("fallback" if ordinal else None)
    note = preview.get("note", "")
    assert ("未确认" in note) == bool(ordinal)
    if contents == "oversize":
        assert preview["available"] is False and "上限" in note
    elif contents == "truncated":
        assert "旧版" in note and preview["response"]["status"] == 503
    else:
        assert preview["response"]["status"] == 200
        if ordinal:
            other.unlink()
            unreadable = (await client.get(url)).json()
            assert unreadable["available"] is False and "未确认" in unreadable["note"]


def test_marker_reader_does_not_read_ahead():
    class Metered(io.BytesIO):
        bytes_requested = 0

        def readinto(self, buffer, /):
            self.bytes_requested += memoryview(buffer).nbytes
            return super().readinto(buffer)

    raw = Metered(b'{"model_exchange":"req_probe:1",' + b"x" * 65536)
    with io.BufferedReader(raw) as source:
        assert dump.matches_model_exchange(source, "req_probe:1")
        assert raw.bytes_requested == 192 and source.tell() == 0
