"""Whole-cookie-group preview/delete on the actual ASGI routes and isolated registry."""

from __future__ import annotations

import asyncio
import json
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path
from threading import Event
from unittest.mock import AsyncMock, MagicMock, call

import httpx
import pytest

from aistudio_api.api.app import app
from aistudio_api.api.state import runtime_state
from aistudio_api.application.account_service import AccountService
from aistudio_api.config import settings
from aistudio_api.infrastructure.account.account_store import AccountStore


def _save(store, account_id, cid: str | None = "inside", *, enabled=True):
    return store.save_account(
        name=f"Name {account_id}",
        email=None,
        storage_state={"cookies": []},
        account_id=account_id,
        cookie_id=cid,
        enabled=enabled,
    )


def _disk(root: Path):
    return {
        str(p.relative_to(root)): (p.stat().st_mtime_ns, p.read_bytes())
        for p in root.rglob("*")
        if p.is_file()
    }


@pytest.fixture
async def pool(tmp_path, monkeypatch):
    store = AccountStore(tmp_path / "accounts")
    rotator = MagicMock()
    gateway = MagicMock()
    gateway.session.switch_auth = AsyncMock()
    monkeypatch.setattr(runtime_state, "account_service", AccountService(store))
    monkeypatch.setattr(runtime_state, "rotator", rotator)
    monkeypatch.setattr(runtime_state, "client", gateway)
    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app), base_url="http://local.test"
    ) as client:
        yield store, client, rotator, gateway.session.switch_auth


@pytest.mark.parametrize(
    "change",
    ["join", "leave", "swap", "keep-id-recreate", "move-in", "move-out", "all-gone"],
)
async def test_conflict_precedes_all_disk_and_runtime_changes(pool, tmp_path, change):
    store, client, rotator, switch = pool
    _save(store, "A", enabled=False)
    original = _save(store, "B")
    _save(store, "C", "other")
    path = "/api/accounts/group/inside/members"
    old = (await client.get(path)).json()
    assert old["members"] == [
        {"id": "A", "name": "Name A"},
        {"id": "B", "name": "Name B"},
    ]
    if change in {"leave", "swap", "keep-id-recreate", "all-gone"}:
        assert store.delete_account("B")
    if change in {"join", "swap"}:
        _save(store, "D")
    elif change == "keep-id-recreate":
        assert _save(store, "B").created_at != original.created_at
    elif change == "move-in":
        _save(store, "C")
    elif change == "move-out":
        _save(store, "B", "other")
    elif change == "all-gone":
        assert store.delete_account("A")
    # A disabled active id would normally trigger a disk write in get_active_account().
    before = _disk(tmp_path)
    resp = await client.delete(path, params={"expected_revision": old["revision"]})
    assert resp.status_code == 409 and "重新核对" in resp.json()["error"]["message"]
    assert _disk(tmp_path) == before
    rotator.remove_account.assert_not_called()
    switch.assert_not_awaited()
    new = await client.get(path)
    if change == "all-gone":
        assert new.status_code == 404
    else:
        assert new.status_code == 200 and old["revision"] != new.json()["revision"]
    assert _disk(tmp_path) == before


@pytest.mark.parametrize("prefix", ["/api/accounts", "/accounts"])
async def test_required_precondition_and_legacy_compatibility(pool, tmp_path, prefix):
    store, client, rotator, switch = pool
    _save(store, "other", "other")
    _save(store, "B")
    path = prefix + "/group/inside"
    read = await client.get(path + "/members")
    assert read.status_code == 200 and "no-store" in read.headers["cache-control"]
    revision = read.json()["revision"]
    before = _disk(tmp_path)
    assert (await client.delete(path + "/members")).status_code == 400
    for wrong in [
        "",
        "not-a-revision",
        revision[:-1],
        (await client.get(prefix + "/group/other/members")).json()["revision"],
    ]:
        assert (
            await client.delete(path + "/members", params={"expected_revision": wrong})
        ).status_code == 409
    assert _disk(tmp_path) == before
    assert (await client.delete(path)).json() == {"deleted": 1}
    assert (await client.delete(path)).json() == {"deleted": 0}
    assert (
        await client.delete(path + "/members", params={"expected_revision": revision})
    ).status_code == 409
    assert sorted(store.account_id_index()) == ["other"]
    rotator.remove_account.assert_called_once_with("B")
    switch.assert_not_awaited()


async def test_preview_and_confirm_keep_account_auth_dependencies(
    pool, tmp_path, monkeypatch
):
    store, client, _, _ = pool
    _save(store, "A")
    path = "/api/accounts/group/inside/members"
    revision = (await client.get(path)).json()["revision"]
    monkeypatch.setattr(settings, "web_password", "fixture-test-only")
    before = _disk(tmp_path)
    assert (await client.get(path)).status_code == 401
    assert (
        await client.delete(path, params={"expected_revision": revision})
    ).status_code == 401
    assert _disk(tmp_path) == before


@pytest.mark.parametrize("remaining", ["enabled", "disabled", "none"])
async def test_success_and_active_session_only_after_membership_committed(
    pool, tmp_path, remaining
):
    store, client, rotator, switch = pool
    _save(store, "A")
    _save(store, "B", enabled=False)
    if remaining != "none":
        _save(store, "C", "other", enabled=remaining == "enabled")
    path = "/api/accounts/group/inside/members"
    before = (await client.get(path)).json()
    store.update_account("A", "Renamed")
    store.update_account_notes("B", "Reviewed")
    store.update_account_group("B", "other-business-tag")
    store.toggle_account_enabled("B", True)
    store.set_active_account("B")
    now = (await client.get(path)).json()
    assert (
        now["revision"] == before["revision"] and now["members"][0]["name"] == "Renamed"
    )

    def lock_is_free():
        if store._lock.acquire(blocking=False):
            store._lock.release()
            return True
        return False

    async def switched(_path):
        # Prove a different thread can use the AccountStore while the gateway awaits.
        assert await asyncio.to_thread(lock_is_free)

    switch.side_effect = switched
    response = await client.delete(
        path, params={"expected_revision": before["revision"]}
    )
    assert response.status_code == 200 and response.json() == {"deleted": 2}
    assert sorted(p.name for p in (tmp_path / "accounts").iterdir() if p.is_dir()) == (
        [] if remaining == "none" else ["C"]
    )
    reg = json.loads((tmp_path / "accounts/registry.json").read_bytes())
    assert set(reg["accounts"]) == (set() if remaining == "none" else {"C"})
    assert store.account_id_index() == set(reg["accounts"])
    assert rotator.remove_account.call_args_list == [call("A"), call("B")]
    active = await client.get("/api/accounts/active")
    if remaining == "enabled":
        assert active.status_code == 200 and active.json()["id"] == "C"
        switch.assert_awaited_once_with(str(tmp_path / "accounts/C/auth.json"))
    else:
        assert (
            active.status_code == 404
            and active.json()["error"]["message"] == "没有活跃账号"
        )
        switch.assert_awaited_once_with(None)


@pytest.mark.parametrize("timestamp", ["2026-01-02T03:04:59.987654+00:00", ""])
async def test_legacy_cookie_fallback_agrees_with_list_and_paths(
    pool, tmp_path, timestamp
):
    store, client, _, _ = pool
    _save(store, "legacy", None)
    _save(store, "second", None)
    # Registry from older versions with no cookie_id and possibly no creation minute.
    regpath = tmp_path / "accounts/registry.json"
    data = json.loads(regpath.read_text())
    for a in data["accounts"].values():
        a.pop("cookie_id")
        a["created_at"] = timestamp
    regpath.write_text(json.dumps(data))
    store._registry = None
    listed = (await client.get("/api/accounts")).json()
    group_id = listed[0]["cookie_id"]
    assert group_id == ("cookie_2026-01-02T03:04" if timestamp else "cookie_legacy")
    members = [a["id"] for a in listed if a["cookie_id"] == group_id]
    path = f"/api/accounts/group/{group_id}/members"
    view = (await client.get(path)).json()
    assert [a["id"] for a in view["members"]] == members
    assert (
        await client.delete(path, params={"expected_revision": view["revision"]})
    ).json() == {"deleted": len(members)}


def test_member_cannot_join_between_revision_check_and_last_deletion(
    tmp_path, monkeypatch
):
    store = AccountStore(tmp_path / "accounts")
    _save(store, "A")
    _save(store, "B")
    revision = store.preview_cookie_group("inside").revision
    entered, contended = Event(), Event()
    delete = store.delete_account

    def pause_inside_batch(account_id):
        if account_id == "A":
            entered.set()
            assert contended.wait(5)
        return delete(account_id)

    def join_from_other_thread():
        assert entered.wait(5)
        free = store._lock.acquire(blocking=False)
        if free:
            store._lock.release()
        contended.set()
        assert not free
        return _save(store, "late")

    monkeypatch.setattr(store, "delete_account", pause_inside_batch)
    with ThreadPoolExecutor(max_workers=1) as pool:
        writer = pool.submit(join_from_other_thread)
        assert store.delete_cookie_group("inside", revision) == (["A", "B"], True)
        assert writer.result(timeout=5).id == "late"
    assert store.account_id_index() == {"late"}


async def test_cold_preview_and_refusal_do_not_reconcile_or_prime_the_cache(
    pool, tmp_path
):
    store, client, _, _ = pool
    _save(store, "A")
    _save(store, "B")
    # Normal cold load must repair registry tier/email from the account metadata.
    meta = tmp_path / "accounts/A/meta.json"
    data = json.loads(meta.read_bytes())
    data.update(tier="Pro", email="fixture@example.invalid")
    meta.write_text(json.dumps(data))
    store._registry = None
    path = "/api/accounts/group/inside/members"
    before = _disk(tmp_path)
    preview = await client.get(path)
    assert preview.status_code == 200 and len(preview.json()["members"]) == 2
    assert store._registry is None and _disk(tmp_path) == before
    res = await client.delete(path, params={"expected_revision": "0" * 64})
    assert (
        res.status_code == 409 and store._registry is None and _disk(tmp_path) == before
    )
    # The next ordinary access still performs its existing reconciliation.
    normal = await client.get("/api/accounts")
    assert normal.json()[0]["tier"] == "Pro" and _disk(tmp_path) != before
    assert (await client.get(path)).json()["revision"] == preview.json()["revision"]
    store._registry = None
    removed = await client.delete(
        path, params={"expected_revision": preview.json()["revision"]}
    )
    assert removed.status_code == 200 and removed.json() == {"deleted": 2}


def test_cold_corrupt_registry_fails_without_quarantine_on_preview_only(tmp_path):
    store = AccountStore(tmp_path / "accounts")
    reg = tmp_path / "accounts/registry.json"
    reg.write_bytes(b"not a registry")
    before = _disk(tmp_path)
    with pytest.raises(RuntimeError, match="未执行删除或隔离"):
        store.preview_cookie_group("inside")
    with pytest.raises(RuntimeError, match="未执行删除或隔离"):
        store.delete_cookie_group("inside", "0" * 64)
    assert _disk(tmp_path) == before and not store._corrupt_registry
    with pytest.raises(RuntimeError, match="隔离"):
        store.list_accounts()
    assert not reg.exists() and len(list(reg.parent.glob("registry.corrupt.*"))) == 1


@pytest.mark.parametrize("swap", [False, True])
def test_guard_waits_for_in_progress_membership_writer(tmp_path, monkeypatch, swap):
    store = AccountStore(tmp_path / "accounts")
    _save(store, "A")
    _save(store, "B")
    revision = store.preview_cookie_group("inside").revision
    if swap:
        store.delete_account("B")
    entered, contended = Event(), Event()
    save = store._save_account_locked

    def pause_in_save(**kwargs):
        entered.set()
        assert contended.wait(5)
        return save(**kwargs)

    monkeypatch.setattr(store, "_save_account_locked", pause_in_save)
    with ThreadPoolExecutor(max_workers=1) as pool:
        writer = pool.submit(_save, store, "C")
        assert entered.wait(5)
        free = store._lock.acquire(blocking=False)
        if free:
            store._lock.release()
        contended.set()
        assert not free
        assert store.delete_cookie_group("inside", revision) is None
        assert writer.result(timeout=5).id == "C"
    expected = {"A", "C"} if swap else {"A", "B", "C"}
    assert store.account_id_index() == expected
    assert {p.name for p in (tmp_path / "accounts").iterdir() if p.is_dir()} == expected


def test_inconsistent_registry_identity_cannot_target_another_member(tmp_path):
    store = AccountStore(tmp_path / "accounts")
    _save(store, "A")
    _save(store, "B", "other")
    good = store.preview_cookie_group("inside").revision
    reg = tmp_path / "accounts/registry.json"
    data = json.loads(reg.read_bytes())
    data["accounts"]["A"]["id"] = "B"
    reg.write_text(json.dumps(data))
    store._registry = None
    before = _disk(tmp_path)
    with pytest.raises(RuntimeError, match="ID 不一致"):
        store.preview_cookie_group("inside")
    with pytest.raises(RuntimeError, match="ID 不一致"):
        store.delete_cookie_group("inside", good)
    assert _disk(tmp_path) == before
