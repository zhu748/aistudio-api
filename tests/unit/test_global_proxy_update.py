"""A global proxy save has one on-disk and one asynchronous in-process outcome."""

from __future__ import annotations

import asyncio
from types import SimpleNamespace

import pytest
import yaml

from aistudio_api.api import routes_config as routes
from aistudio_api.api.routes_operations import list_proxies
from aistudio_api.api.state import runtime_state
from aistudio_api.config import settings
from aistudio_api.infrastructure.gateway import model_defaults
from aistudio_api.infrastructure.waa import daemon

A = "http://a.invalid:8080"
B = "http://b.invalid:8080"
INITIAL = "http://initial.invalid:8080"


@pytest.fixture
def config(tmp_path, monkeypatch):
    path = tmp_path / "config.yaml"
    path.write_text(
        f"network:\n  proxy_url: {INITIAL}\nother: keep\n", encoding="utf-8"
    )
    monkeypatch.setenv("AISTUDIO_CONFIG_FILE", str(path))
    monkeypatch.setattr(settings, "proxy_url", INITIAL)
    return path


async def put(value):
    return await routes.update_global_proxy(routes.GlobalProxyRequest(proxy_url=value))


@pytest.mark.parametrize(
    ("first", "second", "pause_at", "cancel"),
    [
        (A, B, "written", None),
        (B, A, "session", None),
        (A, "", "restart", None),
        ("", A, "written", None),
        (A, A, "session", None),
        (A, B, "written", "first"),
        (A, B, "restart", "second"),
    ],
)
async def test_two_proxy_saves_apply_in_write_order(
    config, monkeypatch, first, second, pause_at, cancel
):
    paused, resume, second_entered = asyncio.Event(), asyncio.Event(), asyncio.Event()
    written, applied, invalidated, restarted = [], [], [], []
    writes_started = 0

    async def pause(stage):
        if stage == pause_at and not paused.is_set():
            paused.set()
            await resume.wait()

    async def set_proxy(value):
        await pause("session")
        applied.append(value or "")

    def restart(*, default_proxy):
        restarted.append(default_proxy)

    session = SimpleNamespace(
        set_default_proxy=set_proxy,
        invalidate_proof_cache=lambda: invalidated.append(applied[-1]),
    )
    monkeypatch.setattr(runtime_state, "client", SimpleNamespace(session=session))
    monkeypatch.setattr(daemon, "restart_signer_daemon_if_managed", restart)
    to_thread = asyncio.to_thread

    async def observe(func, *args, **kwargs):
        nonlocal writes_started
        if func is routes.update_config_yaml_document:
            writes_started += 1
            doc = await to_thread(func, *args, **kwargs)
            written.append(doc["network"]["proxy_url"])
            await pause("written")
            return doc
        if func is restart:
            await pause("restart")
        return await to_thread(func, *args, **kwargs)

    monkeypatch.setattr(asyncio, "to_thread", observe)

    async def next_save():
        second_entered.set()
        return await put(second)

    async with asyncio.timeout(10):
        task = asyncio.create_task(put(first))
        await paused.wait()
        other = asyncio.create_task(next_save())
        try:
            await second_entered.wait()
            if cancel is not None:
                cancelled = task if cancel == "first" else other
                cancelled.cancel()
                with pytest.raises(asyncio.CancelledError):
                    await cancelled
            started_before_release = writes_started
            if started_before_release == 2 and cancel is None:
                # Drive the old interleaving to completion when the second write got in.
                await other
        finally:
            resume.set()
            results = await asyncio.gather(task, other, return_exceptions=True)
        expected = [first] if cancel == "second" else [first, second]
        if cancel != "first":
            assert isinstance(results[0], dict)
            assert results[0]["global_proxy"] == first
        if cancel != "second":
            assert isinstance(results[1], dict)
            assert results[1]["global_proxy"] == second
        assert written == applied == expected
        assert restarted == invalidated == list(dict.fromkeys(expected))
        assert yaml.safe_load(config.read_bytes()) == {
            "network": {"proxy_url": expected[-1]},
            "other": "keep",
        }
        assert (
            (settings.proxy_url or "")
            == (await list_proxies())["global_proxy"]
            == expected[-1]
        )
        assert started_before_release == 1


async def test_failed_proxy_write_does_not_apply_or_block_the_next_save(
    config, monkeypatch
):
    before = config.read_bytes()
    calls = []
    monkeypatch.setattr(runtime_state, "client", None)
    monkeypatch.setattr(
        daemon,
        "restart_signer_daemon_if_managed",
        lambda *, default_proxy: calls.append(default_proxy),
    )

    def fail(*args, **kwargs):
        raise OSError("cannot write proxy config")

    with monkeypatch.context() as patch:
        patch.setattr(model_defaults, "atomic_write_text", fail)
        with pytest.raises(OSError, match="cannot write proxy config"):
            await put(A)
    assert config.read_bytes() == before and not calls and settings.proxy_url == INITIAL
    assert (await put(B))["global_proxy"] == B
    assert (
        yaml.safe_load(config.read_bytes())["network"]["proxy_url"]
        == settings.proxy_url
        == B
    )
    assert calls == [B]
