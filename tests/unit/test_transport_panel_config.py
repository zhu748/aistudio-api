"""Management-only config receipts, real routes/disk; no lifespan or upstream."""

from __future__ import annotations

import asyncio
import contextlib
import os
import threading
from pathlib import Path

import httpx
import pytest
import yaml

from aistudio_api.api import routes_config
from aistudio_api.api.app import app
from aistudio_api.config import settings
from aistudio_api.infrastructure.gateway import model_defaults as md
from aistudio_api.infrastructure.gateway.model_discovery import model_discovery

URL = "/config/anti-truncation"
RAW = """# Original formatting
network: {disconnect_grace_seconds: 31, keepalive_interval: 102}
anti_truncation:
  enabled: false
  tool_name: old_name
  model_variants:
    enabled: true
    models: [olive, juniper, ' models/Older ', Olive]
    unknown: keep
  future: unchanged
elsewhere: [9, true, null]
"""


@pytest.fixture
def path(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> Path:
    p = tmp_path / "config.yaml"
    p.write_text(RAW, encoding="utf-8")
    monkeypatch.setenv("AISTUDIO_CONFIG_FILE", str(p))
    monkeypatch.delenv("AISTUDIO_ANTI_TRUNCATION", raising=False)
    monkeypatch.setattr(settings, "web_password", "transport-test")

    async def catalog():
        return [
            {"id": "models/olive", "displayName": "Olive"},
            {"id": "models/image", "is_image_model": True},
        ]

    monkeypatch.setattr(model_discovery, "get_models", catalog)
    return p


INHERITED = """anti_truncation:
  enabled: false
  tool_name: template_name
  model_variants:
    enabled: true
    models: [olive, juniper, ' models/Older ', Olive]
    future_variant_key: [user, 17]
  future_scope_key: {owner: external}
unrelated_template: not-in-active-file
"""


@pytest.fixture
def template(path, monkeypatch):
    folder = path.parent / "defaults"
    folder.mkdir()
    template_path = folder / "config.yaml"
    template_path.write_text(INHERITED)
    monkeypatch.setattr(md, "_TEMPLATE_CONFIG_CANDIDATES", (template_path,))
    monkeypatch.setattr(md, "_default_config_template", None)
    md.invalidate_config_cache()
    yield template_path
    md.invalidate_config_cache()


@pytest.fixture
async def client():
    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app),
        base_url="http://local.invalid",
        headers={"Authorization": "Bearer transport-test"},
        trust_env=False,
    ) as c:
        yield c


def stamp(path):
    stat = path.stat()
    return path.read_bytes(), stat.st_ino, stat.st_mtime_ns


async def test_auth_validation_and_noop_leave_original_bytes(path, client):
    before = stamp(path)
    initial = (await client.get(URL)).json()
    assert {k: v for k, v in initial.items() if k != "yaml_revision"} == {
        "enabled": False,
        "tool_name": "old_name",
        "variants": {
            "enabled": True,
            "models": ["olive", "juniper", "models/Older", "Olive"],
        },
        "available_models": [{"id": "olive", "displayName": "Olive"}],
    }
    rev = initial["yaml_revision"]
    for method in ["PUT", "GET"]:
        assert (
            await client.request(method, URL, json={}, headers={"Authorization": ""})
        ).status_code == 401
    for bad in ["", "legacy", "0" * 65, True, 123]:
        assert (
            await client.put(URL, json={"base_revision": bad, "enabled": True})
        ).status_code == 400
    for fields in [
        {},
        {"enabled": False},
        {"variants_enabled": True},
        {"tool_name": " old_name "},
    ]:
        same = await client.put(URL, json={**fields, "base_revision": rev})
        assert same.status_code == 200 and same.json() == {**initial, "ok": True}
    assert stamp(path) == before


@pytest.mark.parametrize(
    "other",
    [
        {"enabled": True},
        {"variants_enabled": False},
        {"tool_name": "new_name"},
        {"models": ["juniper", "olive", "models/Older", "Olive"]},
        {"models": ["Olive", "juniper"]},
        {"models": []},
    ],
)
async def test_stale_after_legacy_client_makes_no_write_or_discovery(
    path, client, monkeypatch, other
):
    initial = (await client.get(URL)).json()
    other_response = await client.put(URL, json=other)
    assert other_response.status_code == 200
    assert set(other_response.json()) == {
        "ok",
        "enabled",
        "tool_name",
        "variants",
        "available_models",
    }
    before = stamp(path)

    async def forbidden():
        pytest.fail("catalog must not run for a rejected save")

    monkeypatch.setattr(model_discovery, "get_models", forbidden)
    for fields in [{"enabled": True}, {"models": ["stale"]}, {}]:
        assert (
            await client.put(
                URL, json={**fields, "base_revision": initial["yaml_revision"]}
            )
        ).status_code == 409
    assert stamp(path) == before


@pytest.mark.parametrize(
    "revision_source",
    [
        ("enabled: false", "enabled: 0"),  # identical normalized presentation
        ("models: [olive", "models: [' olive '"),
        ("[olive, juniper", "[juniper, olive"),
        ("tool_name: old_name", "tool_name: new_name"),
    ],
)
async def test_revision_reads_actual_disk_even_with_same_mtime(
    path, client, revision_source
):
    old = (await client.get(URL)).json()["yaml_revision"]
    stat = path.stat()
    path.write_text(RAW.replace(*revision_source))
    os.utime(path, ns=(stat.st_atime_ns, stat.st_mtime_ns))
    before = stamp(path)
    fresh = (await client.get(URL)).json()["yaml_revision"]
    assert fresh != old
    assert (
        await client.put(URL, json={"enabled": True, "base_revision": old})
    ).status_code == 409
    assert stamp(path) == before


async def test_scope_and_env_do_not_materialize_untouched_values(
    path, client, monkeypatch
):
    rev = (await client.get(URL)).json()["yaml_revision"]
    monkeypatch.setenv("AISTUDIO_ANTI_TRUNCATION", " ON ")
    read = (await client.get(URL)).json()
    assert read["enabled"] is True and read["yaml_revision"] == rev
    # Another real YAML editor updates an unrelated setting and unknown keys
    # both inside and outside Transport. No false conflict or sibling reversal.
    newer = (
        RAW.replace("31,", "49,")
        .replace("unknown: keep", "unknown: newer")
        .replace("future: unchanged", "future: newer")
    )
    assert (
        await client.put("/config/yaml", json={"yaml_content": newer})
    ).status_code == 200
    before = yaml.safe_load(path.read_text())
    assert (await client.get(URL)).json()["yaml_revision"] == rev
    saved = await client.put(
        URL, json={"variants_enabled": False, "base_revision": rev}
    )
    assert saved.status_code == 200 and saved.json()["enabled"] is True
    expected = before
    expected["anti_truncation"]["model_variants"]["enabled"] = False
    assert yaml.safe_load(path.read_text()) == expected
    # Reconnect remains independently readable and the env override never leaks into YAML.
    assert (await client.get("/config/reconnect")).json()[
        "disconnect_grace_seconds"
    ] == 49
    monkeypatch.delenv("AISTUDIO_ANTI_TRUNCATION")
    fresh = (await client.get(URL)).json()
    assert (
        fresh["yaml_revision"] == saved.json()["yaml_revision"]
        and fresh["enabled"] is False
    )
    # A real successful sparse write retains exactly the preexisting dumper contract.
    versioned_bytes = path.read_bytes()
    path.write_text(newer)
    legacy = await client.put(URL, json={"variants_enabled": False})
    assert legacy.status_code == 200 and path.read_bytes() == versioned_bytes


@pytest.mark.parametrize(
    "raw",
    [
        "[]",
        "false",
        "anti_truncation: null",
        "anti_truncation: [saved]",
        "anti_truncation: {model_variants: 0}",
    ],
)
async def test_uneditable_container_has_no_receipt(path, client, raw):
    rev = (await client.get(URL)).json()["yaml_revision"]
    path.write_text(raw)
    before = stamp(path)
    response = await client.get(URL)
    assert response.status_code == 200 and response.json()["yaml_revision"] is None
    assert (
        await client.put(URL, json={"enabled": True, "base_revision": rev})
    ).status_code == 409
    assert stamp(path) == before


@pytest.mark.parametrize("raw", ["box: [", "box: !!bool broken", "box: !!int nope"])
async def test_unreadable_document_is_not_a_writable_default(path, client, raw):
    rev = (await client.get(URL)).json()["yaml_revision"]
    path.write_text(raw)
    before = stamp(path)
    assert (await client.get(URL)).status_code == 400
    assert (
        await client.put(URL, json={"enabled": True, "base_revision": rev})
    ).status_code == 409
    assert stamp(path) == before


async def test_deleted_document_is_not_recreated_by_stale_put(path, client):
    path.write_text("unrelated: keep\n")
    rev = (await client.get(URL)).json()["yaml_revision"]
    path.unlink()
    assert (
        await client.put(URL, json={"enabled": True, "base_revision": rev})
    ).status_code == 409
    assert not path.exists()


async def test_pristine_missing_unsown_document_and_alias_sibling(
    path, client, monkeypatch
):
    # The source template is unavailable in some installations. A bare receipt
    # must not materialize an otherwise missing config, even in that case.
    path.unlink()
    monkeypatch.setattr(md, "_resolve_config_path", lambda _: path)
    initial = (await client.get(URL)).json()
    assert not path.exists()
    noop = await client.put(URL, json={"base_revision": initial["yaml_revision"]})
    assert noop.status_code == 200 and not path.exists()
    # A model edit on a mapping shared through a YAML alias must not mutate
    # the user's other named section. The writer copies each edited ancestor.
    path.write_text(
        "saved: &vars {models: [olive, 'models/alias', Olive], unused: 17}\n"
        "anti_truncation: {model_variants: *vars}\n"
    )
    fresh = (await client.get(URL)).json()
    assert fresh["variants"]["models"] == ["olive", "models/alias", "Olive"]
    assert (
        await client.put(
            URL,
            json={"models": ["olive", "new"], "base_revision": fresh["yaml_revision"]},
        )
    ).status_code == 200
    contents = yaml.safe_load(path.read_text())
    assert contents["saved"] == {
        "models": ["olive", "models/alias", "Olive"],
        "unused": 17,
    }
    assert contents["anti_truncation"]["model_variants"] == {
        "models": ["olive", "new"],
        "unused": 17,
    }


@pytest.mark.parametrize("env_value", [None, " ON "])
async def test_first_sparse_save_preserves_the_inherited_transport_block(
    path, client, monkeypatch, template, env_value
):
    from aistudio_api.application.anti_truncation import resolve_model_variant

    active_yaml = "# do not materialize unrelated settings\nnetwork: {disconnect_grace_seconds: 31, keepalive_interval: 102}\n"
    path.write_text(active_yaml)
    if env_value is not None:
        monkeypatch.setenv("AISTUDIO_ANTI_TRUNCATION", env_value)
    before = stamp(path)
    initial = (await client.get(URL)).json()
    assert initial["enabled"] is (env_value is not None)
    assert initial["tool_name"] == "template_name"
    assert initial["variants"] == {
        "enabled": True,
        "models": ["olive", "juniper", "models/Older", "Olive"],
    }
    rev = initial["yaml_revision"]
    assert isinstance(rev, str)
    for fields in (
        {},
        {"enabled": False},
        {"variants_enabled": True},
        {"tool_name": " template_name "},
    ):
        same = await client.put(URL, json={**fields, "base_revision": rev})
        assert same.status_code == 200 and same.json() == {**initial, "ok": True}
    assert stamp(path) == before

    # In the env case only touch model selection, not the effective env switch.
    change = (
        {"enabled": True}
        if env_value is None
        else {"models": ["olive", "juniper", "new"]}
    )
    saved = await client.put(URL, json={**change, "base_revision": rev})
    assert saved.status_code == 200 and saved.json()["variants"]["enabled"] is True
    expected = yaml.safe_load(active_yaml)
    raw = yaml.safe_load(INHERITED)["anti_truncation"]
    if env_value is None:
        raw["enabled"] = True
    else:
        raw["model_variants"]["models"] = ["olive", "juniper", "new"]
    expected["anti_truncation"] = raw
    assert yaml.safe_load(path.read_text()) == expected
    assert template.read_text() == INHERITED
    for model in ["olive", "juniper"]:
        assert all(
            resolve_model_variant(model + suffix) is not None
            for suffix in ["-at", "-at-stream", "[防截断]"]
        )
    assert (await client.get("/config/reconnect")).json()[
        "disconnect_grace_seconds"
    ] == 31
    if env_value is not None:
        monkeypatch.delenv("AISTUDIO_ANTI_TRUNCATION")
        assert (await client.get(URL)).json()["enabled"] is False


@pytest.mark.parametrize(
    ("section", "editable", "owned"),
    [
        ("{}", True, {}),
        ("{enabled: false, extra: kept}", True, {"enabled": False, "extra": "kept"}),
        (
            "{model_variants: {enabled: true, model_extra: kept}}",
            True,
            {"model_variants": {"enabled": True, "model_extra": "kept"}},
        ),
        (
            "{model_variants: {models: [reserved]}}",
            True,
            {"model_variants": {"models": ["reserved"]}},
        ),
        ("null", False, None),
        ("[{enabled: true}]", False, None),
        ("{model_variants: null}", False, None),
        ("{model_variants: broken}", False, None),
    ],
)
async def test_declared_section_is_never_deep_merged_with_template(
    path, client, template, section, editable, owned
):
    initial = (await client.get(URL)).json()
    path.write_text(
        "network: {disconnect_grace_seconds: 23}\nanti_truncation: " + section + "\n"
    )
    before = stamp(path)
    declared = (await client.get(URL)).json()
    assert declared["tool_name"] == "router_emit"
    assert (declared["yaml_revision"] is not None) == editable
    assert "olive" not in declared["variants"]["models"]
    if not editable:
        assert (
            await client.put(
                URL, json={"base_revision": initial["yaml_revision"], "enabled": True}
            )
        ).status_code == 409
        assert stamp(path) == before
        return
    saved = await client.put(
        URL, json={"base_revision": declared["yaml_revision"], "enabled": True}
    )
    assert saved.status_code == 200
    assert yaml.safe_load(path.read_text()) == {
        "network": {"disconnect_grace_seconds": 23},
        "anti_truncation": {**owned, "enabled": True},
    }


async def test_revision_tracks_activated_template_fields_but_not_unrelated_settings(
    path, client, monkeypatch, template
):
    path.write_text("# raw editor's comment\nnetwork: {disconnect_grace_seconds: 30}\n")
    initial = (await client.get(URL)).json()
    rev = initial["yaml_revision"]
    changed = INHERITED.replace("olive, juniper", "fir, linden")
    template.write_text(changed)
    # The service keeps the loaded template for the process lifetime.
    assert (await client.get(URL)).json() == initial
    monkeypatch.setattr(md, "_default_config_template", None)
    md.invalidate_config_cache()
    refreshed = (await client.get(URL)).json()
    assert refreshed["variants"]["models"][:2] == ["fir", "linden"]
    assert refreshed["yaml_revision"] != rev
    before = stamp(path)
    stale = await client.put(URL, json={"base_revision": rev, "enabled": True})
    assert stale.status_code == 409 and stamp(path) == before

    unrelated = changed.replace("not-in-active-file", "new-template-unrelated").replace(
        "external", "new-owner"
    )
    template.write_text(unrelated)
    monkeypatch.setattr(md, "_default_config_template", None)
    md.invalidate_config_cache()
    newer = "# YAML peer only changes a different setting\nnetwork: {disconnect_grace_seconds: 45}\n"
    assert (
        await client.put("/config/yaml", json={"yaml_content": newer})
    ).status_code == 200
    assert (await client.get(URL)).json()["yaml_revision"] == refreshed["yaml_revision"]
    saved = await client.put(
        URL, json={"base_revision": refreshed["yaml_revision"], "enabled": True}
    )
    assert saved.status_code == 200
    expected = yaml.safe_load(newer)
    expected["anti_truncation"] = yaml.safe_load(unrelated)["anti_truncation"]
    expected["anti_truncation"]["enabled"] = True
    assert yaml.safe_load(path.read_text()) == expected


@pytest.mark.parametrize("same_values", [False, True])
async def test_raw_yaml_explicit_block_wins_over_stale_inherited_receipt(
    path, client, template, same_values
):
    path.write_text("network: {disconnect_grace_seconds: 30}\n")
    first = (await client.get(URL)).json()
    assert first["variants"]["enabled"] and len(first["variants"]["models"]) == 4
    active = "network: {disconnect_grace_seconds: 30}\n" + (
        INHERITED if same_values else "anti_truncation: {}\n"
    )
    assert (
        await client.put("/config/yaml", json={"yaml_content": active})
    ).status_code == 200
    explicit = (await client.get(URL)).json()
    # Even explicitly declaring identical values shadows the template; older
    # receipts must not silently cross that ownership boundary.
    assert explicit["variants"]["enabled"] == same_values
    assert len(explicit["variants"]["models"]) == (4 if same_values else 0)
    assert explicit["yaml_revision"] != first["yaml_revision"]
    before = stamp(path)
    assert (
        await client.put(
            URL, json={"base_revision": first["yaml_revision"], "enabled": True}
        )
    ).status_code == 409
    assert stamp(path) == before


@pytest.mark.parametrize(
    "bad_section", ["null", "{model_variants: null}", "[not-a-map]"]
)
async def test_nonmapping_inherited_sections_remain_readonly(
    path, client, template, bad_section
):
    path.write_text("network: {disconnect_grace_seconds: 30}\n")
    rev = (await client.get(URL)).json()["yaml_revision"]
    template.write_text("anti_truncation: " + bad_section + "\n")
    md._default_config_template = None
    before = stamp(path)
    assert (await client.get(URL)).json()["yaml_revision"] is None
    assert (
        await client.put(URL, json={"base_revision": rev, "enabled": True})
    ).status_code == 409
    assert stamp(path) == before


async def test_failed_template_materialization_is_atomic(path, template, monkeypatch):
    path.write_text("network: {disconnect_grace_seconds: 30}\n")
    before = stamp(path)
    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app, raise_app_exceptions=False),
        base_url="http://local.invalid",
        headers={"Authorization": "Bearer transport-test"},
        trust_env=False,
    ) as client:
        rev = (await client.get(URL)).json()["yaml_revision"]

        def fail_dump(*_args, **_kw):
            raise yaml.YAMLError("fixture full-document dump failed")

        # Leave safe_dump for the scoped receipt intact; fail only final YAML serialization.
        monkeypatch.setattr(md.yaml, "dump", fail_dump)
        monkeypatch.setattr(
            md.yaml, "safe_dump", lambda x: yaml.dump_all([x], Dumper=yaml.SafeDumper)
        )
        result = await client.put(URL, json={"base_revision": rev, "enabled": True})
        assert result.status_code == 500
        assert stamp(path) == before


@pytest.mark.parametrize("inherited", [False, True])
async def test_cas_serializes_competing_saves(path, client, template, inherited):
    if inherited:
        path.write_text("network: {disconnect_grace_seconds: 30}\n")
    rev = (await client.get(URL)).json()["yaml_revision"]
    names = [f"client-{i}" for i in range(10)]
    responses = await asyncio.gather(
        *(client.put(URL, json={"models": [n], "base_revision": rev}) for n in names)
    )
    assert sorted(r.status_code for r in responses) == [200] + [409] * 9
    winner = next(r for r in responses if r.status_code == 200)
    expected = winner.json()["variants"]["models"]
    assert (
        yaml.safe_load(path.read_text())["anti_truncation"]["model_variants"]["models"]
        == expected
    )
    assert (await client.get(URL)).json()["yaml_revision"] == winner.json()[
        "yaml_revision"
    ]


@pytest.mark.parametrize("raw_first", [True, False])
async def test_panel_and_full_yaml_share_one_write_lock(
    path, client, monkeypatch, raw_first
):
    rev = (await client.get(URL)).json()["yaml_revision"]
    editor = (await client.get("/config")).json()["yaml_revision"]
    newer = RAW.replace("olive, juniper", "fir, linden")
    a_entered = threading.Event()
    a_release = threading.Event()
    b_attempted = threading.Event()
    a_module, b_module = (routes_config, md) if raw_first else (md, routes_config)
    orig_write = a_module.atomic_write_text
    orig_lock = b_module.config_file_write_lock

    def held_write(*args, **kwargs):
        a_entered.set()
        assert a_release.wait(5)
        return orig_write(*args, **kwargs)

    @contextlib.contextmanager
    def tracked_lock():
        b_attempted.set()
        with orig_lock():
            yield

    monkeypatch.setattr(a_module, "atomic_write_text", held_write)
    monkeypatch.setattr(b_module, "config_file_write_lock", tracked_lock)

    def raw():
        return client.put(
            "/config/yaml", json={"yaml_content": newer, "base_revision": editor}
        )

    def card():
        return client.put(URL, json={"enabled": True, "base_revision": rev})

    earlier, later = (raw, card) if raw_first else (card, raw)
    first = asyncio.create_task(earlier())
    try:
        assert await asyncio.to_thread(a_entered.wait, 5)
        second = asyncio.create_task(later())
        assert await asyncio.to_thread(b_attempted.wait, 5) and not second.done()
    finally:
        a_release.set()
    assert (await first).status_code == 200
    assert (await second).status_code == 409
    if raw_first:
        assert path.read_text() == newer
    else:
        saved = yaml.safe_load(path.read_text())
        expected = yaml.safe_load(RAW)
        expected["anti_truncation"]["enabled"] = True
        assert saved == expected


async def test_put_receipt_describes_its_write_not_a_later_yaml_edit(
    path, client, monkeypatch
):
    rev = (await client.get(URL)).json()["yaml_revision"]
    entered, release = asyncio.Event(), asyncio.Event()

    async def delayed_catalog():
        entered.set()
        await release.wait()
        return []

    monkeypatch.setattr(model_discovery, "get_models", delayed_catalog)
    save = asyncio.create_task(
        client.put(URL, json={"enabled": True, "base_revision": rev})
    )
    try:
        await asyncio.wait_for(entered.wait(), 3)
        assert yaml.safe_load(path.read_text())["anti_truncation"]["enabled"] is True
        assert (
            await client.put(
                "/config/yaml",
                json={"yaml_content": RAW.replace("olive, juniper", "later")},
            )
        ).status_code == 200
    finally:
        release.set()
    receipt = await save
    assert receipt.status_code == 200 and receipt.json()["enabled"] is True
    reread = (await client.get(URL)).json()
    assert (
        reread["enabled"] is False
        and receipt.json()["yaml_revision"] != reread["yaml_revision"]
    )
    assert (
        await client.put(
            URL,
            json={"enabled": True, "base_revision": receipt.json()["yaml_revision"]},
        )
    ).status_code == 409


async def test_runtime_and_panels_agree_on_yaml_merge_before_and_after_save(
    client, path, monkeypatch
):
    from aistudio_api.config import (
        discover_keepalive_interval,
        get_disconnect_grace_seconds,
    )

    monkeypatch.delenv("AISTUDIO_KEEPALIVE_INTERVAL", raising=False)
    raw = """\
net: &net {disconnect_grace_seconds: 22, keepalive_interval: 91}
network: {<<: [*net, {disconnect_grace_seconds: 55, keepalive_interval: 42}]}
logging: {<<: [{upstream_snapshot_keep: 8}, {upstream_snapshot_keep: 19}]}
anti_truncation: {<<: [{tool_name: first_tool}, {tool_name: last_tool}]}
"""
    written = await client.put("/config/yaml", json={"yaml_content": raw})
    assert written.is_success and path.read_text() == raw
    reconnect = (await client.get("/config/reconnect")).json()
    assert reconnect["disconnect_grace_seconds"] == get_disconnect_grace_seconds() == 22
    assert reconnect["base_revision"] is None
    keepalive = (await client.get("/config/keepalive")).json()
    assert keepalive["yaml_interval"] == discover_keepalive_interval() == 91
    transport = (await client.get(URL)).json()
    assert transport["tool_name"] == md.get_anti_truncation_settings()["tool_name"]
    assert transport["tool_name"] == "first_tool"
    assert md.get_configured_logging_settings()["upstream_snapshot_keep"] == 8

    # A card reserializes the config. It must not persist another section's
    # lower-priority values while changing just one transport field.
    saved = await client.put(
        URL, json={"tool_name": "new_tool", "base_revision": transport["yaml_revision"]}
    )
    assert saved.is_success
    disk = yaml.safe_load(path.read_text())  # the writer materializes all merges
    assert disk["network"] == {"disconnect_grace_seconds": 22, "keepalive_interval": 91}
    assert disk["logging"]["upstream_snapshot_keep"] == 8
    assert disk["anti_truncation"]["tool_name"] == "new_tool"
