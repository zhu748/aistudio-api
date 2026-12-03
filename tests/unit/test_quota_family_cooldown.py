"""上游配额家族（ListQuotaModels）移植的回归测试。

同一配额家族的模型共用当日额度：任一模型 429 冷却后，同族兄弟也必须
一起判为不可用，否则轮询会继续往已知打不通的模型上白烧请求。
"""

import pytest

from aistudio_api.application.account_rotator import AccountStats
from aistudio_api.infrastructure.gateway import model_discovery as discovery_module
from aistudio_api.infrastructure.gateway.model_discovery import (
    ModelDiscoveryService,
    model_discovery,
)


def _raw_quota_models() -> list:
    """ListQuotaModels 的最小真实形态：raw[0] = 家族列表。"""
    return [
        [
            [
                "family-flash",
                None,
                None,
                None,
                [["models/gemini-3.8-flash", 1], ["models/gemini-3.8-flash-lite", 1]],
            ],
            [
                "family-pro",
                None,
                None,
                None,
                [["models/gemini-3.8-pro", 1]],
            ],
        ]
    ]


def test_parse_quota_models_builds_family_map():
    service = ModelDiscoveryService()
    mapping = service._parse_quota_models(_raw_quota_models())
    assert mapping == {
        "gemini-3.8-flash": "family-flash",
        "gemini-3.8-flash-lite": "family-flash",
        "gemini-3.8-pro": "family-pro",
    }
    assert service.get_quota_family_siblings("gemini-3.8-flash") == (
        "gemini-3.8-flash",
        "gemini-3.8-flash-lite",
    )
    # models/ 前缀与大小写都要归一
    assert service.get_quota_family_siblings("models/Gemini-3.8-Flash") == (
        "gemini-3.8-flash",
        "gemini-3.8-flash-lite",
    )


def test_parse_quota_models_tolerates_garbage():
    service = ModelDiscoveryService()
    assert service._parse_quota_models(None) == {}
    assert service._parse_quota_models([]) == {}
    assert service._parse_quota_models([[]]) == {}
    assert service._parse_quota_models([[["", None], [123], "x"]]) == {}
    # 未知模型退化为「只有自己」，不抛错
    assert service.get_quota_family_siblings("gemini-unknown") == ("gemini-unknown",)


@pytest.fixture()
def flash_family(monkeypatch):
    """把家族表注入全局单例，测试结束自动还原。"""
    monkeypatch.setattr(
        model_discovery,
        "_quota_family_map",
        {
            "gemini-3.8-flash": "family-flash",
            "gemini-3.8-flash-lite": "family-flash",
            "gemini-3.8-pro": "family-pro",
        },
    )
    monkeypatch.setattr(
        model_discovery,
        "_quota_family_members",
        {
            "family-flash": ["gemini-3.8-flash", "gemini-3.8-flash-lite"],
            "family-pro": ["gemini-3.8-pro"],
        },
    )
    monkeypatch.setattr(discovery_module, "model_discovery", model_discovery)
    return model_discovery


def test_sibling_cooldown_blocks_same_family(flash_family):
    stats = AccountStats(account_id="acc_family")
    assert stats.is_available("gemini-3.8-flash-lite")

    stats.record_rate_limited(model="gemini-3.8-flash")

    # 同族兄弟被一起判为不可用，且冷却剩余时间取兄弟中最晚的
    assert not stats.is_available("gemini-3.8-flash-lite")
    assert stats.get_cooldown_remaining("gemini-3.8-flash-lite") > 0
    # 不同家族不受影响
    assert stats.is_available("gemini-3.8-pro")


def test_without_family_map_behaviour_is_unchanged(monkeypatch):
    monkeypatch.setattr(model_discovery, "_quota_family_map", {})
    monkeypatch.setattr(model_discovery, "_quota_family_members", {})
    stats = AccountStats(account_id="acc_isolated")
    stats.record_rate_limited(model="gemini-3.8-flash")
    assert not stats.is_available("gemini-3.8-flash")
    assert stats.is_available("gemini-3.8-flash-lite")
