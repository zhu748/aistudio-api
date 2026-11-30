"""Client captures must survive validation and protocol conversion byte for byte."""

from __future__ import annotations

import base64
import json
from contextlib import aclosing
from pathlib import Path
from typing import BinaryIO, cast

import httpx
import pytest
from fastapi import FastAPI, Request
from fastapi.responses import JSONResponse, StreamingResponse

from aistudio_api.api import routes_compat, routes_gemini
from aistudio_api.api.dependencies import get_client
from aistudio_api.api.request_middleware import RequestMiddleware
from aistudio_api.api.response_models import GeminiGenerateContentResponse
from aistudio_api.api.routes_operations import (
    request_payload,
    router as operations_router,
)
from aistudio_api.api.schemas import GeminiGenerateContentRequest
from aistudio_api.config import settings
from aistudio_api.infrastructure.request_context import record_result
from aistudio_api.infrastructure.utils import logger as log_module


@pytest.fixture(autouse=True)
def capture_env(monkeypatch, tmp_path):
    monkeypatch.setenv("AISTUDIO_DATA_DIR", str(tmp_path / "data"))
    monkeypatch.setattr(settings, "request_history", True)
    monkeypatch.setattr(log_module, "_dump_dir_override", str(tmp_path / "dumps"))
    monkeypatch.setattr(log_module, "_dump_to_file_override", True)
    monkeypatch.setattr(log_module, "_dump_requests_override", False)


@pytest.mark.parametrize("protocol", ["openai", "claude", "responses", "gemini"])
@pytest.mark.parametrize("stream", [False, True])
async def test_original_body_survives_real_protocol_routes(
    monkeypatch, protocol, stream
):
    app = FastAPI()
    app.add_middleware(RequestMiddleware)
    app.include_router(routes_compat.router)
    app.include_router(routes_gemini.router)
    app.include_router(operations_router)
    app.dependency_overrides[get_client] = object
    converted: list[GeminiGenerateContentRequest] = []
    frame = {
        "candidates": [{"content": {"parts": [{"text": "ok"}]}, "finishReason": "STOP"}]
    }

    async def generate(model, req, client, **kwargs):
        converted.append(req)
        if kwargs["stream"]:
            return StreamingResponse(
                iter([f"data: {json.dumps(frame)}\n\n"]),
                media_type="text/event-stream",
            )
        return GeminiGenerateContentResponse.model_validate(frame)

    monkeypatch.setattr(routes_compat, "handle_gemini_generate_content", generate)
    monkeypatch.setattr(routes_gemini, "handle_gemini_generate_content", generate)
    schema = {"type": "object", "properties": {"password": {"type": "string"}}}
    payload: dict[str, object] = {"model": "gpt-4o-mini", "stream": stream}
    if protocol == "openai":
        path = "/v1/chat/completions"
        payload["messages"] = [
            {"role": "system", "content": "角色卡"},
            {"role": "user", "content": "你好 Bearer prompt-text"},
        ]
        payload["tools"] = [
            {"type": "function", "function": {"name": "f", "parameters": schema}}
        ]
    elif protocol == "claude":
        path = "/v1/messages"
        payload.update(
            model="claude-opus",
            system="角色卡",
            messages=[{"role": "user", "content": "你好"}],
            tools=[{"name": "f", "input_schema": schema}],
        )
    elif protocol == "responses":
        path = "/v1/responses"
        payload.update(instructions="角色卡", input="你好")
    else:
        operation = "streamGenerateContent" if stream else "generateContent"
        path = f"/v1beta/models/test:{operation}"
        payload = {"contents": [{"role": "user", "parts": [{"text": "你好"}]}]}
    # Deliberately preserve CRLF, duplicate unknown keys, Unicode escapes,
    # scientific notation, null and a field name redaction would corrupt.
    raw = (
        '{\r\n "extension": 1e-03, "extension": {"password":"keep-me"},\r\n'
        ' "escaped": "\\u4f60\\u597d", "explicit_null": null,\r\n'
        + json.dumps(payload, ensure_ascii=False)[1:-1]
        + "\r\n}\n"
    ).encode()

    async def chunks():
        # Split even UTF-8 characters across ASGI messages.
        for offset in range(0, len(raw), 13):
            yield raw[offset : offset + 13]

    target = path + "/?tag=a&tag=b&key=transport-secret&escaped=%2f%20"
    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app), base_url="http://test"
    ) as client:
        response = await client.post(
            target,
            content=chunks(),
            headers=[
                ("content-type", "application/json"),
                ("authorization", "Bearer transport-secret"),
                ("cookie", "session=transport-secret"),
                ("x-api-key", "transport-secret"),
                ("x-client-tag", "first"),
                ("x-client-tag", "second"),
            ],
        )
        assert response.status_code == 200, response.text
        request_id = response.headers["x-request-id"]
        result = await client.get(f"/api/requests/{request_id}/payload")
    assert result.status_code == 200
    captured = result.json()["payload"]["client_request"]
    assert captured["source"] == "client"
    assert captured["body"].encode() == raw
    assert captured["body_encoding"] == "utf-8"
    assert captured["body_bytes"] == len(raw)
    assert captured["complete"] is True and captured["truncated"] is False
    assert captured["target"] == target.replace("transport-secret", "***")
    assert [item for item in captured["headers"] if item[0] == "x-client-tag"] == [
        ["x-client-tag", "first"],
        ["x-client-tag", "second"],
    ]
    assert "transport-secret" not in json.dumps(captured)
    assert len(converted) == 1
    assert "extension" not in converted[0].model_dump()
    saved = json.loads(
        (log_module.get_dump_dir() / f"{request_id}.json").read_text(encoding="utf-8")
    )
    assert saved["client_request"]["body"].encode() == raw
    assert (
        saved["response_body"] is None if stream else saved["response_body"] is not None
    )


@pytest.mark.parametrize("raw", [b'{"model":', b"not-json\r\n", b"\xff\x00\xfe"])
async def test_validation_failure_still_keeps_original_bytes(raw):
    app = FastAPI()
    app.add_middleware(RequestMiddleware)
    app.include_router(routes_compat.router)
    app.dependency_overrides[get_client] = object
    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app), base_url="http://test"
    ) as client:
        response = await client.post(
            "/v1/chat/completions",
            content=raw,
            headers={"content-type": "application/json"},
        )
    assert response.status_code in (400, 422)
    result = await request_payload(response.headers["x-request-id"])
    assert isinstance(result, dict)
    payload = cast(dict[str, object], result["payload"])
    captured = cast(dict[str, object], payload["client_request"])
    body = str(captured["body"])
    restored = (
        base64.b64decode(body)
        if captured["body_encoding"] == "base64"
        else body.encode()
    )
    assert restored == raw and captured["complete"] is True


@pytest.mark.parametrize(
    "mode", ["disabled", "console_only", "over_limit", "unread", "management"]
)
async def test_capture_limits_and_scope(monkeypatch, mode):
    monkeypatch.setattr(
        log_module, "_dump_to_file_override", mode not in ("disabled", "console_only")
    )
    monkeypatch.setattr(log_module, "_dump_requests_override", mode == "console_only")
    monkeypatch.setattr(
        settings, "dump_max_bytes", 16 if mode == "over_limit" else 1024
    )
    app = FastAPI()
    app.add_middleware(RequestMiddleware)
    path = "/api/config" if mode == "management" else "/v1/messages"

    @app.post(path)
    async def accept(request: Request):
        if mode != "unread":
            await request.body()
        return {"ok": True}

    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app), base_url="http://test"
    ) as client:
        response = await client.post(path, content=b'{"messages": "original payload"}')
    files = list(log_module.get_dump_dir().glob("*.json"))
    if mode in ("disabled", "console_only", "management"):
        assert not files
        return
    result = await request_payload(response.headers["x-request-id"])
    assert isinstance(result, dict)
    payload = cast(dict[str, object], result["payload"])
    captured = cast(dict[str, object], payload["client_request"])
    assert captured["complete"] is (mode == "over_limit")
    assert captured["truncated"] is False
    assert captured["body"] == (
        '{"messages": "original payload"}' if mode == "over_limit" else ""
    )


@pytest.mark.parametrize(
    "mode", ["success", "sse_success", "http_error", "sse_error", "binary_error"]
)
async def test_large_capture_preserves_bytes_for_any_outcome(monkeypatch, mode):
    monkeypatch.setattr(settings, "dump_max_bytes", 1024)
    monkeypatch.setattr(settings, "max_request_bytes", 2 * 1024 * 1024)
    raw = b'{"contents":"' + b"x" * (48 * 1024 - len(b'{"contents":"') - 1)
    raw += ("中文" * 280_000).encode() + b'\\r\\nTAIL"}\r\n'
    if mode == "binary_error":
        raw += b"\xff"
    app = FastAPI()
    app.add_middleware(RequestMiddleware)
    app.include_router(operations_router)
    path = "/v1beta/models/gemini-4-hydrogen:streamGenerateContent"

    @app.post(path)
    async def accept(request: Request):
        assert await request.body() == raw
        if mode in {"sse_success", "sse_error"}:

            async def frames():
                if mode == "sse_error":
                    record_result("error", error="Corrupted thought signature.")
                    yield b'data: {"error":{"code":400}}\n\n'
                else:
                    record_result("success")
                    yield b'data: {"candidates":[{"content":{"role":"model","parts":[]},"finishReason":"STOP"}]}\n\n'

            return StreamingResponse(frames(), media_type="text/event-stream")
        code = 200 if mode == "success" else 400
        return JSONResponse({"ok": code == 200}, status_code=code)

    async def chunks():
        yield raw[:768]
        for offset in range(768, len(raw), 32768):
            yield raw[offset : offset + 32768]

    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app), base_url="http://test"
    ) as client:
        response = await client.post(
            f"{path}?alt=sse&key=transport-secret",
            content=chunks(),
            headers={"authorization": "Bearer transport-secret"},
        )
        request_id = response.headers["x-request-id"]
        result = await client.get(f"/api/requests/{request_id}/payload")
        preview = await client.get(f"/api/requests/{request_id}/payload?preview=true")
        downloaded = await client.get(
            f"/api/requests/{request_id}/payload?download=true"
        )

    assert response.status_code == (
        400 if mode in {"http_error", "binary_error"} else 200
    )
    payload = result.json()["payload"]
    captured = payload["client_request"]
    displayed = preview.json()["payload"]["client_request"]
    dump_dir = log_module.get_dump_dir()
    assert (dump_dir / "latest_request.json").read_bytes() == (
        dump_dir / f"{request_id}.json"
    ).read_bytes()
    assert displayed["preview_truncated"] is True
    assert captured["body"].startswith(displayed["body"])
    assert len(displayed["body"]) <= 32768
    assert downloaded.json() == captured
    assert captured["body_bytes"] == len(raw)
    assert "transport-secret" not in json.dumps(captured)
    assert payload["body"] is None
    encoding = "base64" if mode == "binary_error" else "utf-8"
    assert captured["body_encoding"] == encoding
    assert captured["complete"] is True and captured["truncated"] is False
    assert (
        base64.b64decode(captured["body"], validate=True)
        if encoding == "base64"
        else captured["body"].encode()
    ) == raw
    latest = log_module.get_dump_dir() / "latest_request.json"
    assert json.loads(latest.read_bytes())["client_request"]["body"] == captured["body"]


async def test_partial_capture_flushes_bytes_still_waiting_in_the_spool_batch(
    monkeypatch,
):
    monkeypatch.setattr(settings, "dump_max_bytes", 1024)
    app = FastAPI()
    app.add_middleware(RequestMiddleware)
    app.include_router(operations_router)
    received = (b"a" * 65536, b"b" * 32768, b"end-of-received-prefix")

    async def chunks():
        for piece in received:
            yield piece
        yield b"not read by the endpoint"

    @app.post("/v1/messages")
    async def early_response(request: Request):
        async with aclosing(request.stream()) as body:
            for _ in range(3):
                await anext(body)
        return JSONResponse({"error": "early rejection"}, status_code=400)

    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app), base_url="http://test"
    ) as client:
        response = await client.post("/v1/messages", content=chunks())
        assert response.status_code == 400
        request_id = response.headers["x-request-id"]
        capture = await client.get(f"/api/requests/{request_id}/payload?download=true")
        data = capture.raise_for_status().json()
    assert data["complete"] is False
    assert data["truncated"] is False
    expected = b"".join(received)
    assert data["body_bytes"] == len(expected)
    assert data["body"].encode() == expected


@pytest.mark.parametrize("reply_size", [1024, 300 * 1024])
async def test_oversized_compact_capture_reads_only_a_bounded_prefix(
    monkeypatch, reply_size
):
    # The writer stores both parsed and raw response metadata before the
    # original client body. Only the larger reply crosses the first 512 KiB.
    mib = 1024 * 1024
    reply = {"text": "a" * reply_size}
    start, end = b'{\r\n "message": "', b'"\r\n}'
    raw = start + b"x" * (9 * mib - len(start) - len(end)) + end
    app = FastAPI()
    app.add_middleware(RequestMiddleware)
    app.include_router(operations_router)

    @app.post("/v1/messages")
    async def accept(request: Request):
        assert await request.body() == raw
        return JSONResponse(reply)

    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app), base_url="http://test"
    ) as client:
        created = await client.post(
            "/v1/messages", content=raw, headers={"content-type": "application/json"}
        )
        request_id = created.raise_for_status().headers["x-request-id"]
        target = log_module.get_dump_dir() / f"{request_id}.json"
        size = target.stat().st_size
        encoded = json.dumps(raw.decode()).encode()
        offset = size - len(encoded) - 1  # Opening quote + content + '"}}'.
        with target.open("rb") as source:
            prefix = source.read(offset)
        assert prefix.endswith(b'"body":"')
        metadata = json.loads(prefix + b'"}}')
        client_metadata = metadata.pop("client_request")
        del client_metadata["body"]
        assert metadata["response_body"] == reply
        assert metadata["raw_response_body"] == json.dumps(reply)
        assert size > 8 * mib
        small_header = reply_size == 1024
        assert (offset <= 512 * 1024) is small_header

        reads: list[tuple[int, int]] = []
        opened: list[BinaryIO] = []
        open_path = Path.open

        def observe(path, *args, **kwargs):
            file = open_path(path, *args, **kwargs)
            if path == target and args == ("rb",):
                opened.append(file)
                read = file.read

                def measured(n=-1):
                    reads.append((file.tell(), n))
                    return read(n)

                monkeypatch.setattr(file, "read", measured)
            return file

        monkeypatch.setattr(Path, "open", observe)
        for query in ("?preview=true", "?download=true", ""):
            reads.clear()
            opened.clear()
            result = await client.get(f"/api/requests/{request_id}/payload{query}")
            data = result.raise_for_status().json()
            if query == "?download=true":
                captured = data
                assert request_id in result.headers["content-disposition"]
            else:
                assert data["available"]
                captured = data["payload"].pop("client_request")
                assert data["payload"] == log_module._mask_json_value(metadata)
            body = captured.pop("body")
            boundary = reads.index(
                (offset, 32769 if query == "?preview=true" else 65536)
            )
            if query == "?preview=true":
                assert captured.pop("preview_truncated") is True
                assert raw.startswith(body.encode()) and 32700 < len(body) <= 32768
                assert len(reads) == boundary + 1
            else:
                assert body.encode() == raw
                assert result.content.endswith(encoded + (b"}" if query else b"}}}"))
                assert all(n == 65536 for _, n in reads[boundary:])
            assert captured == log_module._mask_json_value(client_metadata)
            assert len(opened) == 1 and opened[0].closed
            assert reads[0] == (size - 3, 3)
            assert reads[1] == (0, 512 * 1024)
            total = 0
            for pos, n in reads[1:boundary]:
                assert pos == total and n > 0
                total += n
            assert offset <= total <= (512 * 1024 if small_header else 4 * mib)
