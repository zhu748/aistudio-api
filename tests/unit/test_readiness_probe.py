"""只为固定明文探针免去 CA 加载；探活仍逐次发请求，且不跟随重定向。"""

import ssl
from types import SimpleNamespace
from unittest.mock import Mock

import certifi
import httpx
import pytest

from aistudio_api.api import routes_operations as operations
from aistudio_api.api.app import app


@pytest.mark.parametrize(
    "other_base",
    [
        None,  # 当前实际使用的地址
        "https://127.0.0.1:8081",
        "http://localhost:8081",
        "http://127.0.0.1:8082",
        "http://127.0.0.1:8081/alternate",
    ],
)
async def test_readiness_probe_trust_and_request_isolation(monkeypatch, other_base):
    if other_base is not None:
        monkeypatch.setattr(
            operations, "get_local_waa_server", lambda: {"url": other_base}
        )
    target = (other_base or "http://127.0.0.1:8081") + "/health"
    state = operations.runtime_state
    account = SimpleNamespace(id="fixture", enabled=True)
    monkeypatch.setattr(
        state, "account_service", SimpleNamespace(list_accounts=lambda: [account])
    )
    monkeypatch.setattr(
        state, "rotator", SimpleNamespace(is_account_available=lambda _: True)
    )
    monkeypatch.setattr(state, "client", object())
    monkeypatch.setattr(state, "signer_starting", True)

    async def respond(_transport, request):
        assert request.method == "GET" and str(request.url) == target
        assert "cookie" not in request.headers
        assert request.extensions["timeout"] == httpx.Timeout(3).as_dict()
        if status is None:
            raise httpx.ConnectError("fixture offline", request=request)
        return httpx.Response(
            status,
            headers={"Location": "/not-followed", "Set-Cookie": "probe=one; Path=/"},
        )

    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app), base_url="http://panel"
    ) as panel:
        factory = Mock(wraps=httpx.AsyncClient)
        bundle = Mock(wraps=certifi.where)
        monkeypatch.setattr(httpx, "AsyncClient", factory)
        monkeypatch.setattr(httpx.AsyncHTTPTransport, "handle_async_request", respond)
        monkeypatch.setattr(certifi, "where", bundle)
        starting = await panel.get("/api/ready")
        assert starting.status_code == 503 and starting.json()["signer_starting"]
        factory.assert_not_called()
        monkeypatch.setattr(state, "signer_starting", False)
        for count, status in enumerate((204, 302, None, 200), 1):
            result = await panel.get("/api/ready")
            ok = status in (200, 204)
            assert result.status_code == (200 if ok else 503)
            assert result.json()["signer_ok"] is ok
            assert result.headers["cache-control"] == "no-store"
            assert factory.call_count == count
            options = factory.call_args.kwargs
            assert options["trust_env"] is False
            verify = options.get("verify", True)
            if other_base is None:
                bundle.assert_not_called()
                assert isinstance(verify, ssl.SSLContext)
                assert verify.check_hostname and verify.verify_mode == ssl.CERT_REQUIRED
            else:
                assert verify is True
