"""Validate import preflight, export metadata, and reimports against local storage."""

from __future__ import annotations

import json
from types import SimpleNamespace
from unittest.mock import AsyncMock, Mock, call

import httpx
import pytest

from aistudio_api.api import routes_account_imports
from aistudio_api.api.app import app
from aistudio_api.api.dependencies import get_account_service, get_runtime_state
from aistudio_api.application.account_service import AccountService
from aistudio_api.config import settings
from aistudio_api.infrastructure.account.account_store import AccountStore

_FORMS = ("accounts", "content", "file_path", "paste-object", "paste-array")
_ALPHA = {
    "name": "Alpha",
    "email": "alpha@example.invalid",
    "cookies": "SID=a",
    "tier": "Pro",
}
_BRAVO = {
    "name": "Bravo",
    "email": "bravo@example.invalid",
    "cookies": "SID=b",
    "tier": "Free",
}


def _files(directory):
    return {
        path.relative_to(directory): path.read_bytes() if path.is_file() else None
        for path in directory.rglob("*")
    }


@pytest.fixture
async def panel(tmp_path, monkeypatch):
    accounts_dir = tmp_path / "accounts"
    service = AccountService(AccountStore(accounts_dir))
    rotator, session = Mock(), AsyncMock()
    runtime = SimpleNamespace(rotator=rotator, client=SimpleNamespace(session=session))
    monkeypatch.setitem(app.dependency_overrides, get_account_service, lambda: service)
    monkeypatch.setitem(app.dependency_overrides, get_runtime_state, lambda: runtime)
    monkeypatch.setattr(settings, "web_password", "test-bundle")
    monkeypatch.setenv("AISTUDIO_IMPORT_ROOTS", str(tmp_path))
    email = AsyncMock(return_value="discovered@example.invalid")
    tier = AsyncMock(return_value="Plus")
    monkeypatch.setattr(routes_account_imports, "probe_account_email", email)
    monkeypatch.setattr(routes_account_imports, "probe_account_benefit_tier", tier)

    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app, raise_app_exceptions=False),
        base_url="http://test",
        headers={"Authorization": "Bearer test-bundle"},
    ) as client:

        async def submit(form, rows):
            if form.startswith("paste-"):
                value = rows if form == "paste-array" else {"accounts": rows}
                return await client.post(
                    "/api/accounts/import-cookies", json={"cookies": json.dumps(value)}
                )
            if form == "accounts":
                payload = {"accounts": rows}
            elif form == "content":
                payload = {"content": json.dumps({"accounts": rows})}
            else:
                path = tmp_path / "bundle.json"
                path.write_text(json.dumps({"profiles": rows}), encoding="utf-8")
                payload = {"file_path": str(path)}
            return await client.post("/api/accounts/import-bundle", json=payload)

        yield SimpleNamespace(
            submit=submit,
            client=client,
            service=service,
            directory=accounts_dir,
            rotator=rotator,
            session=session,
            email=email,
            tier=tier,
        )


@pytest.mark.parametrize("form", _FORMS)
@pytest.mark.parametrize("bad_first", [False, True])
@pytest.mark.parametrize("existing", [False, True])
async def test_invalid_proxy_leaves_no_account_or_runtime_changes(
    panel, form, bad_first, existing
):
    if existing:
        panel.service.save_account_from_cookies(
            name="Original",
            email=_ALPHA["email"],
            storage_state={"cookies": [{"name": "SID", "value": "original"}]},
            notes="Keep this account",
            proxy_url="http://localhost:3128",
        )
    before_files = _files(panel.directory)
    before_accounts = [row.to_dict() for row in panel.service.list_accounts()]
    before_active = panel.service.get_active_account()
    # The second good row would normally discover its email. NID parses to no
    # retained cookies, but its non-empty source still requires proxy validation.
    rows = [_ALPHA, {"name": "Needs discovery", "cookies": "SID=other"}]
    rows.insert(
        0 if bad_first else len(rows),
        {**_BRAVO, "cookies": "NID=ignored", "proxy_url": "invalid address"},
    )
    response = await panel.submit(form, rows)
    assert response.status_code == 400
    assert response.json()["error"] == {
        "code": 400,
        "message": "代理地址格式无法识别",
        "status": "INVALID_ARGUMENT",
    }
    assert _files(panel.directory) == before_files
    assert [row.to_dict() for row in panel.service.list_accounts()] == before_accounts
    assert panel.service.get_active_account() == before_active
    assert not panel.rotator.mock_calls and not panel.session.mock_calls
    panel.email.assert_not_awaited()
    panel.tier.assert_not_awaited()


async def test_invalid_proxy_does_not_even_repair_missing_active_id(panel):
    # A cold get_active_account() would select and persist the enabled account.
    registry = panel.directory / "registry.json"
    registry.write_text(
        json.dumps(
            {
                "active_account_id": None,
                "accounts": {"seed": {"id": "seed", "name": "Seed"}},
            }
        ),
        encoding="utf-8",
    )
    before = _files(panel.directory)
    response = await panel.submit(
        "accounts", [{**_BRAVO, "proxy_url": "invalid address"}]
    )
    assert response.status_code == 400
    assert _files(panel.directory) == before


@pytest.mark.parametrize("form", _FORMS)
async def test_valid_rows_keep_proxy_precedence_order_dedupe_and_activation(
    panel, form
):
    skipped = {**_BRAVO, "cookies": "", "proxy_url": "invalid address"}
    a = {**_ALPHA, "cookies": "127.0.0.1:8081+SID=a", "proxy_url": "  "}
    b = {**_BRAVO, "cookies": "127.0.0.1:8082|SID=b", "proxy_url": "127.0.0.1:8083"}
    replacement = {**_ALPHA, "name": "Alpha 2", "cookies": "SID=new"}
    response = await panel.submit(
        form, [skipped, a, {"cookies": "NID=discard"}, b, replacement]
    )
    assert response.status_code == 200
    result = response.json()
    persisted = panel.service.list_accounts()
    first, second = (
        next(row for row in persisted if row.email == target["email"])
        for target in (_ALPHA, _BRAVO)
    )
    assert len(persisted) == 2 and first.name == "Alpha 2" and second.name == "Bravo"
    assert (first.proxy_url, second.proxy_url) == (
        "http://127.0.0.1:8081",
        "http://127.0.0.1:8083",
    )
    auth = panel.directory / first.id / "auth.json"
    assert json.loads(auth.read_bytes()) == {
        "cookies": [{"name": "SID", "value": "new"}]
    }
    assert panel.service.get_active_account().id == first.id
    if form.startswith("paste-"):
        assert result == {
            "account_id": first.id,
            "name": "已成功批量导入 3 个账号",
            "cookie_count": 3,
            "auth_user": "0",
            "tier": "Free",
            "proxy_url": None,
        }
    else:
        assert result["imported_count"] == 3
        assert [(a["id"], a["name"]) for a in result["accounts"]] == [
            (first.id, "Alpha"),
            (second.id, "Bravo"),
            (first.id, "Alpha 2"),
        ]
    expected = [
        c
        for account_id in (first.id, second.id, first.id)
        for c in (call.add_account(account_id), call.clear_cooldown(account_id))
    ]
    assert panel.rotator.mock_calls == expected
    panel.session.switch_auth.assert_awaited_once_with(str(auth))
    panel.session.ensure_ready.assert_awaited_once_with()


@pytest.mark.parametrize("form", _FORMS)
async def test_only_empty_raw_cookies(panel, form):
    response = await panel.submit(
        form, [{"cookies": "", "proxy_url": "invalid address"}]
    )
    if form == "accounts":
        assert response.status_code == 200 and response.json() == {
            "imported_count": 0,
            "accounts": [],
        }
    else:
        assert response.status_code == 400
        assert "代理" not in response.json()["error"]["message"]
    assert not panel.service.list_accounts() and not panel.rotator.mock_calls


@pytest.mark.parametrize(
    "value",
    [
        "SID=solo",
        [{"name": "SID", "value": "solo"}, {"cookies": "SID=not-an-account"}],
        {"cookies": {"SID": "solo"}, "accounts": []},
        {"cookies": "SID=solo", "profiles": [_BRAVO]},
    ],
)
async def test_nonbundle_paste_remains_single_cookie_import(panel, value):
    response = await panel.client.post(
        "/api/accounts/import-cookies",
        json={
            **_ALPHA,
            "cookies": value if isinstance(value, str) else json.dumps(value),
        },
    )
    assert response.status_code == 200
    result = response.json()
    assert result["cookie_count"] == 1 and result["name"] == _ALPHA["name"]
    assert json.loads(
        (panel.directory / result["account_id"] / "auth.json").read_bytes()
    ) == {"cookies": [{"name": "SID", "value": "solo"}]}


async def test_recognized_bundle_write_failure_cannot_fall_back_to_single_import(
    panel, monkeypatch
):
    save = panel.service.save_account_from_cookies

    def fail_second(**fields):
        if fields["name"] == _BRAVO["name"]:
            raise OSError("simulated write failure")
        return save(**fields)

    monkeypatch.setattr(panel.service, "save_account_from_cookies", fail_second)
    response = await panel.submit("paste-object", [_ALPHA, _BRAVO])
    assert response.status_code == 500
    # No filesystem-transaction guarantee: the first successful write remains,
    # but the rejected wrapper must not create an additional, spurious account.
    assert [row.name for row in panel.service.list_accounts()] == [_ALPHA["name"]]


async def _listed_metadata(panel):
    def metadata(row):
        return row["auth_user"], row["tier"]

    listed = await panel.client.get("/api/accounts")
    assert listed.status_code == 200
    rows = {a["id"]: metadata(a) for a in listed.json()}
    assert rows == {
        p.parent.name: metadata(json.loads(p.read_bytes()))
        for p in panel.directory.glob("*/meta.json")
    }
    return rows


@pytest.mark.parametrize("form", ["content", "file_path"])
async def test_raw_export_fields_before_probe_and_save(panel, form):
    cases = [
        ({"authUser": 4, "g1Tier": "tier1"}, "4", "Pro"),
        ({"authUser": 0, "g1Tier": "TiEr2"}, "0", "Ultra"),
        ({"g1Tier": "TIER0"}, "0", "Free"),
        (
            {"auth_user": "", "authUser": 2, "tier": "", "g1Tier": "NewPlan"},
            "2",
            "NewPlan",
        ),
        (
            {"auth_user": "0", "authUser": 4, "tier": "TIER2", "g1Tier": "TIER1"},
            "0",
            "TIER2",
        ),
        ({"auth_user": 0, "authUser": 4, "tier": "Legacy"}, "0", "Legacy"),
        ({"authUser": 6}, "6", "Plus"),
    ]
    rows = [
        {"email": f"case{i}@example.invalid", "cookies": "fixture=export", **fields}
        for i, (fields, _, _) in enumerate(cases)
    ]
    response = await panel.submit(form, rows)
    assert response.status_code == 200
    saved = response.json()["accounts"]
    expected = [(index, tier) for _, index, tier in cases]
    assert [(a["auth_user"], a["tier"]) for a in saved] == expected
    assert await _listed_metadata(panel) == dict(
        zip((a["id"] for a in saved), expected, strict=True)
    )
    panel.tier.assert_awaited_once_with(
        {"fixture": "export"}, auth_user="6", proxy_url=None
    )
    panel.email.assert_not_awaited()


@pytest.mark.parametrize("form", _FORMS)
@pytest.mark.parametrize("tier_fields", [{}, {"tier": ""}])
async def test_absent_bundle_tier_keeps_route_default(panel, form, tier_fields):
    row = {
        "email": _ALPHA["email"],
        "cookies": "fixture=export",
        "auth_user": "4",
        **tier_fields,
    }
    response = await panel.submit(form, [row])
    assert response.status_code == 200
    raw = form in ("content", "file_path")
    assert list((await _listed_metadata(panel)).values()) == [
        ("4", "Plus" if raw else "Free")
    ]
    assert panel.tier.await_count == int(raw)


@pytest.mark.parametrize(
    "order", [("content", "paste-object"), ("paste-object", "content")]
)
@pytest.mark.parametrize("with_legacy", [False, True])
async def test_export_reimport_reuses_id_without_migrating_legacy_rows(
    panel, order, with_legacy
):
    row = {
        "email": "same@example.invalid",
        "cookies": "fixture=export",
        "authUser": 4,
        "g1Tier": "TIER1",
    }
    previous = {}
    legacy_snapshot = None
    if with_legacy:
        old = panel.service.save_account_from_cookies(
            name="Legacy",
            email=row["email"],
            auth_user="0",
            tier="Ultra",
            notes="Keep",
            storage_state={"cookies": [{"name": "fixture", "value": "legacy"}]},
        )
        previous[old.id] = ("0", "Ultra")
        directory = panel.directory / old.id
        legacy_snapshot = directory, _files(directory)
    ids = []
    for form in order:
        response = await panel.submit(form, [row])
        assert response.status_code == 200
        body = response.json()
        account_id = (
            body["account_id"] if form == "paste-object" else body["accounts"][0]["id"]
        )
        ids.append(account_id)
        assert await _listed_metadata(panel) == {**previous, account_id: ("4", "Pro")}
        if legacy_snapshot is not None:
            directory, before = legacy_snapshot
            assert _files(directory) == before
    assert ids[0] == ids[1]
    panel.tier.assert_not_awaited()


@pytest.mark.parametrize("form", _FORMS)
@pytest.mark.parametrize(
    "invalid",
    [
        {"color": "blue=1", "size": "large"},
        [{"name": "color", "value": "blue=1"}],
        '{"color":"blue=1","size":"large"}',
        '\ufeff{"color":"blue=1","size":"large"}',
        'Cookie: \ufeff{"color":"blue=1"}',
        json.dumps({"cookie": '\ufeff{"color":"blue=1"}'}),
        json.dumps({"cookies": 'Cookie: \ufeff{"color":"blue=1"}'}),
        '{"cookies":{"color":{"unexpected":"blue=1"}}}',
        '[{"name":"color","value":"blue=1"},{"unexpected":"size"}]',
    ],
)
async def test_invalid_bundle_cookie_field_cannot_overwrite_saved_accounts(
    panel, form, invalid
):
    assert (await panel.submit("accounts", [_ALPHA, _BRAVO])).status_code == 200
    before = _files(panel.directory)
    prior = [row.to_dict() for row in panel.service.list_accounts()]
    panel.rotator.reset_mock()
    panel.session.reset_mock()
    # The first valid row would replace Alpha's saved state if validation
    # were postponed until the second row. The second targets Bravo's old ID.
    result = await panel.submit(
        form,
        [
            {**_ALPHA, "cookies": "shade=red", "name": "Replace Alpha"},
            {**_BRAVO, "cookies": invalid, "name": "Replace Bravo"},
        ],
    )
    assert result.status_code == 400
    assert _files(panel.directory) == before
    reopened = AccountService(AccountStore(panel.directory))
    assert [row.to_dict() for row in reopened.list_accounts()] == prior
    assert not panel.rotator.mock_calls and not panel.session.mock_calls
    panel.email.assert_not_awaited()
    panel.tier.assert_not_awaited()


@pytest.mark.parametrize(
    "value",
    [
        "color=blue=1; size=large",
        'Cookie: [{"name":"color","value":"blue=1"},{"name":"size","value":"large"}]',
        '{"cookies":{"color":"blue=1","size":"large"}}',
        '\ufeff{"cookies":{"color":"blue=1","size":"large"}}',
        'Cookie: \ufeff[{"name":"color","value":"blue=1"},{"name":"size","value":"large"}]',
        '{"cookies":[{"name":"color","value":"blue=1"},{"name":"size","value":"large"}]}',
        '{"cookie":"color=blue=1; size=large"}',
        json.dumps({"cookie": "Cookie: \ufeffcolor=blue=1; size=large"}),
        "[::1]\tFALSE\t/\tFALSE\t0\tcolor\tblue=1\n[::1]\tFALSE\t/\tFALSE\t0\tsize\tlarge",
    ],
)
async def test_recognized_cookie_text_preserves_keys_on_reimport(panel, value):
    resp = await panel.submit("content", [_ALPHA, _BRAVO])
    assert resp.status_code == 200
    first, other = (item["id"] for item in resp.json()["accounts"])
    before_other = _files(panel.directory / other)
    resp = await panel.submit("paste-object", [{**_ALPHA, "cookies": value}])
    assert resp.status_code == 200 and resp.json()["account_id"] == first
    assert json.loads((panel.directory / first / "auth.json").read_bytes()) == {
        "cookies": [
            {"name": "color", "value": "blue=1"},
            {"name": "size", "value": "large"},
        ]
    }
    assert _files(panel.directory / other) == before_other


@pytest.mark.parametrize(
    "invalid",
    [
        '{"color":"blue=1","size":"large"}',
        '\ufeff{"color":"blue=1","size":"large"}',
        'Cookie: \ufeff{"color":"blue=1"}',
        json.dumps({"cookie": '\ufeff{"color":"blue=1"}'}),
        json.dumps({"cookies": 'Cookie: \ufeff{"color":"blue=1"}'}),
        '{"color":"blue=1"',
        '{"cookies":{"color":{"unexpected":"blue=1"}}}',
    ],
)
async def test_single_text_refuses_unrecognized_json_before_reading_active(
    panel, invalid
):
    imported = await panel.submit("accounts", [_ALPHA, _BRAVO])
    assert imported.status_code == 200
    target = imported.json()["accounts"][0]["id"]
    # Re-opening a store with no selected (persisted) account must not repair
    # the registry as a side effect of rejecting bad text.
    registry = panel.directory / "registry.json"
    values = json.loads(registry.read_bytes())
    values["active_account_id"] = None
    registry.write_text(json.dumps(values), encoding="utf-8")
    before = _files(panel.directory)
    panel.rotator.reset_mock()
    panel.session.reset_mock()
    response = await panel.client.post(
        "/api/accounts/import-cookies",
        json={**_ALPHA, "account_id": target, "cookies": invalid},
    )
    assert response.status_code == 400
    assert _files(panel.directory) == before
    assert not panel.rotator.mock_calls and not panel.session.mock_calls
    panel.email.assert_not_awaited()
    panel.tier.assert_not_awaited()


@pytest.mark.parametrize("cookie_text", ['{"cookies":{}}', "NID=ignored", "[]"])
async def test_empty_cookie_result_does_not_repair_cold_registry(panel, cookie_text):
    registry = panel.directory / "registry.json"
    registry.write_text(
        json.dumps(
            {
                "active_account_id": None,
                "accounts": {"seed": {"id": "seed", "name": "Seed"}},
            }
        ),
        encoding="utf-8",
    )
    before = _files(panel.directory)
    response = await panel.submit("accounts", [{**_ALPHA, "cookies": cookie_text}])
    assert response.status_code == 200 and response.json()["imported_count"] == 0
    assert _files(panel.directory) == before
    assert not panel.rotator.mock_calls and not panel.session.mock_calls
    panel.email.assert_not_awaited()
    panel.tier.assert_not_awaited()


@pytest.mark.parametrize("prefix", ["\ufeff", "Cookie: \ufeff"])
async def test_framed_pasted_account_bundle_keeps_batch_dispatch(panel, prefix):
    text = json.dumps({"accounts": [_ALPHA, _BRAVO]})
    response = await panel.client.post(
        "/api/accounts/import-cookies", json={"cookies": prefix + text}
    )
    assert response.status_code == 200 and response.json()["cookie_count"] == 2
    assert {row.email for row in panel.service.list_accounts()} == {
        _ALPHA["email"],
        _BRAVO["email"],
    }


async def _submit_raw_file(panel, form, data, prefix=""):
    text = prefix + json.dumps(data, ensure_ascii=False)
    if form == "content":
        payload = {"content": text}
    else:
        path = panel.directory.parent / "browser.json"
        path.write_text(text, encoding="utf-8")
        payload = {"file_path": str(path)}
    return await panel.client.post("/api/accounts/import-bundle", json=payload)


@pytest.mark.parametrize("form", ["content", "file_path"])
@pytest.mark.parametrize("count", [1, 2, 4])
@pytest.mark.parametrize("prefix", ["", "\ufeff"])
async def test_plain_cookie_file_is_one_account_without_discovery(
    panel, form, count, prefix
):
    before = await panel.submit("accounts", [_ALPHA])
    old_id = before.json()["accounts"][0]["id"]
    old_files = _files(panel.directory / old_id)
    panel.rotator.reset_mock()
    panel.session.reset_mock()
    rows = [
        {"name": f"color{i}", "value": f"blå={i};濃", "domain": ".example.invalid"}
        for i in range(count)
    ]
    # A browser row's extra fields are never account metadata or a proxy.
    rows[0].update(email=_ALPHA["email"], tier="Pro", proxy_url="not-an-address")
    response = await _submit_raw_file(panel, form, rows, prefix)
    assert response.status_code == 200 and response.json()["imported_count"] == 1
    (account,) = response.json()["accounts"]
    assert account["id"] != old_id and account["auth_user"] == "0"
    assert account["email"] is None and account["tier"] == "Free"
    assert not account["proxy_url"] and panel.service.get_active_account().id == old_id
    assert _files(panel.directory / old_id) == old_files
    auth = panel.directory / account["id"] / "auth.json"
    assert json.loads(auth.read_bytes())["cookies"] == [
        {"name": r["name"], "value": r["value"]} for r in rows
    ]
    panel.email.assert_not_awaited()
    panel.tier.assert_not_awaited()
    assert panel.rotator.mock_calls == [
        call.add_account(account["id"]),
        call.clear_cooldown(account["id"]),
    ]
    assert not panel.session.mock_calls


@pytest.mark.parametrize("form", ["content", "file_path"])
@pytest.mark.parametrize(
    "data",
    [
        [],
        [{"name": "shade", "value": "", "path": "/x=y"}],
        [{"name": "_ga", "value": "tracking"}, {"name": "NID", "value": "unused"}],
        [{"name": "shade", "value": {"bad": "x=y"}}],
        [{"name": "shade", "value": "blue"}, None],
        {"profiles": [{"name": "shade", "value": "not-an-account"}]},
    ],
)
async def test_no_usable_cookie_file_cannot_write_or_probe(panel, form, data):
    assert (await panel.submit("accounts", [_ALPHA])).status_code == 200
    before = _files(panel.directory)
    panel.rotator.reset_mock()
    panel.session.reset_mock()
    response = await _submit_raw_file(panel, form, data)
    assert response.status_code == 400
    assert _files(panel.directory) == before
    assert not panel.rotator.mock_calls and not panel.session.mock_calls
    panel.email.assert_not_awaited()
    panel.tier.assert_not_awaited()


@pytest.mark.parametrize("form", ["content", "file_path"])
async def test_cookie_and_account_mixture_keeps_existing_account_bundle_contract(
    panel, form
):
    rows = [
        {"name": "plain", "value": "unused"},
        {"name": "Discover this account", "cookies": "shade=blue"},
    ]
    response = await _submit_raw_file(panel, form, rows)
    assert response.status_code == 200 and response.json()["imported_count"] == 1
    (account,) = response.json()["accounts"]
    assert (
        account["email"] == "discovered@example.invalid" and account["tier"] == "Plus"
    )
    assert json.loads((panel.directory / account["id"] / "auth.json").read_bytes()) == {
        "cookies": [{"name": "shade", "value": "blue"}]
    }
    panel.email.assert_awaited_once_with(
        {"shade": "blue"}, auth_user="0", proxy_url=None
    )
    panel.tier.assert_awaited_once_with(
        {"shade": "blue"}, auth_user="0", proxy_url=None
    )


@pytest.mark.parametrize("form", ["content", "file_path"])
@pytest.mark.parametrize(
    "rows", [[_ALPHA], [{"name": "shade", "value": "blue"}, _ALPHA]]
)
async def test_bom_does_not_expand_raw_account_bundle_discovery(panel, form, rows):
    before = _files(panel.directory)
    response = await _submit_raw_file(panel, form, rows, "\ufeff")
    assert response.status_code == 400
    assert _files(panel.directory) == before
    assert not panel.rotator.mock_calls and not panel.session.mock_calls
    panel.email.assert_not_awaited()
    panel.tier.assert_not_awaited()
