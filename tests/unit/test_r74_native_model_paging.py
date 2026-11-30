"""Hermetic native discovery paging through the stock sync and async SDK."""

from types import SimpleNamespace
from unittest.mock import AsyncMock, Mock

import httpx
import pytest
from fastapi import FastAPI
from fastapi.testclient import TestClient
from google import genai
from google.genai import types

from aistudio_api.api import routes_models as routes
from aistudio_api.api.dependencies import get_runtime_state
from aistudio_api.infrastructure.gateway.model_discovery import model_discovery

PATH = "/v1beta/models"
BASE = "http://fixture.invalid"
NAMES = ["models/a", "models/b", "models/c", "models/a-at-stream", "models/a-at"]


@pytest.fixture
def catalog(monkeypatch):
    app = FastAPI()
    app.include_router(routes.router)
    app.dependency_overrides[get_runtime_state] = lambda: SimpleNamespace(client=None)
    rows = [{"id": "models/a"}, {"name": "b", "is_audio_model": True}, {"id": "c"}]
    get = AsyncMock(return_value=rows)
    monkeypatch.setattr(model_discovery, "get_models", get)
    monkeypatch.setattr(routes, "get_selected_variant_models", lambda: {"a", "b"})
    return app, rows, get


def options(**kwargs):
    return types.HttpOptions(base_url=BASE, api_version="v1beta", **kwargs)


def sync_transport(asgi):
    def dispatch(request):
        response = asgi.get(str(request.url), headers=dict(request.headers))
        return httpx.Response(
            response.status_code,
            content=response.content,
            headers=dict(response.headers),
        )

    return httpx.MockTransport(dispatch)


def test_sync_sdk_explicit_pages(catalog):
    app, _, get = catalog
    with (
        TestClient(app, base_url=BASE) as asgi,
        httpx.Client(transport=sync_transport(asgi)) as raw,
        genai.Client(api_key="fixture", http_options=options(httpx_client=raw)) as sdk,
    ):
        pager = sdk.models.list(config={"page_size": 2})
        assert [m.name for m in pager.page] == NAMES[:2]
        assert [m.name for m in pager] == NAMES
    assert get.await_count == 3
    assert all(not c.kwargs["force_refresh"] for c in get.await_args_list)


async def test_async_sdk_explicit_pages(catalog):
    app, _, get = catalog
    async with (
        httpx.AsyncClient(transport=httpx.ASGITransport(app=app), base_url=BASE) as raw,
        genai.Client(
            api_key="fixture", http_options=options(httpx_async_client=raw)
        ).aio as sdk,
    ):
        pager = await sdk.models.list(config={"page_size": 2})
        assert [m.name for m in pager.page] == NAMES[:2]
        assert [m.name async for m in pager] == NAMES
    assert get.await_count == 3


def test_wire_parity_and_projection(catalog, monkeypatch):
    app, _, _ = catalog
    with TestClient(app) as raw:
        full = raw.get(PATH)
        assert [m["name"] for m in full.json()["models"]] == NAMES
        for params in [{"pageSize": 0}, {"pageToken": ""}, {"pageSize": 99999}]:
            assert raw.get(PATH, params=params).content == full.content
        project = Mock(wraps=routes._to_gemini_model)
        monkeypatch.setattr(routes, "_to_gemini_model", project)
        page = {"nextPageToken": ""}
        items = []
        for length in (2, 2, 1):
            project.reset_mock()
            page = raw.get(
                PATH, params={"pageSize": 2, "pageToken": page["nextPageToken"]}
            ).json()
            items.extend(page["models"])
            assert project.call_count == length
        assert "nextPageToken" not in page
        assert items == full.json()["models"]


def test_cursor_scope_and_restart(catalog):
    app, rows, _ = catalog
    with TestClient(app) as raw:
        token = raw.get(PATH, params={"pageSize": 1}).json()["nextPageToken"]
        for params in (
            {"pageSize": "-1"},
            {"pageSize": "1.0"},
            {"pageSize": ""},
            {"pageToken": token},
            {"pageSize": 0, "pageToken": token},
            {"pageSize": 2, "pageToken": token},
            {"pageSize": 1, "pageToken": "bad"},
        ):
            assert raw.get(PATH, params=params).status_code == 400
        params = {"pageSize": 1, "pageToken": token}
        rows[1]["description"] = "new metadata"
        assert (
            raw.get(PATH, params=params).json()["models"][0]["description"]
            == "new metadata"
        )
        rows.reverse()
        assert raw.get(PATH, params=params).status_code == 400
        rows.reverse()
        rows[0]["is_image_model"] = True
        assert raw.get(PATH, params=params).status_code == 400
        rows.clear()
        assert raw.get(PATH, params={"pageSize": 1}).json() == {"models": []}


def test_effective_size_clamp(catalog):
    app, rows, _ = catalog
    rows[:] = [{"id": f"m{i}"} for i in range(1001)]
    with TestClient(app) as raw:
        page = raw.get(PATH, params={"pageSize": 12345}).json()
        assert len(page["models"]) == 1000
        last = raw.get(
            PATH, params={"pageSize": 1000, "pageToken": page["nextPageToken"]}
        ).json()
        assert [m["name"] for m in last["models"]] == ["models/m1000"]
        assert "nextPageToken" not in last


@pytest.mark.parametrize("management", [False, True])
def test_refresh_keeps_existing_branch(catalog, monkeypatch, management):
    # Stub only the already-decided management status, with no credentials.
    from aistudio_api.api import dependencies

    app, _, get = catalog
    monkeypatch.setattr(dependencies, "is_management_session", lambda _: management)
    with TestClient(app) as raw:
        result = raw.get(
            PATH,
            params={"force_refresh": "true", "pageSize": "bad", "pageToken": "ignored"},
        )
    if management:
        assert [m["name"] for m in result.json()["models"]] == NAMES
        assert "nextPageToken" not in result.json()
        get.assert_awaited_once_with(session=None, force_refresh=True)
    else:
        assert result.status_code == 403
        get.assert_not_awaited()
