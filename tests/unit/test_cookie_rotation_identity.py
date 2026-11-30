"""Cookie rotation matches canonical auth files and finishes writes on cancellation."""

import asyncio
import threading
from unittest.mock import AsyncMock

import pytest

from aistudio_api.application.account_service import AccountService
from aistudio_api.infrastructure.account import cookie_parser
from aistudio_api.infrastructure.account.account_store import AccountStore
from aistudio_api.infrastructure.gateway.session import GatewaySession, SessionContext


@pytest.mark.parametrize("active_kind", ["target", "sibling", "prefix", "external"])
async def test_rotation_updates_only_the_matching_session(
    tmp_path, monkeypatch, active_kind
):
    store = AccountStore(accounts_dir=tmp_path / "accounts")
    for account_id, anchor in [
        ("acc", "shared"),
        ("sibling", "shared"),
        ("acc_long", "other"),
    ]:
        store.save_account(
            name=account_id,
            email=None,
            account_id=account_id,
            storage_state={
                "cookies": [
                    {"name": "SAPISID", "value": anchor},
                    {"name": "__Secure-1PSIDTS", "value": "old"},
                ]
            },
        )

    active_id = {
        "target": "acc",
        "sibling": "sibling",
        "prefix": "acc_long",
        "external": "acc",
    }[active_kind]
    active_path = store.get_auth_path(active_id)
    assert active_path is not None
    if active_kind == "external":
        # Even the exact account directory name is insufficient outside the store.
        active_path = tmp_path / "external" / "acc" / "auth.json"
    session = GatewaySession()
    session.set_ready_context(
        SessionContext(
            auth_file=str(active_path),
            cookies={
                "SAPISID": "shared"
                if active_kind in {"target", "sibling"}
                else "other",
                "__Secure-1PSIDTS": "old",
            },
        )
    )

    async def rotate(cookies, **kwargs):
        cookies["__Secure-1PSIDTS"] = "new"
        return {"ok": True, "updated": ["__Secure-1PSIDTS"]}

    monkeypatch.setattr(
        cookie_parser, "rotate_google_cookies", AsyncMock(side_effect=rotate)
    )
    try:
        result = await AccountService(store).rotate_account_cookies("acc", session)
        assert result["ok"] is True
        assert session.active_context is not None
        expected = "new" if active_kind in {"target", "sibling"} else "old"
        assert session.active_context.cookies["__Secure-1PSIDTS"] == expected
        assert (
            cookie_parser.load_cookies_from_auth_file(store.get_auth_path("acc"))[
                "__Secure-1PSIDTS"
            ]
            == "new"
        )
    finally:
        await session.close()


@pytest.mark.parametrize("statuses", [(429,), (403, 429)])
async def test_cookie_rotation_stops_sibling_retries_on_429(
    tmp_path, monkeypatch, statuses
):
    store = AccountStore(accounts_dir=tmp_path / "accounts")
    for account_id in ("target", "sibling-1", "sibling-2"):
        store.save_account(
            name=account_id,
            email=None,
            account_id=account_id,
            storage_state={"cookies": [{"name": "SAPISID", "value": "shared"}]},
        )

    rotate = AsyncMock(
        side_effect=[{"ok": False, "status": code, "updated": []} for code in statuses]
    )
    monkeypatch.setattr(cookie_parser, "rotate_google_cookies", rotate)
    result = await AccountService(store).rotate_account_cookies("target")
    assert result["ok"] is False
    assert result["status"] == 429
    assert rotate.await_count == len(statuses)


async def test_cancelling_rotation_drains_the_offloaded_write_and_session_update(
    tmp_path, monkeypatch
):
    store = AccountStore(accounts_dir=tmp_path / "accounts")
    store.save_account(
        name="fixture",
        email=None,
        account_id="acc",
        storage_state={"cookies": [{"name": "__Secure-1PSIDTS", "value": "old"}]},
    )
    auth_path = store.get_auth_path("acc")
    assert auth_path is not None
    session = GatewaySession()
    session.set_ready_context(SessionContext(auth_file=str(auth_path), cookies={}))

    loop = asyncio.get_running_loop()
    loop_thread = threading.get_ident()
    writing = asyncio.Event()
    proceed = threading.Event()
    original = store.update_account_cookies

    def slow_write(*args, **kwargs):
        assert threading.get_ident() != loop_thread
        loop.call_soon_threadsafe(writing.set)
        assert proceed.wait(3)
        return original(*args, **kwargs)

    async def rotate(cookies, **kwargs):
        cookies["__Secure-1PSIDTS"] = "new"
        return {"ok": True, "updated": ["__Secure-1PSIDTS"]}

    monkeypatch.setattr(store, "update_account_cookies", slow_write)
    monkeypatch.setattr(cookie_parser, "rotate_google_cookies", rotate)
    task = asyncio.create_task(
        AccountService(store).rotate_account_cookies("acc", session)
    )
    try:
        await asyncio.wait_for(writing.wait(), timeout=3)
        task.cancel()
        await asyncio.sleep(0)
        assert not task.done()
        proceed.set()
        with pytest.raises(asyncio.CancelledError):
            await task
        assert (
            cookie_parser.load_cookies_from_auth_file(auth_path)["__Secure-1PSIDTS"]
            == "new"
        )
        assert session.active_context is not None
        assert session.active_context.cookies["__Secure-1PSIDTS"] == "new"
    finally:
        proceed.set()
        await asyncio.gather(task, return_exceptions=True)
        await session.close()
