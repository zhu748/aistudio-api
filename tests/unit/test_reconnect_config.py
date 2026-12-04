"""Reconnect config through production FastAPI, without lifespan or any upstream."""

from __future__ import annotations

import asyncio
import json
import os
import stat
from pathlib import Path

import httpx
import pytest
import yaml

from aistudio_api.api.app import app
from aistudio_api.config import get_disconnect_grace_seconds, settings
from aistudio_api.reconnect_config import KEY

URL = "/config/reconnect"


@pytest.fixture
def path(tmp_path: Path, monkeypatch: pytest.MonkeyPatch) -> Path:
    path = tmp_path / "config.yaml"
    monkeypatch.setenv("AISTUDIO_CONFIG_FILE", str(path))
    monkeypatch.setenv(
        "AISTUDIO_DISCONNECT_GRACE_SECONDS", "88"
    )  # intentionally ignored
    # An inert test credential avoids legacy no-password authentication's independent
    # first-run config seeding, and exercises the real management authorization.
    monkeypatch.setattr(settings, "web_password", "test-admin")
    return path


@pytest.fixture
async def client():
    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app),
        base_url="http://local.invalid",
        headers={"Authorization": "Bearer test-admin"},
        trust_env=False,
    ) as c:
        yield c


async def test_absent_default_and_manager_guards(path, client):
    assert get_disconnect_grace_seconds() == 30
    initial = (await client.get(URL)).json()
    assert (initial[KEY], initial["source"]) == (30, "default")
    assert not path.exists()
    for method in ("GET", "PUT"):
        assert (
            await client.request(method, URL, headers={"Authorization": ""})
        ).status_code == 401
    assert not path.exists()
    r = await client.put(URL, json={KEY: 0, "base_revision": initial["base_revision"]})
    assert r.is_success and r.json()["source"] == "yaml"
    assert get_disconnect_grace_seconds() == 0
    assert stat.S_IMODE(path.stat().st_mode) == 0o600


@pytest.mark.parametrize(
    "bad",
    [
        "null",
        "true",
        "false",
        '"30"',
        '""',
        "30.0",
        "1.5",
        "-1",
        "121",
        ".inf",
        ".nan",
        "1e-999",
    ],
)
async def test_raw_yaml_rejects_bad_leaf_and_card_repairs_external_value(
    path, client, bad
):
    raw = f"network: {{{KEY}: {bad}}} # 其他\r\n"
    before = b"network: {keepalive_interval: 95}\n"
    path.write_bytes(before)
    r = await client.put("/config/yaml", json={"yaml_content": raw})
    assert r.status_code == 400 and path.read_bytes() == before
    path.write_bytes(raw.encode())
    info = (await client.get(URL)).json()
    assert (info[KEY], info["source"], get_disconnect_grace_seconds()) == (
        0,
        "invalid",
        0,
    )
    repaired = await client.put(
        URL, json={KEY: 0, "base_revision": info["base_revision"]}
    )
    assert repaired.status_code == 200 and repaired.json()["source"] == "yaml"
    assert path.read_bytes() == raw.replace(f": {bad}}}", ": 0}").encode()


@pytest.mark.parametrize(
    "field",
    [
        {},
        {KEY: None},
        {KEY: True},
        {KEY: False},
        {KEY: "30"},
        {KEY: 30.0},
        {KEY: 0.1},
        {KEY: -1},
        {KEY: 121},
        {KEY: 30, "unknown": 1},
    ],
)
async def test_json_card_validation_is_400_with_zero_writes(path, client, field):
    raw = b"other: keep\n"
    path.write_bytes(raw)
    rev = (await client.get(URL)).json()["base_revision"]
    for body in (field, {**field, "base_revision": rev}):
        r = await client.put(URL, json=body)
        assert r.status_code == 400 and path.read_bytes() == raw


@pytest.mark.parametrize(
    "raw",
    [
        "{}",
        '{"extra":"注释 #"}',
        '{"network":{"sibling": [1,"2"]}}',
        "---\r\n# 注释\r\nextra: |\r\n  多行\r\n...\r\n",
        "network:\n    keepalive_interval: 90 # sibling\nother: false\n",
        "# 单独注释",
        "---\n...\n",
    ],
)
async def test_insert_preserves_existing_bytes_and_mode(path, client, raw):
    path.write_bytes(raw.encode())
    path.chmod(0o640)
    initial = (await client.get(URL)).json()
    assert initial[KEY] == 30
    for s in (1, 120, 30, 0):
        r = await client.put(
            URL, json={KEY: s, "base_revision": initial["base_revision"]}
        )
        assert r.status_code == 200, r.text
        initial = r.json()
        disk = path.read_bytes().decode()
        assert get_disconnect_grace_seconds() == s
        assert isinstance(yaml.safe_load(disk)["network"][KEY], int)
        assert stat.S_IMODE(path.stat().st_mode) == 0o640
        if raw.startswith("{"):
            assert json.loads(disk)["network"][KEY] == s
        if "\r\n" in raw:
            assert "\n" not in disk.replace("\r\n", "")
        if raw.startswith("network:"):
            assert "    keepalive_interval: 90 # sibling\nother: false\n" in disk
        if "#" in raw:
            assert raw.split("#", 1)[1].splitlines()[0] in disk
        same_stat = path.stat()
        noop = await client.put(
            URL, json={KEY: s, "base_revision": initial["base_revision"]}
        )
        assert noop.json() == initial
        assert (path.stat().st_ino, path.stat().st_mtime_ns) == (
            same_stat.st_ino,
            same_stat.st_mtime_ns,
        )


@pytest.mark.parametrize(
    "raw",
    [
        f"network: {{{KEY}: false, {KEY}: 0}}",
        "network: {}\nnetwork: {}",
        "network: null",
        "network: stale",
        "[3, 5]",
        "network: [",
        "network: &n {}\nother: *n",
        f"base: &n {{{KEY}: 77}}\nnetwork: {{<<: *n}}",
        f"network: {{{KEY}: [false, null]}}",
    ],
)
async def test_unsafe_target_edit_never_destroys_shape(path, client, raw):
    path.write_text("other: keep")
    base = (await client.get(URL)).json()["base_revision"]
    path.write_text(raw)
    r = await client.get(URL)
    assert r.status_code == 400 or (r.is_success and r.json()["base_revision"] is None)
    expected_error = 400 if r.status_code == 400 else 409
    assert (
        await client.put(URL, json={KEY: 0, "base_revision": base})
    ).status_code == expected_error
    assert path.read_text() == raw


async def test_stale_subset_and_full_writes_conflict_in_both_directions(path, client):
    original = f"# before\nnetwork: {{{KEY}: 22, keepalive_interval: 11}}\n"
    path.write_text(original)
    base = (await client.get(URL)).json()["base_revision"]
    unrelated = original.replace("11", "91").replace("before", "after")
    assert (
        await client.put("/config/yaml", json={"yaml_content": unrelated})
    ).is_success
    full = (await client.get("/config")).json()
    saved = await client.put(URL, json={KEY: 44, "base_revision": base})
    assert saved.is_success
    assert path.read_text() == unrelated.replace("22", "44")
    assert (
        await client.put(
            "/config/yaml",
            json={"yaml_content": unrelated, "base_revision": full["yaml_revision"]},
        )
    ).status_code == 409
    assert (
        await client.put(URL, json={KEY: 0, "base_revision": base})
    ).status_code == 409
    assert path.read_text() == unrelated.replace("22", "44")
    assert (await client.get(URL)).json() == saved.json()


async def test_revisions_distinguish_raw_types_and_absence(path, client):
    revs = []
    for leaf in [None, "null", "false", "0", '"0"', "0.0", "30"]:
        path.write_text(
            f"network: {{{KEY}: {leaf}}}" if leaf is not None else "network: {}"
        )
        rev = (await client.get(URL)).json()["base_revision"]
        assert rev and rev not in revs
        if revs:
            assert (
                await client.put(URL, json={KEY: 87, "base_revision": revs[-1]})
            ).status_code == 409
        revs.append(rev)


async def test_concurrent_writers_admit_one_winner_and_readonly_failure(path, client):
    raw = "other: 89\n"
    path.write_text(raw)
    rev = (await client.get(URL)).json()["base_revision"]
    path.chmod(0o440)
    assert (
        await client.put(URL, json={KEY: 19, "base_revision": rev})
    ).status_code == 503
    assert path.read_text() == raw and get_disconnect_grace_seconds() == 30
    path.chmod(0o600)
    responses = await asyncio.gather(
        *(client.put(URL, json={KEY: i, "base_revision": rev}) for i in range(8))
    )
    assert sorted(r.status_code for r in responses) == [200] + [409] * 7
    (winner,) = (r.json() for r in responses if r.is_success)
    assert (
        winner[KEY] == get_disconnect_grace_seconds()
        and (await client.get(URL)).json() == winner
    )


async def test_replacement_same_mtime_and_yaml_legacy_shape(path, client):
    path.write_text(f"network: {{{KEY}: 42}}")
    before = path.stat()
    assert get_disconnect_grace_seconds() == 42
    other = path.with_suffix(".next")
    other.write_text(f"network: {{{KEY}: 55}}")
    os.utime(other, ns=(before.st_atime_ns, before.st_mtime_ns))
    other.replace(path)
    assert get_disconnect_grace_seconds() == 55
    # The raw editor validates this one leaf when present, not unrelated legacy data.
    for raw, effective in [
        ("network: null\n", 0),
        ("network: old\n", 0),
        ("extra: [a,b]\n", 30),
        ("network: {keepalive_interval: 9}\n", 30),
    ]:
        assert (await client.put("/config/yaml", json={"yaml_content": raw})).is_success
        assert path.read_text() == raw and get_disconnect_grace_seconds() == effective


@pytest.mark.parametrize(
    "bad_raw",
    [
        f"network: {{{KEY}: false, {KEY}: 1}}",
        f"network: {{{KEY}: 1}}\nnetwork: {{}}",
        f"network: {{{KEY}: !!bool invalid}}",
    ],
)
async def test_raw_editor_does_not_hide_invalid_or_duplicate_target(
    client, path, bad_raw
):
    before = b"legacy: ok\n"
    path.write_bytes(before)
    response = await client.put("/config/yaml", json={"yaml_content": bad_raw})
    assert response.status_code == 400 and path.read_bytes() == before


async def test_missing_noop_and_atomic_publish_failure(client, path, monkeypatch):
    initial = (await client.get(URL)).json()
    same = await client.put(
        URL, json={KEY: 30, "base_revision": initial["base_revision"]}
    )
    assert same.json() == initial and not path.exists()
    before = f"# keep\r\nnetwork: {{{KEY}: 12}}\r\n".encode()
    path.write_bytes(before)
    current = (await client.get(URL)).json()
    assert get_disconnect_grace_seconds() == 12

    def reject(self, target):
        raise OSError("inert replacement failure")

    monkeypatch.setattr(Path, "replace", reject)
    bad = await client.put(
        URL, json={KEY: 0, "base_revision": current["base_revision"]}
    )
    assert bad.status_code == 503 and path.read_bytes() == before
    assert list(path.parent.iterdir()) == [path]
    assert get_disconnect_grace_seconds() == 12


@pytest.mark.parametrize("kind", ["nan", "inf", "-inf", "exponent"])
async def test_json_nonfinite_or_exponent_is_not_clipped_to_a_bound(path, client, kind):
    path.write_text("other: keep\n")
    initial = (await client.get(URL)).json()
    literal = {
        "nan": "NaN",
        "inf": "Infinity",
        "-inf": "-Infinity",
        "exponent": "1e-999",
    }[kind]
    raw = f'{{"{KEY}":{literal}, "base_revision":"{initial["base_revision"]}"}}'
    r = await client.put(URL, content=raw, headers={"content-type": "application/json"})
    assert r.status_code == 400 and path.read_text() == "other: keep\n"


@pytest.mark.parametrize(
    ("raw", "effective", "source"),
    [
        ("base: &n {keepalive_interval: 42}\nnetwork: {<<: *n}\n", 30, "default"),
        ("base: &n {other: keep}\n<<: *n\n", 30, "default"),
        (f"base: &n {{{KEY}: 73}}\nnetwork: {{<<: *n}}\n", 73, "yaml"),
        (f"network: {{<<: [{{{KEY}: 22}}, {{{KEY}: 55}}]}}\n", 22, "yaml"),
        (f"network: {{<<: [{{{KEY}: 22}}, {{{KEY}: 55}}], {KEY}: 0}}\n", 0, "yaml"),
        (f"defaults: &n {{network: {{{KEY}: 119}}}}\n<<: *n\n", 119, "yaml"),
        (f"network: {{<<: {{{KEY}: 22}}, <<: {{{KEY}: 55}}}}\n", 55, "yaml"),
        (
            (
                f"<<: [{{network: {{other: preferred}}}}, "
                f"{{network: {{{KEY}: false}}, network: {{other: hidden}}}}]\n"
            ),
            30,
            "default",
        ),
        (
            (
                f"<<: {{network: {{{KEY}: false}}, network: {{other: hidden}}}}\n"
                f"network: {{{KEY}: 0}}\n"
            ),
            0,
            "yaml",
        ),
    ],
)
async def test_whole_yaml_merge_is_effective_but_never_targeted_by_card(
    path, client, raw, effective, source
):
    path.write_text(f"network: {{{KEY}: 1}}\n")
    original = (await client.get(URL)).json()
    stale = (await client.get("/config")).json()["yaml_revision"]
    saved = await client.put(
        "/config/yaml", json={"yaml_content": raw, "base_revision": stale}
    )
    assert saved.is_success
    assert path.read_text() == raw and get_disconnect_grace_seconds() == effective
    current = (await client.get(URL)).json()
    assert current == {KEY: effective, "source": source, "base_revision": None}
    assert (
        await client.put(
            URL, json={KEY: 120, "base_revision": original["base_revision"]}
        )
    ).status_code == 409
    assert (
        await client.put(
            "/config/yaml", json={"yaml_content": "network: {}", "base_revision": stale}
        )
    ).status_code == 409
    assert path.read_text() == raw and get_disconnect_grace_seconds() == effective
    fixed = await client.put(
        "/config/yaml",
        json={
            "yaml_content": f"network: {{{KEY}: 0}}\n",
            "base_revision": saved.json()["yaml_revision"],
        },
    )
    assert fixed.is_success
    assert (await client.get(URL)).json()[
        "base_revision"
    ] and get_disconnect_grace_seconds() == 0


@pytest.mark.parametrize(
    "bad_raw",
    [
        f"network: {{<<: {{{KEY}: null}}}}\n",
        f"base: &n {{{KEY}: false, {KEY}: 3}}\nnetwork: {{<<: *n}}\n",
        f'base: &n {{network: {{{KEY}: "30"}}}}\n<<: *n\n',
        f"<<: {{network: {{{KEY}: 87}}, network: {{other: fixture}}}}\n",
        f"base: &n {{network: {{{KEY}: 87}}, network: {{other: fixture}}}}\n<<: *n\n",
        f"base: &n {{network: {{{KEY}: false}}, network: {{other: fixture}}}}\n<<: *n\n",
        f"<<: {{<<: {{network: {{<<: {{{KEY}: 87}}}}, network: {{other: fixture}}}}}}\n",
    ],
)
async def test_invalid_or_duplicate_inherited_value_is_not_silently_enabled(
    client, path, bad_raw
):
    before = f"network: {{{KEY}: 8}}\n"
    path.write_text(before)
    mtime = path.stat().st_mtime_ns
    revision = (await client.get("/config")).json()["yaml_revision"]
    # Exercise the versioned raw editor, not just its unversioned API fallback.
    assert (
        await client.put(
            "/config/yaml", json={"yaml_content": bad_raw, "base_revision": revision}
        )
    ).status_code == 400
    assert path.read_text() == before and get_disconnect_grace_seconds() == 8
    assert path.stat().st_mtime_ns == mtime
    path.write_text(bad_raw)
    assert get_disconnect_grace_seconds() == 0


async def test_raw_legacy_duplicates_with_no_grace_field_are_not_rejected(client, path):
    raw = "<<: {network: {old: first}, network: {old: second}}\n"
    response = await client.put("/config/yaml", json={"yaml_content": raw})
    assert response.status_code == 200 and path.read_text() == raw
