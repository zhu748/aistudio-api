"""A model upload's error and history do not depend on HTTP body framing."""

import json

import httpx
import pytest
from test_client_disconnect import isolated_history as isolated_history
from test_keepalive import request_for

from aistudio_api.api.app import app
from aistudio_api.api.dependencies import get_client
from aistudio_api.api.state import runtime_state
from aistudio_api.config import settings
from aistudio_api.infrastructure.request_context import active_requests
from aistudio_api.infrastructure.request_history import request_history

_LIMIT = 1024
_REASON = "Request body exceeds configured limit"
_SURFACES = ("chat", "responses", "claude", "gemini", "gemini-stream", "gemini-count")


def _request(surface):
    if surface.startswith("gemini"):
        path, payload = request_for("gemini", surface == "gemini-stream")
        if surface == "gemini-count":
            path = path.replace(":generateContent", ":countTokens")
        return path, payload
    return request_for(surface, False)


async def _chunks(body, count):
    for i in range(count):
        yield body[i * len(body) // count : (i + 1) * len(body) // count]


@pytest.fixture
async def client(monkeypatch, isolated_history):
    monkeypatch.setattr(settings, "max_request_bytes", _LIMIT)
    monkeypatch.setattr(settings, "max_concurrent_requests", 1)

    def no_dispatch():
        pytest.fail("Body rejection should precede model client resolution")

    monkeypatch.setitem(app.dependency_overrides, get_client, no_dispatch)
    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app),
        base_url="http://test",
        headers={"Content-Type": "application/json"},
    ) as client:
        yield client
    assert not active_requests() and runtime_state.request_memory.used == 0


def _assert_history(response, status, reason):
    row = request_history().get(response.headers["x-request-id"])
    assert row is not None
    assert (row["status_code"], row["result"], row["error"]) == (
        status,
        "error",
        reason,
    )
    assert row["attempts"] == []
    assert not active_requests() and runtime_state.request_memory.used == 0


@pytest.mark.parametrize("surface", _SURFACES)
@pytest.mark.parametrize("parts", [0, 1, 4], ids=["content-length", "one", "four"])
async def test_model_body_rejection(client, surface, parts):
    path, payload = _request(surface)
    body = json.dumps(payload).encode().ljust(_LIMIT + 1)
    response = await client.post(path, content=_chunks(body, parts) if parts else body)
    assert response.request.headers.get("content-length") == (
        None if parts else str(_LIMIT + 1)
    )
    assert response.status_code == 413, response.text
    if surface.startswith("gemini"):
        expected = {
            "error": {"code": 413, "message": _REASON, "status": "INVALID_ARGUMENT"}
        }
    elif surface == "claude":
        expected = {
            "type": "error",
            "error": {"type": "request_too_large", "message": _REASON},
        }
    else:
        expected = {
            "error": {
                "code": 413,
                "message": _REASON,
                "param": None,
                "type": "invalid_request_error",
            }
        }
    assert response.json() == expected
    _assert_history(response, 413, _REASON)


async def test_unmarked_parser_errors_stay_distinct(client, monkeypatch):
    path = "/v1/responses"
    # Exactly at the cap, JSON validation, not the receive limit, owns the error.
    invalid_json = await client.post(
        path, content=_chunks(b'{"input":'.ljust(_LIMIT), 4)
    )
    assert invalid_json.status_code == 400
    assert invalid_json.json()["error"]["code"] == 400
    assert "JSON decode error" in invalid_json.json()["error"]["message"]

    invalid_encoding = await client.post(path, content=_chunks(b"\xff", 1))
    assert invalid_encoding.status_code == 400
    assert invalid_encoding.json() == {"detail": "There was an error parsing the body"}

    # Body schema validation follows dependency resolution. No real client is used.
    monkeypatch.setitem(app.dependency_overrides, get_client, lambda: object())
    wrong_type = await client.post(path, content=_chunks(b"[]", 1))
    assert wrong_type.status_code == 400
    assert wrong_type.json()["error"]["type"] == "invalid_request_error"


async def test_receive_memory_rejection_keeps_precedence(client, monkeypatch):
    # The first 256 bytes fit, but the second chunk runs out of shared memory
    # before the upload crosses the per-request limit. Release that reservation.
    monkeypatch.setattr(runtime_state.request_memory, "limit", 4 * 256)
    path, payload = _request("responses")
    body = json.dumps(payload).encode().ljust(_LIMIT + 1)
    response = await client.post(path, content=_chunks(body, 4))
    assert response.status_code == 503, response.text
    detail = "Gateway in-flight memory budget exhausted"
    assert response.json()["error"] == {
        "code": 503,
        "message": detail,
        "param": None,
        "type": "api_error",
    }
    _assert_history(response, 503, detail)
