"""思考强度面板（按模型设置 / 锁定思考档位）的回归测试。

面板数据 = 目录（model_discovery）× config.yaml 各模型显式设置：
- GET /config/thinking-levels 列出当前目录的全部模型（新模型自动出现），
  并附上各模型支持的档位、显式设置与档案合并后的生效值；
- PUT /config/thinking-levels 批量写入 ``model_defaults.models.<id>`` 的
  ``generation_config_defaults.thinking_config`` 与
  ``lock_generation_config_indexes``（16 = 思考档位槽位）。
"""

from __future__ import annotations

from collections.abc import Mapping, Sequence
from typing import cast
from unittest.mock import AsyncMock

import httpx
import pytest
import yaml

from aistudio_api.api.app import app
from aistudio_api.config import settings
from aistudio_api.infrastructure.gateway import (
    model_defaults as md,
    model_discovery as discovery,
)
from aistudio_api.infrastructure.gateway.model_defaults import (
    ThinkingLevelConfigError,
    get_model_thinking_level_overrides,
    resolve_model_thinking_level,
    update_model_thinking_levels,
)
from aistudio_api.infrastructure.gateway.wire_types import ThinkingLevel

FLASH = "gemini-3.8-flash"  # 静态目录 thinkingLevels=[1,2,3]
NEON = "gemini-4-neon"  # 静态目录 thinkingLevels=[1,2,3,6]
IMAGE = "gemini-3.1-flash-image"  # 静态目录 thinkingLevels=[3,4]

_PROFILE_CONFIG = """
model_defaults:
  drop_unsupported_params: false
  profiles:
    - name: gemini_models
      match: { prefixes: [gemini-] }
      generation_config_defaults:
        thinking_config: { level: MEDIUM }
  models:
    gemini-3.8-flash:
      generation_config_defaults:
        temperature: 0.3
      lock_generation_config_indexes: [4]
"""

_FAKE_DISCOVERED = [
    {
        "id": "models/" + FLASH,
        "displayName": "Gemini 3.8 Flash",
        "thinkingLevels": [1, 2, 3],
        "defaultThinkingLevel": 2,
    },
    {
        "id": NEON,
        "displayName": "Gemini 4 Neon",
        "thinkingLevels": [1, 2, 3, 6],
        "defaultThinkingLevel": None,
    },
]


def _write_config(tmp_path, content: str = _PROFILE_CONFIG):
    config = tmp_path / "config.yaml"
    config.write_text(content, encoding="utf-8")
    return config


def _names(overrides: dict) -> dict:
    return {
        model: {
            key: (value.name if hasattr(value, "name") else value)
            for key, value in item.items()
        }
        for model, item in overrides.items()
    }


def _load(config) -> dict:
    return yaml.safe_load(config.read_text(encoding="utf-8"))


# ---------------------------------------------------------------------------
# 读取
# ---------------------------------------------------------------------------


def test_overrides_report_explicit_state_only(tmp_path):
    config = _write_config(tmp_path)
    # 3.8-flash 写了 lock 列表但不含 16 → 显式未锁；没有档位覆盖 → None。
    assert _names(get_model_thinking_level_overrides(config)) == {
        FLASH: {"level": None, "locked": False}
    }
    # neon 没有任何模型级配置 → 不出现（沿用档案）。
    assert NEON not in get_model_thinking_level_overrides(config)


def test_resolved_level_merges_profile_then_override(tmp_path):
    config = _write_config(tmp_path)
    update_model_thinking_levels([{"model": NEON, "level": "xhigh"}], config)
    resolved = resolve_model_thinking_level(NEON, config_path=config)
    assert resolved["level"] is ThinkingLevel.EXTRA_HIGH
    assert resolved["locked"] is False  # 档位覆盖不等于锁定
    # 未单独设置的模型沿用档案档位。
    assert (
        resolve_model_thinking_level(FLASH, config_path=config)["level"]
        is ThinkingLevel.MEDIUM
    )


# ---------------------------------------------------------------------------
# 写入
# ---------------------------------------------------------------------------


def test_set_level_and_lock_preserves_other_keys(tmp_path):
    config = _write_config(tmp_path)
    update_model_thinking_levels(
        [{"model": NEON, "level": "xhigh", "locked": True}], config
    )
    models = _load(config)["model_defaults"]["models"]
    assert models[NEON] == {
        "generation_config_defaults": {"thinking_config": {"level": "EXTRA_HIGH"}},
        "lock_generation_config_indexes": [16],
    }
    # 既有条目的其他生成参数与锁定槽位原样保留，只增删 16。
    update_model_thinking_levels(
        [{"model": FLASH, "level": "LOW", "locked": True}], config
    )
    assert _load(config)["model_defaults"]["models"][FLASH] == {
        "generation_config_defaults": {
            "temperature": 0.3,
            "thinking_config": {"level": "LOW"},
        },
        "lock_generation_config_indexes": [4, 16],
    }
    resolved = resolve_model_thinking_level(FLASH, config_path=config)
    assert resolved["level"] is ThinkingLevel.LOW
    assert resolved["locked"] is True


def test_locked_flag_absent_leaves_lock_list_untouched(tmp_path):
    config = _write_config(tmp_path)
    update_model_thinking_levels([{"model": NEON, "level": "HIGH"}], config)
    assert NEON not in get_model_thinking_level_overrides(config) or (
        get_model_thinking_level_overrides(config)[NEON]["locked"] is None
    )
    assert (
        "lock_generation_config_indexes"
        not in _load(config)["model_defaults"]["models"][NEON]
    )


def test_clear_level_removes_override_but_keeps_rest(tmp_path):
    config = _write_config(tmp_path)
    update_model_thinking_levels([{"model": FLASH, "level": "LOW"}], config)
    update_model_thinking_levels([{"model": FLASH, "level": None}], config)
    assert _load(config)["model_defaults"]["models"][FLASH] == {
        "generation_config_defaults": {"temperature": 0.3},
        "lock_generation_config_indexes": [4],
    }
    # 条目只剩空壳时整条删除，不堆积。
    update_model_thinking_levels([{"model": NEON, "level": "HIGH"}], config)
    update_model_thinking_levels([{"model": NEON, "level": None}], config)
    assert NEON not in _load(config)["model_defaults"]["models"]


def test_explicit_unlock_overrides_profile_lock(tmp_path):
    config = _write_config(
        tmp_path,
        _PROFILE_CONFIG
        + """
      lock_generation_config_indexes: [16]
""",
    )
    # 档案锁了 16；模型级显式解锁 → 写 []，生效为未锁。
    update_model_thinking_levels([{"model": NEON, "locked": False}], config)
    assert _load(config)["model_defaults"]["models"][NEON] == {
        "lock_generation_config_indexes": []
    }
    resolved = resolve_model_thinking_level(NEON, config_path=config)
    assert resolved["level"] is ThinkingLevel.MEDIUM
    assert resolved["locked"] is False


def test_lock_with_inherited_level_is_allowed(tmp_path):
    config = _write_config(tmp_path)
    # 不写档位只加锁 → 锁住的是档案档位。
    update_model_thinking_levels([{"model": NEON, "locked": True}], config)
    resolved = resolve_model_thinking_level(NEON, config_path=config)
    assert resolved["level"] is ThinkingLevel.MEDIUM
    assert resolved["locked"] is True


def test_reuses_existing_key_ignoring_case_and_prefix(tmp_path):
    config = _write_config(
        tmp_path,
        "model_defaults:\n  models:\n    models/Gemini-4-NEON:\n      generation_config_defaults: {temperature: 0.7}\n",
    )
    update_model_thinking_levels([{"model": "GEMINI-4-NEON", "level": "low"}], config)
    models = _load(config)["model_defaults"]["models"]
    assert list(models) == ["models/Gemini-4-NEON"]
    assert models["models/Gemini-4-NEON"]["generation_config_defaults"] == {
        "temperature": 0.7,
        "thinking_config": {"level": "LOW"},
    }


@pytest.mark.parametrize(
    ("model", "level", "fragment"),
    [
        (FLASH, "VERY_HIGH", "可用档位: LOW, MEDIUM, HIGH"),
        (FLASH, 5, "不支持档位 VERY_HIGH"),
        (IMAGE, "LOW", "不支持档位 LOW"),
        (FLASH, "bogus", "思考档位不合法"),
    ],
)
def test_rejects_unsupported_levels(tmp_path, model, level, fragment):
    config = _write_config(tmp_path)
    with pytest.raises(ThinkingLevelConfigError, match=fragment):
        update_model_thinking_levels([{"model": model, "level": level}], config)
    # 拒绝时整批不落盘。
    assert _load(config) == yaml.safe_load(_PROFILE_CONFIG)


def test_unknown_model_is_allowed_and_empty_batch_is_noop(tmp_path):
    config = _write_config(tmp_path)
    update_model_thinking_levels([{"model": "totally-unknown", "level": "max"}], config)
    assert _load(config)["model_defaults"]["models"]["totally-unknown"] == {
        "generation_config_defaults": {"thinking_config": {"level": "EXTRA_HIGH"}}
    }
    before = config.read_text(encoding="utf-8")
    update_model_thinking_levels([], config)
    assert config.read_text(encoding="utf-8") == before


def test_missing_model_id_is_rejected(tmp_path):
    config = _write_config(tmp_path)
    with pytest.raises(ThinkingLevelConfigError, match="缺少模型 ID"):
        update_model_thinking_levels([{"level": "HIGH"}], config)


def test_bad_entry_shape_is_rejected(tmp_path):
    config = _write_config(tmp_path)
    with pytest.raises(ThinkingLevelConfigError, match="非法的模型条目"):
        malformed = cast("Sequence[Mapping[str, object]]", ["gemini-4-neon"])
        update_model_thinking_levels(malformed, config)


# ---------------------------------------------------------------------------
# 面板 API 往返
# ---------------------------------------------------------------------------


async def test_panel_api_round_trip(tmp_path, monkeypatch):
    config = _write_config(tmp_path)
    monkeypatch.setenv("AISTUDIO_CONFIG_FILE", str(config))
    monkeypatch.setattr(settings, "web_password", "")
    monkeypatch.setattr(
        discovery.model_discovery,
        "get_models",
        AsyncMock(return_value=list(_FAKE_DISCOVERED)),
    )

    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app), base_url="http://test"
    ) as client:
        resp = await client.get("/config/thinking-levels")
        assert resp.status_code == 200, resp.text
        data = resp.json()
        by_id = {item["id"]: item for item in data["models"]}
        # models/ 前缀被剥掉；目录档位升序给出；显式值与生效值分开报告。
        assert set(by_id) == {FLASH, NEON}
        assert by_id[FLASH]["supportedLevels"] == [1, 2, 3]
        assert by_id[FLASH]["defaultLevel"] == 2
        assert by_id[FLASH]["level"] is None
        assert by_id[FLASH]["locked"] is False
        assert by_id[FLASH]["effectiveLevel"] == "MEDIUM"
        assert by_id[FLASH]["source"] == "profile"
        assert by_id[NEON]["locked"] is None  # 沿用档案
        assert by_id[NEON]["defaultLevel"] is None
        assert data["unlisted"] == []

        # 保存：neon 极致思考并锁定；flash 清除档位（本就没有）不动。
        resp = await client.put(
            "/config/thinking-levels",
            json={"models": [{"model": NEON, "level": "EXTRA_HIGH", "locked": True}]},
        )
        assert resp.status_code == 200, resp.text
        data = resp.json()
        assert data["ok"] is True
        neon = {item["id"]: item for item in data["models"]}[NEON]
        assert (
            neon["level"],
            neon["locked"],
            neon["effectiveLevel"],
            neon["effectiveLocked"],
        ) == (
            "EXTRA_HIGH",
            True,
            "EXTRA_HIGH",
            True,
        )
        assert neon["source"] == "model"

        # 清除：显式 null → 回落档案，同时解锁（锁定未动则保持）。
        resp = await client.put(
            "/config/thinking-levels",
            json={"models": [{"model": NEON, "level": None, "locked": False}]},
        )
        assert resp.status_code == 200, resp.text
        neon = {item["id"]: item for item in resp.json()["models"]}[NEON]
        assert (neon["level"], neon["locked"], neon["effectiveLevel"]) == (
            None,
            False,
            "MEDIUM",
        )

        # 目录不支持的档位 → 400，消息列出可用档位。
        resp = await client.put(
            "/config/thinking-levels",
            json={"models": [{"model": FLASH, "level": "EXTRA_HIGH"}]},
        )
        assert resp.status_code == 400
        # 错误体走 Gemini 风格的 error.message。
        assert "可用档位: LOW, MEDIUM, HIGH" in resp.json()["error"]["message"]

        # 空条目列表 → 200，不改动配置。
        snapshot = config.read_text(encoding="utf-8")
        resp = await client.put("/config/thinking-levels", json={"models": []})
        assert resp.status_code == 200
        assert config.read_text(encoding="utf-8") == snapshot


async def test_panel_lists_unlisted_configured_models(tmp_path, monkeypatch):
    config = _write_config(tmp_path)
    update_model_thinking_levels([{"model": "retired-model", "level": "HIGH"}], config)
    monkeypatch.setenv("AISTUDIO_CONFIG_FILE", str(config))
    monkeypatch.setattr(settings, "web_password", "")
    monkeypatch.setattr(
        discovery.model_discovery,
        "get_models",
        AsyncMock(return_value=[_FAKE_DISCOVERED[1]]),
    )
    async with httpx.AsyncClient(
        transport=httpx.ASGITransport(app=app), base_url="http://test"
    ) as client:
        data = (await client.get("/config/thinking-levels")).json()
    assert [item["id"] for item in data["models"]] == [NEON]
    # 已配置（档位或锁定列表）但不在目录中的条目单独报出，供面板提示；
    # 新目录模型无需任何操作即出现在列表里。
    assert data["unlisted"] == [FLASH, "retired-model"]


def test_panel_write_feeds_request_builder(tmp_path, monkeypatch):
    """面板写入 → resolve_model_defaults → 请求体：客户端 HIGH 被忽略。"""
    from aistudio_api.infrastructure.gateway import wire_codec
    from aistudio_api.infrastructure.gateway.wire_codec import AistudioWireCodec
    from aistudio_api.infrastructure.gateway.wire_spec import GenerationConfigIndex

    config = _write_config(tmp_path)
    monkeypatch.setenv("AISTUDIO_CONFIG_FILE", str(config))
    update_model_thinking_levels(
        [{"model": NEON, "level": "low", "locked": True}], config
    )

    codec = AistudioWireCodec()
    request = codec.build_request(
        model=NEON,
        contents=[],
        generation_config_overrides={"thinking_config": [1, None, None, 3]},
    )
    values = request.generation_config.values
    assert values[GenerationConfigIndex.THINKING_CONFIG] == [1, None, None, 1]
    assert wire_codec.resolve_model_defaults is md.resolve_model_defaults
