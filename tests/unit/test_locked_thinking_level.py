"""模型档案「锁定生成参数槽位」的回归测试。

``lock_generation_config_indexes`` 与 ``clear_generation_config_indexes`` 互补：
锁定的槽位在应用客户端参数之后用档案值强制覆盖，等价于「档案里把思考强度
设成 LOW 并锁定，则客户端传 HIGH/MEDIUM 也一律按 LOW 发给上游」。
"""

from unittest import mock

import pytest

from aistudio_api.infrastructure.gateway import wire_codec
from aistudio_api.infrastructure.gateway.model_defaults import (
    ModelDefaults,
    locked_generation_config_overrides,
    resolve_model_defaults,
)
from aistudio_api.infrastructure.gateway.wire_codec import AistudioWireCodec
from aistudio_api.infrastructure.gateway.wire_spec import GenerationConfigIndex

MODEL = "gemini-3.5-flash"
LOW_WIRE = [1, None, None, 1]
HIGH_WIRE = [1, None, None, 3]
MEDIUM_WIRE = [1, None, None, 2]


def _defaults(
    thinking: list | None = LOW_WIRE,
    *,
    lock: tuple[int, ...] = (),
    clear: tuple[int, ...] = (),
) -> ModelDefaults:
    gen: dict[str, object] = (
        {"thinking_config": thinking} if thinking is not None else {}
    )
    return ModelDefaults(
        generation_config_defaults=gen,
        clear_generation_config_indexes=clear,
        lock_generation_config_indexes=lock,
    )


def _build(defaults: ModelDefaults, overrides: dict | None, model: str = MODEL):
    codec = AistudioWireCodec()
    with mock.patch.object(wire_codec, "resolve_model_defaults", lambda _m: defaults):
        request = codec.build_request(
            model=model,
            contents=[],
            generation_config_overrides=overrides,
        )
    return request.generation_config


def _slot(gc, index: int) -> object:
    """读取槽位；尾部 null 已被裁剪时视为 None。"""
    values = gc.values
    return values[index] if index < len(values) else None


def _thinking(gc) -> object:
    return _slot(gc, GenerationConfigIndex.THINKING_CONFIG)


def test_client_value_wins_without_lock():
    """未锁定：保持历史行为，客户端显式指定的档位优先于档案默认值。"""
    assert _thinking(_build(_defaults(), {"thinking_config": HIGH_WIRE})) == HIGH_WIRE
    assert (
        _thinking(_build(_defaults(), {"thinking_config": MEDIUM_WIRE})) == MEDIUM_WIRE
    )


def test_lock_forces_profile_level_over_client():
    """锁定 16 号槽：客户端传 HIGH / MEDIUM / 不传，一律下发档案的 LOW。"""
    locked = _defaults(lock=(GenerationConfigIndex.THINKING_CONFIG,))
    for overrides in (
        None,
        {"thinking_config": HIGH_WIRE},
        {"thinking_config": MEDIUM_WIRE},
    ):
        assert _thinking(_build(locked, overrides)) == LOW_WIRE


def test_lock_does_not_depend_on_client_presence():
    """客户端完全不带 thinkingConfig 时，锁定值同样要写进 wire。"""
    locked = _defaults(
        thinking=[1, 1024, None, 2], lock=(GenerationConfigIndex.THINKING_CONFIG,)
    )
    assert _thinking(_build(locked, None)) == [1, 1024, None, 2]


def test_lock_skips_directory_snapping():
    """锁定值原样下发：不被目录吸附改写成模型支持的其它档位。"""
    locked = _defaults(lock=(GenerationConfigIndex.THINKING_CONFIG,))
    with mock.patch.object(
        wire_codec,
        "snap_thinking_wire_to_model",
        side_effect=AssertionError("不应吸附"),
    ):
        assert _thinking(_build(locked, None)) == LOW_WIRE


def test_clear_wins_over_lock():
    """同一槽位既清空又锁定时以清空为准（值已被清除，没有可强制的对象）。"""
    both = _defaults(
        lock=(GenerationConfigIndex.THINKING_CONFIG,),
        clear=(GenerationConfigIndex.THINKING_CONFIG,),
    )
    assert locked_generation_config_overrides(both) == {}
    # 清空只作用于档案默认值，不屏蔽客户端——因此客户端 HIGH 依然生效。
    assert _thinking(_build(both, {"thinking_config": HIGH_WIRE})) == HIGH_WIRE


def test_lock_ignores_unknown_slots():
    """锁定一个档案里没有取值的槽位不会凭空产生参数。"""
    forced = locked_generation_config_overrides(_defaults(lock=(17, 26)))
    assert forced == {}


def test_pure_speech_request_drops_locked_thinking_and_max_tokens():
    """纯语音（TTS）请求不接受思考预算与输出上限，语音净化优先于锁定。"""
    locked = ModelDefaults(
        generation_config_defaults={
            "thinking_config": LOW_WIRE,
            "max_tokens": 65536,
        },
        lock_generation_config_indexes=(
            GenerationConfigIndex.THINKING_CONFIG,
            GenerationConfigIndex.MAX_TOKENS,
        ),
    )
    gc = _build(
        locked,
        {"response_modalities": [3]},
        model="gemini-3.1-flash-tts-preview",
    )
    assert _slot(gc, GenerationConfigIndex.THINKING_CONFIG) is None
    assert _slot(gc, GenerationConfigIndex.MAX_TOKENS) is None


def test_lock_survives_yaml_profile_merge(tmp_path):
    """config.yaml 里 profile 锁定的槽位，经 resolve_model_defaults 后依然生效。"""
    config_path = tmp_path / "config.yaml"
    config_path.write_text(
        """
model_defaults:
  profiles:
    - name: force_low_thinking
      match:
        prefixes: [gemini-]
      generation_config_defaults:
        thinking_config:
          level: LOW
      lock_generation_config_indexes: [16]
  models:
    gemini-3.5-flash:
      generation_config_defaults:
        temperature: 0.3
"""
    )
    defaults = resolve_model_defaults(MODEL, config_path=config_path)
    assert defaults.lock_generation_config_indexes == (16,)
    codec = AistudioWireCodec()
    with mock.patch.object(wire_codec, "resolve_model_defaults", lambda _m: defaults):
        gc = codec.build_request(
            model=MODEL,
            contents=[],
            generation_config_overrides={"thinking_config": HIGH_WIRE},
        ).generation_config
    assert _thinking(gc) == LOW_WIRE


def test_lock_survives_model_override_merge(tmp_path):
    """模型级 override 不携带 lock 字段时，profile 的锁定不会被抹掉。"""
    config_path = tmp_path / "config.yaml"
    config_path.write_text(
        """
model_defaults:
  profiles:
    - name: force_low_thinking
      match:
        exact: [gemini-3.5-flash]
      generation_config_defaults:
        thinking_config:
          level: LOW
      lock_generation_config_indexes: [16]
  models:
    gemini-3.5-flash:
      generation_config_defaults:
        temperature: 0.7
"""
    )
    defaults = resolve_model_defaults(MODEL, config_path=config_path)
    assert defaults.lock_generation_config_indexes == (16,)
    assert defaults.generation_config_defaults["temperature"] == 0.7


def test_lock_can_be_cleared_by_model_override(tmp_path):
    """模型级 override 显式写 lock_generation_config_indexes: [] 可解除锁定。"""
    config_path = tmp_path / "config.yaml"
    config_path.write_text(
        """
model_defaults:
  profiles:
    - name: force_low_thinking
      match:
        prefixes: [gemini-]
      generation_config_defaults:
        thinking_config:
          level: LOW
      lock_generation_config_indexes: [16]
  models:
    gemini-3.5-flash:
      lock_generation_config_indexes: []
"""
    )
    defaults = resolve_model_defaults(MODEL, config_path=config_path)
    assert defaults.lock_generation_config_indexes == ()


def test_lock_other_slots_still_allow_client_thinking():
    """只锁定别的槽位（如温度）时，思考强度仍由客户端决定。"""
    locked = ModelDefaults(
        generation_config_defaults={"thinking_config": LOW_WIRE, "temperature": 0.2},
        lock_generation_config_indexes=(GenerationConfigIndex.TEMPERATURE,),
    )
    gc = _build(locked, {"thinking_config": HIGH_WIRE, "temperature": 0.9})
    assert _thinking(gc) == HIGH_WIRE
    assert _slot(gc, GenerationConfigIndex.TEMPERATURE) == 0.2


def test_locked_value_reaches_encoded_body(tmp_path):
    """端到端：锁定值出现在最终请求体的 generation_config 数组里。"""
    locked = _defaults(lock=(GenerationConfigIndex.THINKING_CONFIG,))
    codec = AistudioWireCodec()
    with mock.patch.object(wire_codec, "resolve_model_defaults", lambda _m: locked):
        body = codec.encode(
            codec.build_request(
                model=MODEL,
                contents=[],
                generation_config_overrides={"thinking_config": HIGH_WIRE},
            )
        )
    import json

    parsed = json.loads(body)
    assert parsed[3][GenerationConfigIndex.THINKING_CONFIG] == LOW_WIRE


@pytest.mark.parametrize("level_wire", [[1, None, None, 1], [1, None, None, 3]])
def test_lock_is_idempotent(level_wire):
    """锁定同一档位多次构造请求，结果稳定（不累积、不被前一次污染）。"""
    locked = _defaults(
        thinking=level_wire, lock=(GenerationConfigIndex.THINKING_CONFIG,)
    )
    first = _thinking(_build(locked, {"thinking_config": HIGH_WIRE}))
    second = _thinking(_build(locked, {"thinking_config": HIGH_WIRE}))
    assert first == level_wire == second
