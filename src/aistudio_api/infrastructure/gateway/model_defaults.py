"""Model-specific default behaviors for AI Studio wire requests."""

from __future__ import annotations

import contextlib
import copy
import hashlib
import os
import threading
from collections.abc import Callable, Iterator, Mapping, Sequence
from dataclasses import dataclass, field
from functools import lru_cache
from pathlib import Path

import yaml

from aistudio_api.config import (
    DEFAULT_TEXT_MODEL,
    config_file_path,
    resolve_config_file,
)
from aistudio_api.infrastructure.utils.common import atomic_write_text
from aistudio_api.infrastructure.utils.logger import get_logger

from .wire_types import (
    AistudioImageOutputMode,
    AistudioThinkingConfig,
    ImageOutputType,
    MediaResolution,
    ThinkingLevel,
)

logger = get_logger("model_defaults")

_resolve_config_path = resolve_config_file
_SAFETY_CATEGORY_ORDER = (
    ("harassment", 7),
    ("hate", 8),
    ("sexually explicit", 9),
    ("dangerous content", 10),
)


@dataclass(frozen=True)
class ModelDefaults:
    is_image_model: bool = False
    default_tools: tuple[str, ...] = ()
    generation_config_defaults: dict[str, object] = field(default_factory=dict)
    clear_generation_config_indexes: tuple[int, ...] = ()
    lock_generation_config_indexes: tuple[int, ...] = ()
    safety_settings: tuple[tuple[object, ...], ...] | None = None
    disable_safety_settings: bool = False
    drop_unsupported_params: bool = False
    specified_fields: frozenset[str] = frozenset()

    def generation_config_overrides(self) -> dict[str, object]:
        return dict(self.generation_config_defaults)

    def safety_settings_overrides(self) -> list[list[object]] | None:
        if self.safety_settings is None:
            return None
        return [list(item) for item in self.safety_settings]

    def merged(self, other: ModelDefaults) -> ModelDefaults:
        merged_generation = dict(self.generation_config_defaults)
        merged_generation.update(other.generation_config_defaults)
        merged_tools = self.default_tools + tuple(
            tool for tool in other.default_tools if tool not in self.default_tools
        )
        merged_indexes = self.clear_generation_config_indexes + tuple(
            idx
            for idx in other.clear_generation_config_indexes
            if idx not in self.clear_generation_config_indexes
        )
        merged_locks = self.lock_generation_config_indexes + tuple(
            idx
            for idx in other.lock_generation_config_indexes
            if idx not in self.lock_generation_config_indexes
        )
        return ModelDefaults(
            is_image_model=self.is_image_model or other.is_image_model,
            default_tools=merged_tools,
            generation_config_defaults=merged_generation,
            clear_generation_config_indexes=merged_indexes,
            lock_generation_config_indexes=merged_locks,
            safety_settings=other.safety_settings
            if other.safety_settings is not None
            else self.safety_settings,
            disable_safety_settings=self.disable_safety_settings
            or other.disable_safety_settings,
            drop_unsupported_params=(
                other.drop_unsupported_params
                if "drop_unsupported_params" in other.specified_fields
                else self.drop_unsupported_params
            ),
            specified_fields=self.specified_fields | other.specified_fields,
        )

    def overridden(self, other: ModelDefaults) -> ModelDefaults:
        merged_generation = dict(self.generation_config_defaults)
        if "generation_config_defaults" in other.specified_fields:
            merged_generation.update(other.generation_config_defaults)
        return ModelDefaults(
            is_image_model=other.is_image_model
            if "is_image_model" in other.specified_fields
            else self.is_image_model,
            default_tools=other.default_tools
            if "default_tools" in other.specified_fields
            else self.default_tools,
            generation_config_defaults=merged_generation,
            clear_generation_config_indexes=(
                other.clear_generation_config_indexes
                if "clear_generation_config_indexes" in other.specified_fields
                else self.clear_generation_config_indexes
            ),
            lock_generation_config_indexes=(
                other.lock_generation_config_indexes
                if "lock_generation_config_indexes" in other.specified_fields
                else self.lock_generation_config_indexes
            ),
            safety_settings=other.safety_settings
            if "safety_settings" in other.specified_fields
            else self.safety_settings,
            disable_safety_settings=(
                other.disable_safety_settings
                if "disable_safety_settings" in other.specified_fields
                else self.disable_safety_settings
            ),
            drop_unsupported_params=(
                other.drop_unsupported_params
                if "drop_unsupported_params" in other.specified_fields
                else self.drop_unsupported_params
            ),
            specified_fields=self.specified_fields | other.specified_fields,
        )


@dataclass(frozen=True)
class ModelProfile:
    name: str
    exact: tuple[str, ...] = ()
    prefixes: tuple[str, ...] = ()
    contains: tuple[str, ...] = ()
    defaults: ModelDefaults = field(default_factory=ModelDefaults)

    def matches(self, model: str) -> bool:
        return bool(
            (self.exact and model in self.exact)
            or any(model.startswith(prefix) for prefix in self.prefixes)
            or any(token in model for token in self.contains)
        )


def normalize_model_name(model: str) -> str:
    """Normalize model string (strip, lowercase, remove 'models/' prefix)."""
    return model.strip().removeprefix("models/").lower()


_normalize_model_name = normalize_model_name


def _safe_int(value: object, default: int) -> int:
    """把配置里的数值字段稳妥转成 int，坏值回退默认值而不是抛异常。

    config.yaml 由用户手写，``daily_limit: "20/天"`` 这类脏值会直接让
    ``/api/stats`` 与选路热路径 500，因此这里统一兜底。
    """
    if isinstance(value, bool) or value is None:
        return default
    try:
        return int(str(value))
    except (TypeError, ValueError):
        return default


def canonicalize_model_alias(model: str) -> str:
    """Resolve a well-known model alias to its canonical id for profile matching.

    e.g. ``nano-banana`` → ``gemini-3.1-flash-lite-image``. Unlike
    :func:`normalize_model_name` this is NOT used as a state key (daily stats,
    rotator keys), so callers that need a stable identity must keep using the
    plain normalizer.
    """
    name = normalize_model_name(model)
    if not name:
        return name
    try:
        from .model_discovery import _EXTRA_GUARANTEED_MODELS, _FALLBACK_MODELS

        for info in (*_FALLBACK_MODELS, *_EXTRA_GUARANTEED_MODELS):
            canonical = str(info.get("id") or info.get("name") or "").lower()
            aliases = info.get("aliases")
            if isinstance(aliases, list) and any(
                str(a).lower() == name for a in aliases
            ):
                return canonical.removeprefix("models/")
    except Exception:
        pass
    return name


# 原生接受「以 model 轮结尾」请求的模型（真 assistant prefill 语义）。
# 对照 AIStudio2API internal/aistudio/turns.go 的 nativePrefillModels
# （2026-11 快照）：这些模型上游不报 400 "Requests ending with a model
# turn are not supported"，末尾 assistant 轮可直接透传。gemma- 前缀
# 模型同样接受（见 model_supports_native_prefill）。
# 白名单刻意收窄为已验证模型：未知/新模型（如 gemini-4 系、3.7/3.8）
# 默认按「需要续写改写」处理（本项目 2026-11-14 真机五形态判别：非白
# 名单模型 model 结尾 400），由 _rewrite_model_tail_for_continuation
# 剥离尾部 model 轮并改写为系统指令续写，方向为默认拒绝。
_NATIVE_PREFILL_MODELS: frozenset[str] = frozenset(
    {
        "gemini-3.1-pro-preview",
        "gemini-pro-latest",
        "gemini-3.1-flash-lite",
        "gemini-3-flash-preview",
        "gemini-omni-1.1-flash",
        "gemini-nano-banana-2.1",
        "gemini-3.1-flash-image",
        "gemini-3.1-flash-lite-image",
        "gemini-3-pro-image",
        "gemini-2.5-flash-image",
    }
)


def model_supports_native_prefill(model: str) -> bool:
    """模型是否原生接受 model 轮结尾（assistant prefill），无需续写改写。

    判定顺序：规范化名（去 ``models/`` 前缀 + 小写）命中白名单、别名解析
    后的规范名命中（``nano-banana`` → ``gemini-3.1-flash-lite-image``）、
    或 gemma- 前缀（AIStudio2API 同规则：Gemma 系模型全部原生接受）。
    其余（含 gemini-4 系 / 3.5 / 3.7 / 3.8 等较新模型与未知模型）返回
    False，由调用方改写尾部 model 轮（正文前缀并入系统指令续写）。
    """
    name = normalize_model_name(model)
    if not name:
        return False
    if name.startswith("gemma-") or name in _NATIVE_PREFILL_MODELS:
        return True
    canonical = canonicalize_model_alias(model)
    return canonical != name and (
        canonical.startswith("gemma-") or canonical in _NATIVE_PREFILL_MODELS
    )


def _cached_model_info_for(model: str) -> Mapping[str, object] | None:
    """查询模型元数据（ListModels 缓存 → 静态保底目录），无则返回 None。

    供浏览器形态默认值的模型自适应（思考默认档 / flag13 / 输出上限）使用；
    惰性导入避免 model_discovery ↔ model_defaults 循环依赖。
    """
    name = normalize_model_name(model)
    if not name:
        return None
    try:
        from .model_discovery import model_discovery

        return model_discovery.get_cached_model_info(name)
    except Exception:
        return None


# 思考档位逻辑顺序（数值与逻辑序不同：MINIMAL=4 但强度最低）。
# 与 AI Studio 前端 pmi() 映射一致；2026-11 目录曾实测最高新档 5，
# 2026-11-15 真机抓包确认目录最高档已上移至 EXTRA_HIGH(6)（UI Extra High
# 档发送 [1,null,null,6] → 200；5 → 400 "EXTRA_HIGH is not supported"，
# 仅 gemini-4-hydrogen 开放，carbon/argon 仍 [1,2,3]）。
_THINKING_LEVEL_ORDER: tuple[ThinkingLevel, ...] = (
    ThinkingLevel.MINIMAL,
    ThinkingLevel.LOW,
    ThinkingLevel.MEDIUM,
    ThinkingLevel.HIGH,
    ThinkingLevel.VERY_HIGH,
    ThinkingLevel.EXTRA_HIGH,
)


def snap_thinking_level_to_supported(
    model: str, level: ThinkingLevel
) -> ThinkingLevel | None:
    """将思考等级吸附到模型支持的最接近档位（自动升/降档）。

    规则（依据上游 ListModels 的 thinkingLevels 元数据）:
    - 档位已支持 → 原样返回
    - 未支持 → 就近吸附；距离相同时优先升档（避免思考能力被意外削弱）
      例: nano-banana-2.1 支持 MINIMAL/MEDIUM/HIGH，传入 LOW → 升到 MEDIUM
    - 模型不支持任何思考等级 → 返回 None（丢弃配置，避免上游 400）
    - 无模型元数据（未拉取/未命中）→ 原样返回（信任调用方）
    """
    info = _cached_model_info_for(model)
    if not info:
        return level
    raw_levels = info.get("thinkingLevels")
    if not isinstance(raw_levels, list):
        return level
    supported: list[int] = [
        int(x)
        for x in raw_levels
        if isinstance(x, (int, float)) and not isinstance(x, bool)
    ]
    if not supported:
        return None
    if int(level) in supported:
        return level
    pos = _THINKING_LEVEL_ORDER.index(level)
    best: ThinkingLevel | None = None
    best_pos = -1
    for i, lv in enumerate(_THINKING_LEVEL_ORDER):
        if int(lv) not in supported:
            continue
        # 距离更近优先；距离相同取更强的档位（升档优先）
        if (
            best is None
            or abs(i - pos) < abs(best_pos - pos)
            or (abs(i - pos) == abs(best_pos - pos) and i > best_pos)
        ):
            best = lv
            best_pos = i
    if best is not None and best is not level:
        from aistudio_api.infrastructure.utils.logger import get_logger

        get_logger("model_defaults").info(
            "思考档位自动兼容: model=%s, 请求=%s → 实际=%s",
            model,
            level.name,
            best.name,
        )
    return best


def snap_thinking_wire_to_model(
    model: str, wire: list[object] | None
) -> list[object] | None:
    """对已编码的 thinking wire 数组做模型档位兼容吸附。

    wire 结构: [mode, budget?, ..., level?]（level 在 index 3）。
    - 含 level → 吸附档位（不支持任何思考则丢弃整段配置）
    - 仅 budget → 模型不支持思考时丢弃（新目录已无预算模式模型）
    """
    if not isinstance(wire, list) or not wire:
        return wire
    level_raw = wire[3] if len(wire) > 3 else None
    if isinstance(level_raw, int) and not isinstance(level_raw, bool):
        try:
            level = ThinkingLevel(level_raw)
        except ValueError:
            # Unknown upstream level code: keep the wire unchanged rather than
            # raising ValueError out of the request path (→ HTTP 500).
            return wire
        snapped = snap_thinking_level_to_supported(model, level)
        if snapped is None:
            return None
        new_wire = list(wire)
        new_wire[3] = int(snapped)
        return new_wire
    # 仅预算模式（无 level）：检查模型是否支持思考
    info = _cached_model_info_for(model)
    if info:
        raw_levels = info.get("thinkingLevels")
        if isinstance(raw_levels, list) and not raw_levels:
            return None
    return wire


def browser_default_thinking_wire(model: str) -> list[object]:
    """返回模型「浏览器形态」默认思考 wire（抓包对齐的请求构造用）。

    2026-11 真机抓包 + ListModels 元数据交叉验证：AI Studio 前端默认携带
    思考配置 [1, null, null, <模型默认档>]，其中默认档取自目录元数据
    ``[71][5]`` —— gemini-3.5-flash-lite 默认 MINIMAL(4)，gemini-3.8-flash /
    carbon / argon 默认 MEDIUM(2)。无元数据时回退 MEDIUM(2)。
    """
    level: int = int(ThinkingLevel.MEDIUM)
    info = _cached_model_info_for(model)
    if info:
        raw_level = info.get("defaultThinkingLevel")
        if isinstance(raw_level, (int, float)) and not isinstance(raw_level, bool):
            with contextlib.suppress(ValueError):
                level = int(ThinkingLevel(int(raw_level)))
    return [1, None, None, level]


def model_unknown_flag_13(model: str) -> int | None:
    """读取模型元数据中的 generation_config[13] 开关（2026-11 逆向结论）。

    ListModels 槽位 [83] 与抓包 generation_config[13] 严格对应：
    gemini-3.8-flash / carbon / argon 的 [83]=1 且请求恒带 1，
    gemini-3.5-flash-lite 的 [83]=null 且请求恒为 null。
    """
    info = _cached_model_info_for(model)
    if not info:
        return None
    raw = info.get("unknownFlag13")
    if isinstance(raw, (int, float)) and not isinstance(raw, bool):
        return int(raw)
    return None


def model_unknown_flag_45(model: str) -> int | None:
    """读取模型元数据中的 generation_config[45] 开关（2026-11-14 逆向结论）。

    hybrid 多模型判别实验：ListModels 槽位 [85] 非空的模型
    （gemini-4 hydrogen/carbon/argon，1M 上下文标记）请求恒携
    generation_config[45]=1；3.8-flash（[83]=1 但 [85]=null）与
    3.5-flash-lite 均不带 —— 与 flag_13（[83]）正交。
    """
    info = _cached_model_info_for(model)
    if not info:
        return None
    raw = info.get("unknownFlag45")
    if isinstance(raw, (int, float)) and not isinstance(raw, bool):
        return int(raw)
    return None


def model_output_token_limit(model: str) -> int | None:
    """读取模型元数据输出上限（浏览器形态默认 max_tokens 的安全钳制用）。"""
    info = _cached_model_info_for(model)
    if not info:
        return None
    raw = info.get("outputTokenLimit")
    if isinstance(raw, (int, float)) and not isinstance(raw, bool):
        return int(raw)
    return None


# 浏览器恒定默认 maxOutputTokens（2026-11 全量 GenerateContent 抓包实测：
# 其余模型按输出上限钳制在 65536）。2026-11-15 起对齐策略调整：默认值取
# 「目录输出上限与 65536 的较小者」，不再复刻浏览器滑块的 32768 起始档
# ——反截断长输出场景下，低于目录上限的默认钳制会无谓压缩可用输出
# （hydrogen 目录上限 65536，此前被 gemini-4 家族 32768 覆盖压半）；
# 客户端显式传入的 maxOutputTokens 仍优先，超出目录上限仍被钳回。
_BROWSER_DEFAULT_MAX_TOKENS = 65536


def browser_default_max_tokens(model: str) -> int:
    """浏览器形态默认 max_tokens，按目录输出上限钳制（仅作用于默认值）。"""
    limit = model_output_token_limit(model)
    if isinstance(limit, int) and 0 < limit < _BROWSER_DEFAULT_MAX_TOKENS:
        return limit
    return _BROWSER_DEFAULT_MAX_TOKENS


_GENERATION_CONFIG_INDEX_BY_ATTR: dict[str, int] = {
    "stop_sequences": 1,
    "max_tokens": 3,
    "temperature": 4,
    "top_p": 5,
    "top_k": 6,
    "response_mime_type": 7,
    "response_schema": 8,
    "presence_penalty": 9,
    "frequency_penalty": 10,
    "response_logprobs": 11,
    "logprobs": 12,
    "unknown_flag_13": 13,
    "unknown_flag_45": 45,
    "image_output_mode": 14,
    "thinking_config": 16,
    "media_resolution": 17,
    "seed": 18,
}


def effective_generation_config_overrides(
    model_defaults: ModelDefaults,
) -> dict[str, object]:
    """应用清除语义后的有效生成参数（供归一化层读取，与 wire 构造共用语义）。

    ``clear_generation_config_indexes`` 指定的槽位对应属性被置 None，
    调用方过滤 None 后即为生效值；wire_codec.build_request 会在构造时
    对同一份 ModelDefaults 执行等价的槽位清除，两条路径语义一致。
    """
    overrides = model_defaults.generation_config_overrides()
    cleared = model_defaults.clear_generation_config_indexes
    if not cleared:
        return overrides
    for key in list(overrides):
        idx = _GENERATION_CONFIG_INDEX_BY_ATTR.get(key)
        if idx is not None and idx in cleared:
            overrides[key] = None
    return overrides


def locked_generation_config_overrides(
    model_defaults: ModelDefaults,
) -> dict[str, object]:
    """锁定槽位的强制下发值：客户端同槽参数一律被忽略。

    与 ``clear_generation_config_indexes``（清空）互补：``lock`` 只作用于
    档案里确实给出了值的槽位，因此「锁定 16 号槽」等价于「思考强度以档案
    为准，客户端传高/中都不生效」。同一槽位同时出现在 clear 与 lock 时以
    clear 为准——值本身已被清除，没有可强制的对象。

    返回值交给 wire_codec.build_request 在应用客户端参数之后再写入，
    保证锁定值不会被请求覆盖；目录吸附（snap_thinking_wire_to_model）仍在
    其后执行，避免把模型不支持的档位强推给上游换来 400。
    """
    locked = model_defaults.lock_generation_config_indexes
    if not locked:
        return {}
    cleared = set(model_defaults.clear_generation_config_indexes)
    forced: dict[str, object] = {}
    for attr, value in model_defaults.generation_config_overrides().items():
        idx = _GENERATION_CONFIG_INDEX_BY_ATTR.get(attr)
        if idx is None or idx not in locked or idx in cleared:
            continue
        forced[attr] = value
    return forced


# ─── 思考强度面板（按模型设置 / 锁定思考档位）───
# 面板数据 = 目录（model_discovery，定期自动拉取，新模型自动出现）×
# config.yaml 里各模型的显式设置。这里只负责 config.yaml 一侧的读写与
# 校验；目录一侧的拼装在 api/routes_config.py。

# 思考档位在 generation_config 中的槽位（与 wire_codec.build_request 的锁定
# 写入点同源），面板读写 lock_generation_config_indexes 时增删的就是它。
_THINKING_CONFIG_SLOT = _GENERATION_CONFIG_INDEX_BY_ATTR["thinking_config"]
# 面板写入时「未传 level 键 → 不改动」的哨兵（None 表示清除档位覆盖）。
_KEEP: object = object()


class ThinkingLevelConfigError(ValueError):
    """思考强度面板写入值不合法（模型不支持思考 / 档位不在目录内）。"""


def _thinking_level_from_wire(wire: object) -> ThinkingLevel | None:
    """从 thinking_config 的 wire 数组读取档位（level 在 index 3）。

    结构见 snap_thinking_wire_to_model：[mode, budget?, ..., level]；缺省、
    空段或仅预算模式（无 level）均视为「未指定档位」。
    """
    if not isinstance(wire, (list, tuple)) or len(wire) <= 3:
        return None
    raw = wire[3]
    if isinstance(raw, bool) or not isinstance(raw, int):
        return None
    with contextlib.suppress(ValueError):
        return ThinkingLevel(raw)
    return None


def _thinking_level_name(level: object) -> str | None:
    return level.name if isinstance(level, ThinkingLevel) else None


def _model_supported_thinking_levels(model: str) -> list[int] | None:
    """目录里该模型支持的思考档位（wire 码，升序）；无目录元数据 → None。"""
    info = _cached_model_info_for(model)
    if not info:
        return None
    raw_levels = info.get("thinkingLevels")
    if not isinstance(raw_levels, list):
        return None
    return sorted(
        int(x)
        for x in raw_levels
        if isinstance(x, (int, float)) and not isinstance(x, bool)
    )


def _assert_thinking_level_supported(model: str, level: ThinkingLevel) -> None:
    """面板写入前置校验：目录已知且不支持该档位时直接拒绝（HTTP 400）。

    锁定档位会跳过目录吸附原样下发，写错档位只会在请求时换来上游 400
    且难以定位；面板保存时即报错，比在运行期静默吸附或事后 400 更可控。
    目录无该模型元数据（新模型尚未拉取 / 自定义名）时放行，信任调用方。
    """
    supported = _model_supported_thinking_levels(model)
    if supported is None:
        return
    if not supported:
        raise ThinkingLevelConfigError(f"模型 {model} 不支持思考等级")
    if int(level) not in supported:
        names = ", ".join(ThinkingLevel(code).name for code in supported)
        raise ThinkingLevelConfigError(
            f"模型 {model} 不支持档位 {level.name}，可用档位: {names}"
        )


def get_model_thinking_level_overrides(
    config_path: str | os.PathLike[str] | None = None,
) -> dict[str, dict[str, object]]:
    """读取 config.yaml 中各模型显式写下的思考强度设置（未经档案合并）。

    返回 ``{规范化模型名: {"level": ThinkingLevel | None, "locked": bool | None}}``：

    - ``level``：模型级覆盖里 ``generation_config_defaults.thinking_config``
      的档位；未写 → None，表示沿用档案 / 模型默认。
    - ``locked``：模型级覆盖对思考槽位(16)的态度——True 显式锁定；False
      写了 lock 列表但不含 16（明确不锁）；None 未写（沿用档案）。

    只返回带思考相关配置的模型，目录外的历史条目也包含在内，供面板提示清理。
    """
    resolved_path = _resolve_config_path(config_path)
    overrides = _compiled_model_overrides(
        str(resolved_path), _cached_mtime(Path(resolved_path))
    )
    result: dict[str, dict[str, object]] = {}
    for name, defaults in overrides.items():
        has_level = "thinking_config" in defaults.generation_config_defaults
        has_lock = "lock_generation_config_indexes" in defaults.specified_fields
        if not has_level and not has_lock:
            continue
        result[name] = {
            "level": _thinking_level_from_wire(
                defaults.generation_config_defaults.get("thinking_config")
            ),
            "locked": (
                _THINKING_CONFIG_SLOT in defaults.lock_generation_config_indexes
                if has_lock
                else None
            ),
        }
    return result


def resolve_model_thinking_level(
    model: str, *, config_path: str | os.PathLike[str] | None = None
) -> dict[str, object]:
    """解析某模型思考强度的生效值（档案 + 模型级覆盖合并后）。

    ``level`` 为 None 表示未配置，请求时按目录 ``defaultThinkingLevel``
    的浏览器默认档下发（见 browser_default_thinking_wire）。
    """
    resolved = resolve_model_defaults(model, config_path=config_path)
    wire = resolved.generation_config_defaults.get("thinking_config")
    budget = (
        wire[1]
        if isinstance(wire, (list, tuple)) and len(wire) > 1 and wire[1] is not None
        else None
    )
    return {
        "level": _thinking_level_from_wire(wire),
        "budget": budget if isinstance(budget, int) else None,
        "locked": _THINKING_CONFIG_SLOT in resolved.lock_generation_config_indexes,
    }


def _existing_model_entry_key(raw_models: Mapping[object, object], key: str) -> str:
    """找出 config.yaml models 段里与目标模型等价的既有键（大小写 / models/ 前缀）。

    复用既有键而不是新建规范化键，避免同一模型出现两条大小写不同的条目
    （读取侧按规范化名索引，后写的会覆盖先写的，肉眼却看不出来）。
    """
    for existing in raw_models:
        if normalize_model_name(str(existing)) == key:
            return str(existing)
    return key


def _clean_model_entry(entry: dict[str, object]) -> dict[str, object]:
    """删掉空的 generation_config_defaults 外壳，条目本身为空时由调用方删除。"""
    gcd = entry.get("generation_config_defaults")
    if isinstance(gcd, dict) and not gcd:
        entry.pop("generation_config_defaults", None)
    return entry


def update_model_thinking_levels(
    entries: Sequence[Mapping[str, object]],
    config_path: str | os.PathLike[str] | None = None,
) -> dict[str, dict[str, object]]:
    """批量写入各模型的思考档位与锁定态度（思考强度面板的保存入口）。

    每条 entry：``{"model": 模型ID, "level": 档位名/枚举值或 None, "locked": bool}``，
    未出现的键不改动：

    - ``level`` 为具体档位 → 写入
      ``model_defaults.models.<model>.generation_config_defaults.thinking_config``
      （保留该模型覆盖里其余生成参数与已有的 budget/mode）；目录已知且不含
      该档位 → 抛 ThinkingLevelConfigError。
    - ``level`` 为 None → 删除该模型的 thinking_config 覆盖（回落到档案 /
      模型默认）。
    - ``locked`` → 对该模型覆盖的 ``lock_generation_config_indexes`` 显式增删
      16。解锁时写 ``[]`` 而不是删键：显式空列表才能覆盖档案上的锁定。
    - 改完后条目为空则整条删除，避免配置文件堆积空壳。

    写入在 config_file_write_lock 内完成并失效缓存；返回写入后的面板读取值。
    """
    normalized: list[tuple[str, str, object, bool | None]] = []
    for raw in entries:
        if not isinstance(raw, Mapping):
            raise ThinkingLevelConfigError(f"非法的模型条目: {raw!r}")
        model = str(raw.get("model") or "").strip()
        if not model:
            raise ThinkingLevelConfigError("缺少模型 ID")
        key = normalize_model_name(model)
        level: object = _KEEP
        if "level" in raw and raw["level"] is not None:
            try:
                level = _coerce_thinking_level(raw["level"])
            except ValueError as exc:
                raise ThinkingLevelConfigError(
                    f"模型 {model} 的思考档位不合法: {raw['level']!r}"
                ) from exc
            _assert_thinking_level_supported(model, level)
        elif "level" in raw:
            level = None
        locked_raw = raw.get("locked")
        locked = None if locked_raw is None else bool(locked_raw)
        normalized.append((model, key, level, locked))

    def _mutate(parsed: dict[str, object]) -> None:
        raw_md = parsed.get("model_defaults")
        if not isinstance(raw_md, dict):
            raw_md = {}
            parsed["model_defaults"] = raw_md
        raw_models = raw_md.get("models")
        if not isinstance(raw_models, dict):
            raw_models = {}
            raw_md["models"] = raw_models

        for _model, key, level, locked in normalized:
            entry_key = _existing_model_entry_key(raw_models, key)
            raw_entry = raw_models.get(entry_key)
            entry = dict(raw_entry) if isinstance(raw_entry, dict) else {}

            if level is _KEEP:
                pass
            elif level is None:
                gcd = entry.get("generation_config_defaults")
                if isinstance(gcd, dict):
                    gcd = dict(gcd)
                    gcd.pop("thinking_config", None)
                    if gcd:
                        entry["generation_config_defaults"] = gcd
                    else:
                        entry.pop("generation_config_defaults", None)
            else:
                gcd = entry.get("generation_config_defaults")
                gcd = dict(gcd) if isinstance(gcd, dict) else {}
                existing = gcd.get("thinking_config")
                thinking = dict(existing) if isinstance(existing, dict) else {}
                thinking["level"] = _thinking_level_name(level)
                gcd["thinking_config"] = thinking
                entry["generation_config_defaults"] = gcd

            if locked is not None:
                raw_locks = entry.get("lock_generation_config_indexes")
                locks = (
                    [
                        int(v)
                        for v in raw_locks
                        if isinstance(v, (int, float)) and not isinstance(v, bool)
                    ]
                    if isinstance(raw_locks, (list, tuple))
                    else []
                )
                if locked and _THINKING_CONFIG_SLOT not in locks:
                    locks.append(_THINKING_CONFIG_SLOT)
                if not locked:
                    locks = [v for v in locks if v != _THINKING_CONFIG_SLOT]
                entry["lock_generation_config_indexes"] = sorted(locks)

            _clean_model_entry(entry)
            if entry:
                raw_models[entry_key] = entry
            elif entry_key in raw_models:
                del raw_models[entry_key]

    update_config_yaml_document(_mutate, config_path)
    return get_model_thinking_level_overrides(config_path)


def _coerce_thinking_level(value: object) -> ThinkingLevel:
    """config.yaml thinking level 值的宽松解析（别名 + 档位吸附前置容错）。

    与 chat_service._REASONING_EFFORT_TO_LEVEL 语义一致：max/xhigh 等
    客户端词汇按档位吸附链路解析；无法识别的值抛 ValueError（400），
    不再漏出 KeyError（上游 DeconstructedCube 036e618/8a91908 同款）。
    """
    if isinstance(value, ThinkingLevel):
        return value
    if isinstance(value, int) and not isinstance(value, bool):
        return ThinkingLevel(value)
    label = str(value).strip().upper()
    # 目录最高档 2026-11-15 上移至 6（EXTRA_HIGH）：max/xhigh 同指 6 档，
    # 与 chat_service._REASONING_EFFORT_TO_LEVEL 对齐。
    aliases = {
        "MIN": ThinkingLevel.MINIMAL,
        "MINIMUM": ThinkingLevel.MINIMAL,
        "MAX": ThinkingLevel.EXTRA_HIGH,
        "MAXIMUM": ThinkingLevel.EXTRA_HIGH,
        "XHIGH": ThinkingLevel.EXTRA_HIGH,
        "EXTRA_HIGH": ThinkingLevel.EXTRA_HIGH,
    }
    if label in aliases:
        return aliases[label]
    if label.isdigit():
        return ThinkingLevel(int(label))
    if label in ThinkingLevel.__members__:
        return ThinkingLevel[label]
    raise ValueError(f"Unsupported thinking_level: {value!r}")


def _coerce_media_resolution(value: object) -> int:
    if isinstance(value, MediaResolution):
        return int(value)
    if isinstance(value, int):
        return value
    return int(MediaResolution[str(value).strip().upper()])


def _coerce_image_output_mode(value: object) -> AistudioImageOutputMode | list[int]:
    if isinstance(value, AistudioImageOutputMode):
        return value
    if isinstance(value, list):
        return value
    if isinstance(value, dict):
        output_type = ImageOutputType(
            int(value.get("output_type", ImageOutputType.IMAGE))
        )
        include_text = bool(value.get("include_text"))
        return AistudioImageOutputMode(
            output_type=output_type, include_text=include_text
        )
    label = str(value).strip().lower()
    if label == "text_and_image":
        return AistudioImageOutputMode.text_and_image()
    if label == "image_only":
        return AistudioImageOutputMode.image_only()
    raise ValueError(f"Unsupported image_output_mode: {value!r}")


def _coerce_generation_defaults(raw: dict[str, object] | None) -> dict[str, object]:
    raw = raw or {}
    coerced: dict[str, object] = {}
    for key, value in raw.items():
        if key == "thinking_config" and isinstance(value, dict):
            raw_level = value.get(
                "level", value.get("thinkingLevel", value.get("thinking_level"))
            )
            raw_budget = value.get(
                "budget", value.get("thinkingBudget", value.get("thinking_budget"))
            )
            raw_mode = value.get("mode")
            level = _coerce_thinking_level(raw_level) if raw_level is not None else None
            budget = (
                int(str(raw_budget))
                if raw_budget is not None and not isinstance(raw_budget, bool)
                else None
            )
            if level is not None or budget is not None or raw_mode is not None:
                mode = (
                    int(str(raw_mode))
                    if raw_mode is not None and not isinstance(raw_mode, bool)
                    else 1
                )
                coerced[key] = AistudioThinkingConfig(
                    level=level, mode=mode, budget=budget
                ).to_wire()
            else:
                coerced[key] = None
        elif key == "image_output_mode":
            coerced[key] = (
                _coerce_image_output_mode(value) if value is not None else None
            )
        elif key == "media_resolution":
            coerced[key] = (
                _coerce_media_resolution(value) if value is not None else None
            )
        else:
            coerced[key] = value
    return coerced


def _normalize_safety_category(name: object) -> str:
    return " ".join(
        str(name).strip().lower().replace("_", " ").replace("-", " ").split()
    )


def _coerce_safety_threshold(value: object) -> int:
    threshold = int(str(value))
    if threshold < 1 or threshold > 5:
        raise ValueError(f"Unsupported safety threshold: {value!r}")
    return threshold


def _coerce_safety_settings(raw: object) -> tuple[tuple[object, ...], ...] | None:
    if raw is None:
        return None
    if isinstance(raw, dict):
        normalized = {
            _normalize_safety_category(name): _coerce_safety_threshold(value)
            for name, value in raw.items()
        }
        supported = {name for name, _ in _SAFETY_CATEGORY_ORDER}
        unknown = [name for name in normalized if name not in supported]
        if unknown:
            raise ValueError(f"Unsupported safety categories: {', '.join(unknown)}")
        return tuple(
            (None, None, category, normalized[name])
            for name, category in _SAFETY_CATEGORY_ORDER
            if name in normalized
        )
    if isinstance(raw, (list, tuple)):
        settings = []
        for item in raw:
            if not isinstance(item, (list, tuple)) or len(item) < 4:
                raise ValueError(f"Unsupported safety setting entry: {item!r}")
            settings.append(
                (None, None, int(item[2]), _coerce_safety_threshold(item[3]))
            )
        return tuple(settings)
    raise ValueError(f"Unsupported safety_settings: {raw!r}")


def _defaults_from_mapping(raw: dict[str, object] | None) -> ModelDefaults:
    raw_dict = raw or {}
    raw_default_tools = raw_dict.get("default_tools")
    default_tools_list = (
        raw_default_tools if isinstance(raw_default_tools, (list, tuple)) else ()
    )
    raw_gen_defaults = raw_dict.get("generation_config_defaults")
    gen_defaults = raw_gen_defaults if isinstance(raw_gen_defaults, dict) else None
    raw_clear_indexes = raw_dict.get("clear_generation_config_indexes")
    clear_indexes_list = (
        raw_clear_indexes if isinstance(raw_clear_indexes, (list, tuple)) else ()
    )
    raw_lock_indexes = raw_dict.get("lock_generation_config_indexes")
    lock_indexes_list = (
        raw_lock_indexes if isinstance(raw_lock_indexes, (list, tuple)) else ()
    )
    return ModelDefaults(
        is_image_model=bool(raw_dict.get("is_image_model", False)),
        default_tools=tuple(str(x) for x in default_tools_list),
        generation_config_defaults=_coerce_generation_defaults(gen_defaults),
        clear_generation_config_indexes=tuple(int(str(v)) for v in clear_indexes_list),
        lock_generation_config_indexes=tuple(int(str(v)) for v in lock_indexes_list),
        safety_settings=_coerce_safety_settings(raw_dict.get("safety_settings")),
        disable_safety_settings=bool(raw_dict.get("disable_safety_settings", False)),
        drop_unsupported_params=bool(raw_dict.get("drop_unsupported_params", False)),
        specified_fields=frozenset(raw_dict.keys()),
    )


def _profile_from_mapping(raw: dict[str, object]) -> ModelProfile:
    raw_match = raw.get("match")
    match: dict[str, object] = raw_match if isinstance(raw_match, dict) else {}
    raw_exact = match.get("exact")
    exact_list = raw_exact if isinstance(raw_exact, (list, tuple)) else ()
    raw_prefixes = match.get("prefixes")
    prefixes_list = raw_prefixes if isinstance(raw_prefixes, (list, tuple)) else ()
    raw_contains = match.get("contains")
    contains_list = raw_contains if isinstance(raw_contains, (list, tuple)) else ()
    return ModelProfile(
        name=str(raw.get("name", "unnamed")),
        exact=tuple(_normalize_model_name(str(v)) for v in exact_list),
        prefixes=tuple(_normalize_model_name(str(v)) for v in prefixes_list),
        contains=tuple(str(v).strip().lower() for v in contains_list),
        defaults=_defaults_from_mapping(raw),
    )


# ─── 默认配置模板：defaults/config.yaml 单一真相源 ───
# 审查报告指出 _default_config 的 233 行内嵌 dict 与 defaults/config.yaml 已
# 实测漂移（两份数据不一致）。修复方向：以内嵌 dict（运行时实际生效）为真相
# 源，先把差异逐项修入 defaults/config.yaml（见 scripts/default_config_drift.md
# 漂移清单），然后切换为从模板文件加载——此后默认值只有一份，天然不再漂移。
# 兜底：模板文件读失败（打包缺文件/损坏等）时回退到内置最小默认块，保证
# 缺文件也能启动；仅 warning 一次，避免热路径刷屏。
_default_config_template: dict[str, object] | None = None
_default_config_template_lock = threading.Lock()
_default_config_warned = False
# 模板定位：与 config.py 的 _TEMPLATE_CONFIG_PATHS 第一项一致（项目根
# defaults/config.yaml）；多候选是打包形态（PyInstaller 等）的容错。
_TEMPLATE_CONFIG_CANDIDATES = (
    Path(__file__).resolve().parents[4] / "defaults" / "config.yaml",
    Path.cwd() / "defaults" / "config.yaml",
)


def _load_default_config_template() -> dict[str, object]:
    """读模板 defaults/config.yaml；任何失败回退内置最小默认块（warning 一次）。"""
    global _default_config_warned
    for candidate in _TEMPLATE_CONFIG_CANDIDATES:
        try:
            if not candidate.is_file():
                continue
            loaded = yaml.safe_load(candidate.read_text(encoding="utf-8")) or {}
        except (OSError, yaml.YAMLError) as exc:
            logger.warning("默认配置模板读取失败，回退内置默认: %s: %s", candidate, exc)
            _default_config_warned = True
            continue
        if isinstance(loaded, dict) and loaded:
            return loaded
    if not _default_config_warned:
        logger.warning(
            "默认配置模板 defaults/config.yaml 缺失或为空，回退内置最小默认块"
        )
        _default_config_warned = True
    return dict(_FALLBACK_DEFAULT_CONFIG)


def _read_default_config() -> dict[str, object]:
    """Return the shared default configuration for read-only use."""
    global _default_config_template
    template = _default_config_template
    if template is None:
        with _default_config_template_lock:
            template = _default_config_template
            if template is None:
                template = _load_default_config_template()
                _default_config_template = template
    return template


def _default_config() -> dict[str, object]:
    """Return independent defaults for callers that merge or modify them."""
    return copy.deepcopy(_read_default_config())


# 兜底最小默认块：仅覆盖运行时硬依赖的键（_load_yaml_config 的深合并、
# get_configured_rotator_settings 的 KeyError 防护等），不是完整模板复刻。
# 正常情况下永远走不到这里；走到了也只求「能启动、行为保守」。
_FALLBACK_DEFAULT_CONFIG: dict[str, object] = {
    "anti_truncation": {"enabled": False, "tool_name": "router_emit"},
    "logging": {"level": "INFO", "dump_requests": False},
    "model_defaults": {"drop_unsupported_params": False, "profiles": [], "models": {}},
    "rotator": {
        "max_retries": 5,
        "strategy": "sticky",
        "stickiness_bonus": 400.0,
        "stickiness_threshold": 0.8,
        "drip_penalty": 500.0,
        "tier_weights": {
            "Free": 0.0,
            "Plus": 0.5,
            "Pro": 1.0,
            "Ultra": 2.0,
            "Ultra_20X": 3.0,
        },
        "cooldowns": {
            "rate_limited_short": 60,
            "rate_limited_drip": 300,
            "rate_limited_drip_extended": 600,
        },
    },
    "paid_model_rules": {
        "ultra_required": {
            "contains": ["veo", "ultra", "antigravity", "carbon"],
            "required_tiers": ["Ultra", "Ultra_20X"],
        },
        "pro_required": {
            "contains": ["argon", "neon", "image", "imagen"],
            "required_tiers": ["Pro", "Ultra", "Ultra_20X"],
        },
    },
    "tier_quotas": {
        "Free": {
            "flash_models": {"match": {"contains": ["flash"]}, "daily_limit": 100},
            "pro_models": {"match": {"contains": ["pro"]}, "daily_limit": 10},
            "default_limit": 20,
        },
        "Plus": {
            "flash_models": {"match": {"contains": ["flash"]}, "daily_limit": 300},
            "pro_models": {"match": {"contains": ["pro"]}, "daily_limit": 30},
            "default_limit": 50,
        },
        "Pro": {
            "argon_models": {
                "match": {"contains": ["argon", "neon", "carbon"]},
                "daily_limit": 50,
            },
            "flash_models": {"match": {"contains": ["flash"]}, "daily_limit": 150},
            "pro_models": {"match": {"contains": ["pro"]}, "daily_limit": 50},
            "image_models": {
                "match": {"contains": ["image", "imagen"]},
                "daily_limit": 50,
            },
            "default_limit": 50,
        },
        "Ultra": {
            "argon_models": {
                "match": {"contains": ["argon", "neon", "carbon"]},
                "daily_limit": 250,
            },
            "flash_models": {"match": {"contains": ["flash"]}, "daily_limit": 1500},
            "pro_models": {"match": {"contains": ["pro"]}, "daily_limit": 250},
            "image_models": {
                "match": {"contains": ["image", "imagen"]},
                "daily_limit": 250,
            },
            "video_models": {"match": {"contains": ["veo"]}, "daily_limit": 50},
            "default_limit": 250,
        },
        "Ultra_20X": {
            "argon_models": {
                "match": {"contains": ["argon", "neon", "carbon"]},
                "daily_limit": 1000,
            },
            "flash_models": {"match": {"contains": ["flash"]}, "daily_limit": 5000},
            "pro_models": {"match": {"contains": ["pro"]}, "daily_limit": 1000},
            "image_models": {
                "match": {"contains": ["image", "imagen"]},
                "daily_limit": 1000,
            },
            "video_models": {"match": {"contains": ["veo"]}, "daily_limit": 200},
            "default_limit": 1000,
        },
        "overrides": {},
    },
    "account_presets": [],
}


_CONFIG_CACHE: dict[str, tuple[int, dict[str, object]]] = {}
_API_KEYS_CACHE: dict[str, tuple[int, frozenset[str], list[dict[str, str]]]] = {}


def _cached_mtime(path: Path) -> int:
    """Return the integer nanosecond timestamp used by all config caches."""
    try:
        return path.stat().st_mtime_ns
    except OSError:
        return 0


def _cache_fresh(cached_mtime: int | None, mtime: int) -> bool:
    """mtime 缓存命中判定：缓存记录的 mtime 与当前一致才视为新鲜。

    各处条目均为「首元素是 mtime」的 tuple（形状不一），调用方以
    ``cached[0] if cached is not None else None`` 取首元素传入，本函数只做
    纯比较；mtime 变化即失效的语义与收敛前完全一致。
    """
    return cached_mtime is not None and cached_mtime == mtime


def invalidate_config_cache() -> None:
    """Clear in-memory configuration and API keys cache."""
    _CONFIG_CACHE.clear()
    _API_KEYS_CACHE.clear()
    with _TIER_QUOTA_CACHE_LOCK:
        _TIER_QUOTA_CACHE.clear()
    _compiled_profiles.cache_clear()
    _compiled_model_overrides.cache_clear()
    _keepalive_cache.clear()
    _anti_truncation_cache.clear()
    _compat_cache.clear()


# 说明（P4 评估结论）：曾评估过对 mtime 探测做 1 秒粒度节流，但它会削弱
# “手工编辑 config.yaml 后立即生效”这一设计保证（mtime 变化即失效），
# 而 stat() 在现代系统上是亚微秒级操作，高频调用的真实开销在下游的
# 集合并集与重编码上（由 P5 的 _merge_key_sets 缓存解决），故不节流。


# resolve_tier_quota 的结果只依赖 (tier, model, 配置文件内容)。它被
# /api/stats（模型数 × 账号数 次）与账号打分（每候选账号 × 2 次）反复调用，
# 单次约 120µs，50 账号 × 10 模型时单次 /api/stats 就要 70ms+ 同步阻塞
# 事件循环。这里按 (路径, mtime, tier, model) 做记忆化：mtime 变化即失效，
# 与 _CONFIG_CACHE 的失效语义保持一致。
_TIER_QUOTA_CACHE: dict[tuple[str, int, str, str], int] = {}
_TIER_QUOTA_CACHE_MAX = 512
_TIER_QUOTA_CACHE_LOCK = threading.Lock()


_anti_truncation_cache: dict[str, tuple[int, dict[str, object]]] = {}
_compat_cache: dict[str, tuple[int, dict[str, object]]] = {}


# config.yaml 的写入方不止本模块：api/routes_system.py 的 PUT /config/yaml 与
# api-keys 增删改同样在做「读整份 YAML → 改内存 → 整文件覆盖」。两边若各持
# 一把锁，跨模块并发仍会互相覆盖。这里提供进程级共享写锁，双方共用同一把；
# 用 RLock 允许同线程重入，路由内嵌套调用配置写函数不会自锁。
_CONFIG_FILE_WRITE_LOCK = threading.RLock()


@contextlib.contextmanager
def config_file_write_lock() -> Iterator[None]:
    """跨模块共享的 config.yaml 读改写锁（进程级、可重入）。"""
    with _CONFIG_FILE_WRITE_LOCK:
        yield


def update_config_yaml_document(
    mutator: Callable[[dict[str, object]], None],
    config_path: str | os.PathLike[str] | None = None,
    *,
    private: bool = False,
) -> dict[str, object]:
    """持锁读-改-写 config.yaml（闭包式文档编辑），写后失效缓存。

    面板 API Key 增删改、全局代理等路由端点与模块内各 update_* 配置写
    函数同属「读整份 YAML → 改内存 → 整文件覆盖」的并发临界区：统一经
    此入口在 ``config_file_write_lock`` 内完成，杜绝各处样板复制锁语义
    （漏锁或双锁）。``mutator`` 就地修改已解析的顶层字典；``private``
    透传 ``atomic_write_text``（代理 URL 含凭据时 0600 落盘）。
    """
    resolved_path = _resolve_config_path(config_path)
    with config_file_write_lock():
        content = (
            resolved_path.read_text(encoding="utf-8") if resolved_path.exists() else ""
        )
        parsed = yaml.safe_load(content) or {}
        if not isinstance(parsed, dict):
            parsed = {}

        mutator(parsed)

        atomic_write_text(
            resolved_path,
            yaml.dump(parsed, allow_unicode=True, sort_keys=False),
            private=private,
        )
    invalidate_config_cache()
    return parsed


# 出站保活面板设置（config.yaml network.keepalive_*；读写均含 mtime 缓存 /
# 写锁语义，与 compat / anti_truncation 同款骨架）。
_keepalive_cache: dict[str, tuple[int, dict[str, object]]] = {}
_KEEPALIVE_MIN_INTERVAL = 5  # 与 outbound_keepalive._MIN_INTERVAL_SECONDS 一致


class KeepaliveConfigChanged(ValueError):
    """The persisted keepalive fields no longer match the panel's receipt."""


def _keepalive_revision(network: object) -> str:
    # Only the three stored fields, before defaults, clamping or env/runtime
    # overrides. If network is not a mapping, a Save would replace it in full.
    if isinstance(network, dict):
        keys = ("keepalive_url", "keepalive_interval", "keepalive_allow_private")
        network = {k: network[k] for k in keys if k in network}
    elif network is None:
        network = {}
    return hashlib.sha256(yaml.safe_dump(network).encode()).hexdigest()


def get_keepalive_settings(
    config_path: str | os.PathLike[str] | None = None,
    *,
    include_revision: bool = False,
) -> dict[str, object]:
    """读取 YAML 三项表单值；可附上同一文件快照的保活字段版本。"""
    resolved_path = _resolve_config_path(config_path)
    path_key = str(resolved_path.absolute())
    mtime = _cached_mtime(resolved_path)
    cached = _keepalive_cache.get(path_key)
    if cached is not None and _cache_fresh(cached[0], mtime):
        result = dict(cached[1])
    else:
        try:
            loaded = yaml.safe_load(resolved_path.read_text(encoding="utf-8"))
            config = loaded if isinstance(loaded, dict) else {}
        except (FileNotFoundError, NotADirectoryError):
            config = {"network": None}
        raw = config.get("network")
        # A missing section in an existing file uses the template defaults
        # for display only. Do not mistake them for persisted values.
        network = raw if "network" in config else _read_default_config().get("network")
        result = _keepalive_form_values(network)
        result["yaml_revision"] = _keepalive_revision(raw)
        _keepalive_cache[path_key] = (mtime, dict(result))
    if not include_revision:
        result.pop("yaml_revision")
    return result


def _keepalive_form_values(raw_network: object) -> dict[str, object]:
    result: dict[str, object] = {"url": "", "interval": 60, "allow_private": False}
    if isinstance(raw_network, dict):
        raw_url = raw_network.get("keepalive_url")
        if isinstance(raw_url, str):
            result["url"] = raw_url.strip()
        raw_interval = raw_network.get("keepalive_interval")
        if isinstance(raw_interval, int) and not isinstance(raw_interval, bool):
            result["interval"] = max(_KEEPALIVE_MIN_INTERVAL, raw_interval)
        raw_allow = raw_network.get("keepalive_allow_private")
        if isinstance(raw_allow, bool):
            result["allow_private"] = raw_allow
    return result


def update_keepalive_settings(
    url: str,
    interval: int,
    allow_private: bool,
    config_path: str | os.PathLike[str] | None = None,
    *,
    base_revision: str | None = None,
) -> dict[str, object]:
    """更新 network.keepalive_* 三键并持久化（读改写统一走文档编辑器）。

    interval 域外时夹到 [5, 86400]（面板滑杆语义）；url 不合法由路由层
    先行校验（此处只做形状清洗）。
    """
    cleaned_url = url.strip()
    clamped_interval = min(86400, max(_KEEPALIVE_MIN_INTERVAL, int(interval)))
    allow_private = bool(allow_private)

    fields = {
        "keepalive_url": cleaned_url,
        "keepalive_interval": clamped_interval,
        "keepalive_allow_private": allow_private,
    }

    def mutate(parsed: dict[str, object]) -> None:
        network = parsed.get("network")
        if base_revision is not None and _keepalive_revision(network) != base_revision:
            raise KeepaliveConfigChanged
        parsed["network"] = {**(network if isinstance(network, dict) else {}), **fields}

    update_config_yaml_document(mutate, config_path)
    result: dict[str, object] = {
        "url": cleaned_url,
        "interval": clamped_interval,
        "allow_private": allow_private,
    }
    if base_revision is not None:
        # Receipt for this write, not a later edit during the async restart.
        result["yaml_revision"] = _keepalive_revision(fields)
    return result


def get_compat_settings(
    config_path: str | os.PathLike[str] | None = None,
) -> dict[str, object]:
    """获取 config.yaml 中 OpenAI / Claude 协议兼容层设置 (compat)。

    返回固定形状::

        {
            "openai_default_model": "gemini-3.7-flash",
            "openai_model_mapping": {"gpt-4o": "gemini-3.7-flash", ...},
            "claude_default_model": "gemini-3.7-flash",
            "claude_model_mapping": {"claude-sonnet-*": "gemini-4-argon", ...},
        }

    - 默认模型缺省时回退到 ``DEFAULT_TEXT_MODEL``（支持
      ``AISTUDIO_DEFAULT_TEXT_MODEL`` 环境变量）。
    - ``model_mapping`` 支持精确匹配与最长前缀匹配两种命中方式。
    - 基于 mtime 缓存，config.yaml 热重载后自动生效。
    """
    resolved_path = _resolve_config_path(config_path)
    settings: dict[str, object] = {
        "openai_default_model": DEFAULT_TEXT_MODEL,
        "openai_model_mapping": {},
        "claude_default_model": DEFAULT_TEXT_MODEL,
        "claude_model_mapping": {},
    }
    if not resolved_path.exists():
        return settings

    path_key = str(resolved_path.absolute())
    mtime = _cached_mtime(resolved_path)
    cached = _compat_cache.get(path_key)
    if cached is not None and _cache_fresh(cached[0], mtime):
        return dict(cached[1])

    config = _load_yaml_config(resolved_path)
    raw_compat = config.get("compat")
    if isinstance(raw_compat, dict):
        for channel in ("openai", "claude"):
            raw_channel = raw_compat.get(channel)
            if not isinstance(raw_channel, dict):
                continue
            default_model = raw_channel.get("default_model")
            if isinstance(default_model, str) and default_model.strip():
                settings[f"{channel}_default_model"] = default_model.strip()
            raw_mapping = raw_channel.get("model_mapping")
            if isinstance(raw_mapping, dict):
                # 通配符键 "claude-sonnet-*" 清洗为 "claude-sonnet"（去尾
                # "*" 及悬挂 "-"）：compat 侧按 key+"-" 前缀匹配，保留尾
                # 横线会得到 "claude-sonnet--" 双横线永不命中
                settings[f"{channel}_model_mapping"] = {
                    str(k).strip().rstrip("*").rstrip("-"): str(v).strip()
                    for k, v in raw_mapping.items()
                    if isinstance(k, str)
                    and k.strip()
                    and isinstance(v, str)
                    and v.strip()
                }
    _compat_cache[path_key] = (mtime, dict(settings))
    return dict(settings)


def get_anti_truncation_settings(
    config_path: str | os.PathLike[str] | None = None,
) -> dict[str, object]:
    """获取 config.yaml 中配置的抗截断传输 (anti_truncation) 设置。

    支持环境变量 ``AISTUDIO_ANTI_TRUNCATION`` 强制覆盖 enabled 开关
    (``1/true/on`` 开启，``0/false/off`` 关闭)，便于容器化部署场景。
    """
    resolved_path = _resolve_config_path(config_path)
    settings = _anti_truncation_defaults()
    if resolved_path.exists():
        path_key = str(resolved_path.absolute())
        mtime = _cached_mtime(resolved_path)
        cached = _anti_truncation_cache.get(path_key)
        if cached is not None and _cache_fresh(cached[0], mtime):
            settings = dict(cached[1])
        else:
            config = _load_yaml_config(resolved_path)
            raw_at = config.get("anti_truncation")
            if isinstance(raw_at, dict):
                settings.update(raw_at)
            _anti_truncation_cache[path_key] = (mtime, dict(settings))

    return _effective_anti_truncation_settings(settings)


def _anti_truncation_defaults() -> dict[str, object]:
    return {
        "enabled": False,
        "tool_name": "router_emit",
        "model_variants": {"enabled": False, "models": []},
    }


def _effective_anti_truncation_settings(
    settings: dict[str, object],
) -> dict[str, object]:
    env_value = os.getenv("AISTUDIO_ANTI_TRUNCATION")
    if env_value is not None and env_value.strip():
        settings["enabled"] = env_value.strip().lower() in (
            "1",
            "true",
            "yes",
            "on",
            "y",
            "t",
        )
    # 规范化 model_variants 结构，保证下游读取到固定形状。
    raw_variants = settings.get("model_variants")
    if not isinstance(raw_variants, dict):
        raw_variants = {}
    raw_models = raw_variants.get("models")
    models = (
        [str(m).strip() for m in raw_models if str(m).strip()]
        if isinstance(raw_models, list)
        else []
    )
    settings["model_variants"] = {
        "enabled": bool(raw_variants.get("enabled", False)),
        "models": models,
    }
    return settings


class AntiTruncationConfigChanged(ValueError):
    """The stored transport fields no longer match the panel's receipt."""


_MISSING_TRANSPORT_DOCUMENT = object()


def _read_anti_truncation_document(path: Path) -> object:
    try:
        text = path.read_text(encoding="utf-8")
    except FileNotFoundError:
        return _MISSING_TRANSPORT_DOCUMENT
    try:
        parsed = yaml.safe_load(text)
    except (
        yaml.YAMLError,
        ValueError,
        KeyError,
        TypeError,
        IndexError,
        AttributeError,
        OverflowError,
    ) as exc:
        raise ValueError("无法读取传输配置，请检查 config.yaml 原文") from exc
    return {} if parsed is None else parsed


def _anti_truncation_source(document: object) -> tuple[str | None, object]:
    if document is _MISSING_TRANSPORT_DOCUMENT:
        return "missing", {}
    if isinstance(document, dict):
        if "anti_truncation" in document:
            return "yaml", document["anti_truncation"]
        # The runtime merges this section at the top level, not field by field.
        return "template", _read_default_config().get("anti_truncation", {})
    return None, _read_default_config().get("anti_truncation")


def _anti_truncation_revision(source: str | None, section: object) -> str | None:
    # Scoped to this endpoint's fields, before normalization or environment
    # overrides. Binding their source prevents an explicit block taking over
    # a receipt for inherited values, or a stale write after file deletion.
    if source is None or not isinstance(section, dict):
        return None
    variants = section.get("model_variants", {})
    if not isinstance(variants, dict):
        return None
    fields = [
        {k: section[k] for k in ("enabled", "tool_name") if k in section},
        {k: variants[k] for k in ("enabled", "models") if k in variants},
    ]
    text = f"{source}\0{yaml.safe_dump(fields)}"
    return hashlib.sha256(text.encode()).hexdigest()


def _anti_truncation_panel_settings(
    section: object, revision: str | None
) -> dict[str, object]:
    values = _anti_truncation_defaults()
    if isinstance(section, dict):
        values.update(section)
    values = _effective_anti_truncation_settings(values)
    values["yaml_revision"] = revision
    return values


def get_anti_truncation_panel_settings() -> dict[str, object]:
    # The receipt and displayed fields must come from the same raw YAML read.
    # Do not use the mtime/default-merged runtime cache for a writable receipt.
    with config_file_write_lock():
        document = _read_anti_truncation_document(_resolve_config_path(None))
    source, section = _anti_truncation_source(document)
    return _anti_truncation_panel_settings(
        section, _anti_truncation_revision(source, section)
    )


def update_anti_truncation_settings(
    *,
    enabled: bool | None = None,
    tool_name: str | None = None,
    variants_enabled: bool | None = None,
    models: list[str] | None = None,
    base_revision: str | None = None,
    config_path: str | os.PathLike[str] | None = None,
) -> dict[str, object]:
    """更新 config.yaml 中的 anti_truncation 设置并刷新缓存。

    面板"抗截断传输"卡片持久化入口：全局开关、合成工具名、模型变体
    开关与选中模型列表。仅写入显式传入的字段，其余保持原值。
    """
    with config_file_write_lock():
        # A stale versioned PUT must not seed a file that has since been deleted.
        resolved_path = (
            config_file_path(config_path)
            if base_revision is not None
            else _resolve_config_path(config_path)
        )
        try:
            document = _read_anti_truncation_document(resolved_path)
        except ValueError as exc:
            if base_revision is not None:
                raise AntiTruncationConfigChanged from exc
            raise
        parsed = document if isinstance(document, dict) else {}
        source, raw_at = (
            _anti_truncation_source(document)
            if base_revision is not None
            else (None, parsed.get("anti_truncation"))
        )
        if (
            base_revision is not None
            and _anti_truncation_revision(source, raw_at) != base_revision
        ):
            raise AntiTruncationConfigChanged
        if (
            base_revision is not None
            and enabled is None
            and variants_enabled is None
            and models is None
            and not (tool_name or "").strip()
        ):
            return _anti_truncation_panel_settings(raw_at, base_revision)

        # Creating an explicit section shadows the template wholesale. Start
        # with the inherited raw block when it is in effect, NOT the form
        # values (which may include an environment-only global switch).
        if base_revision is not None and source == "template":
            section = copy.deepcopy(raw_at)
            at_dict = section if isinstance(section, dict) else {}
        else:
            at_dict = dict(raw_at) if isinstance(raw_at, dict) else {}
        if enabled is not None:
            at_dict["enabled"] = bool(enabled)
        if tool_name is not None and tool_name.strip():
            at_dict["tool_name"] = tool_name.strip()
        if variants_enabled is not None or models is not None:
            raw_variants = at_dict.get("model_variants")
            variants_dict = dict(raw_variants) if isinstance(raw_variants, dict) else {}
            if variants_enabled is not None:
                variants_dict["enabled"] = bool(variants_enabled)
            if models is not None:
                variants_dict["models"] = [
                    str(m).strip() for m in models if str(m).strip()
                ]
            at_dict["model_variants"] = variants_dict

        revision = None
        if base_revision is not None:
            if _anti_truncation_revision(source, at_dict) == base_revision:
                return _anti_truncation_panel_settings(raw_at, base_revision)
            revision = _anti_truncation_revision("yaml", at_dict)
        parsed["anti_truncation"] = at_dict
        atomic_write_text(
            resolved_path, yaml.dump(parsed, allow_unicode=True, sort_keys=False)
        )
        invalidate_config_cache()
        if base_revision is not None:
            return _anti_truncation_panel_settings(at_dict, revision)
    return get_anti_truncation_settings(config_path)


def _load_yaml_config(config_path: Path) -> dict[str, object]:
    """Read a configuration snapshot. Callers treat it as read-only."""
    try:
        mtime = config_path.stat().st_mtime_ns
    except (FileNotFoundError, NotADirectoryError):
        return _read_default_config()

    # 缓存键用 absolute() 而非 resolve()：Windows 上 resolve() 会逐段做
    # 符号链接/大小写归一化（实测 96~141µs/次，比 absolute() 慢 300 倍以上），
    # 而这条路径每处理一个配置项都要走一次（resolve_model_defaults、
    # get_configured_api_keys 等），是本项目的头号热点。
    path_key = str(config_path.absolute())
    cached = _CONFIG_CACHE.get(path_key)
    if cached is not None and _cache_fresh(cached[0], mtime):
        return cached[1]

    try:
        content = config_path.read_text(encoding="utf-8")
    except (FileNotFoundError, NotADirectoryError):
        return _read_default_config()
    loaded = yaml.safe_load(content) or {}
    if not isinstance(loaded, dict):
        loaded = {}
    merged: dict[str, object] = _default_config()
    base_rotator = merged.get("rotator")
    base_model_defaults = merged.get("model_defaults")
    merged.update(loaded)
    # rotator 部分块深合并：用户只写 rotator.max_retries 时不该把整个
    # 默认块（cooldowns/tier_weights）吞掉——那会让 record_rate_limited
    # 直接 KeyError（429 变 500）、选路抛 RuntimeError
    raw_loaded_rotator = loaded.get("rotator")
    if isinstance(raw_loaded_rotator, dict) and isinstance(base_rotator, dict):
        merged_rotator = {**base_rotator, **raw_loaded_rotator}
        for sub_key in ("cooldowns", "tier_weights"):
            base_sub = base_rotator.get(sub_key)
            loaded_sub = raw_loaded_rotator.get(sub_key)
            if isinstance(base_sub, dict) and isinstance(loaded_sub, dict):
                merged_rotator[sub_key] = {**base_sub, **loaded_sub}
        merged["rotator"] = merged_rotator
    raw_loaded_defaults = loaded.get("model_defaults")
    if isinstance(raw_loaded_defaults, dict) and isinstance(base_model_defaults, dict):
        merged["model_defaults"] = {**base_model_defaults, **raw_loaded_defaults}
    _CONFIG_CACHE[path_key] = (mtime, merged)
    return merged


@lru_cache(maxsize=8)
def _compiled_profiles(config_path: str, _mtime: int) -> tuple[ModelProfile, ...]:
    """编译模型 profiles。

    缓存键必须含 mtime（2.4）：旧实现仅按路径缓存，手工编辑 config.yaml
    （mtime 缓存明确支持的用法）后 profiles 永远卡在旧值直到进程重启；
    而 resolve_model_defaults 内全局配置来自带 mtime 的 _CONFIG_CACHE
    却是新鲜的，两层缓存键不一致导致同一请求里新旧行为互相矛盾。
    （形参名加下划线：仅作缓存键使用，函数体内不读取。）
    """
    config = _load_yaml_config(Path(config_path))
    raw_md = config.get("model_defaults")
    model_defaults = raw_md if isinstance(raw_md, dict) else {}
    raw_profiles = model_defaults.get("profiles")
    profiles_list = raw_profiles if isinstance(raw_profiles, list) else []
    return tuple(
        _profile_from_mapping(item) for item in profiles_list if isinstance(item, dict)
    )


@lru_cache(maxsize=8)
def _compiled_model_overrides(
    config_path: str, _mtime: int
) -> dict[str, ModelDefaults]:
    """编译模型级覆盖（缓存键含 mtime，理由同 _compiled_profiles）。"""
    config = _load_yaml_config(Path(config_path))
    raw_md = config.get("model_defaults")
    model_defaults = raw_md if isinstance(raw_md, dict) else {}
    raw_models = model_defaults.get("models")
    models_dict = raw_models if isinstance(raw_models, dict) else {}
    overrides: dict[str, ModelDefaults] = {}
    for model_name, raw_defaults in models_dict.items():
        overrides[_normalize_model_name(str(model_name))] = _defaults_from_mapping(
            raw_defaults if isinstance(raw_defaults, dict) else {}
        )
    return overrides


def resolve_model_defaults(
    model: str, *, config_path: str | os.PathLike[str] | None = None
) -> ModelDefaults:
    normalized = _normalize_model_name(model)
    resolved_path = str(_resolve_config_path(config_path))
    config = _load_yaml_config(Path(resolved_path))
    raw_md = config.get("model_defaults")
    global_drop = False
    if isinstance(raw_md, dict) and "drop_unsupported_params" in raw_md:
        global_drop = bool(raw_md["drop_unsupported_params"])
    elif "drop_unsupported_params" in config:
        global_drop = bool(config["drop_unsupported_params"])

    # Match profiles/overrides against both the plain name and its canonical
    # alias target (e.g. "nano-banana" must inherit the image-model profile of
    # "gemini-3.1-flash-lite-image"). Keep the plain name first so any
    # model-specific override still wins over the canonical-derived one.
    canonical = canonicalize_model_alias(model)
    candidates = (normalized,) if canonical == normalized else (normalized, canonical)
    config_mtime = _cached_mtime(Path(resolved_path))
    profiles = _compiled_profiles(resolved_path, config_mtime)
    resolved = ModelDefaults(drop_unsupported_params=global_drop)
    for profile in profiles:
        if any(profile.matches(c) for c in candidates):
            resolved = resolved.merged(profile.defaults)
    overrides = _compiled_model_overrides(resolved_path, config_mtime)
    override = next((overrides.get(c) for c in candidates if c in overrides), None)
    if override is not None:
        resolved = resolved.overridden(override)

    if resolved.is_image_model:
        allowed = {"google_search", "image_search", "google_search_and_image_search"}
        filtered = tuple(t for t in resolved.default_tools if t in allowed)
        if filtered != resolved.default_tools:
            from dataclasses import replace

            resolved = replace(resolved, default_tools=filtered)

    return resolved


def get_configured_api_key_items(
    config_path: str | os.PathLike[str] | None = None,
) -> list[dict[str, str]]:
    """获取 config.yaml 中配置的结构化 API Key 列表（含备注名与创建时间）。"""
    resolved_path = _resolve_config_path(config_path)
    path_key = str(resolved_path.absolute())
    mtime = _cached_mtime(resolved_path)

    cached = _API_KEYS_CACHE.get(path_key)
    if cached is not None and _cache_fresh(cached[0], mtime):
        return list(cached[2])

    config = _load_yaml_config(resolved_path)
    raw_keys = config.get("api_keys")
    items: list[dict[str, str]] = []
    if isinstance(raw_keys, list):
        for k in raw_keys:
            if isinstance(k, dict):
                key_val = str(k.get("key") or "").strip()
                name_val = str(k.get("name") or "API Key").strip()
                created_val = str(k.get("created_at") or "").strip()
                if key_val:
                    items.append(
                        {"key": key_val, "name": name_val, "created_at": created_val}
                    )
            elif isinstance(k, str) and k.strip():
                items.append({"key": k.strip(), "name": "API Key", "created_at": ""})
    elif isinstance(raw_keys, str):
        for line in raw_keys.splitlines():
            for part in line.split(","):
                s = part.strip()
                if s:
                    items.append({"key": s, "name": "API Key", "created_at": ""})

    keys_set = frozenset(item["key"] for item in items if item.get("key"))
    _API_KEYS_CACHE[path_key] = (mtime, keys_set, items)
    return items


def get_configured_api_keys(
    config_path: str | os.PathLike[str] | None = None,
) -> frozenset[str]:
    """获取 config.yaml 中配置的所有有效 API Key 集合。"""
    resolved_path = _resolve_config_path(config_path)
    path_key = str(resolved_path.absolute())
    mtime = _cached_mtime(resolved_path)

    cached = _API_KEYS_CACHE.get(path_key)
    if cached is not None and _cache_fresh(cached[0], mtime):
        return cached[1]

    items = get_configured_api_key_items(config_path)
    return frozenset(item["key"] for item in items if item.get("key"))


# 上游成功快照保留条数：与 infrastructure/utils/upstream_dump.py 的
# 默认值保持一致（那边是运行时权威，这里仅负责 config.yaml 读写钳位）。
_SNAPSHOT_KEEP_DEFAULT = 10
_SNAPSHOT_KEEP_MAX = 1000


def _coerce_snapshot_keep(value: object) -> int:
    """把任意输入安全钳位到 [0, 1000] 的保留条数（非法回退默认 10）。"""
    if isinstance(value, bool):
        return _SNAPSHOT_KEEP_DEFAULT
    if isinstance(value, int):
        return min(max(value, 0), _SNAPSHOT_KEEP_MAX)
    if isinstance(value, str) and value.strip().isdigit():
        return min(max(int(value.strip()), 0), _SNAPSHOT_KEEP_MAX)
    return _SNAPSHOT_KEEP_DEFAULT


def get_configured_logging_settings(
    config_path: str | os.PathLike[str] | None = None,
) -> dict[str, object]:
    """获取 config.yaml 中配置的 logging 设置。"""
    resolved_path = _resolve_config_path(config_path)
    config = _load_yaml_config(resolved_path)
    raw_logging = config.get("logging")
    if isinstance(raw_logging, dict):
        return {
            "level": str(raw_logging.get("level") or "INFO").strip().upper(),
            "dump_requests": bool(raw_logging.get("dump_requests", False)),
            "dump_to_file": bool(raw_logging.get("dump_to_file", False)),
            "dump_dir": str(raw_logging.get("dump_dir") or "").strip(),
            "upstream_snapshot_keep": _coerce_snapshot_keep(
                raw_logging.get("upstream_snapshot_keep")
            ),
        }
    return {
        "level": "INFO",
        "dump_requests": False,
        "dump_to_file": False,
        "dump_dir": "",
        "upstream_snapshot_keep": _SNAPSHOT_KEEP_DEFAULT,
    }


def update_configured_logging_settings(
    level: str | None = None,
    dump_requests: bool | None = None,
    dump_to_file: bool | None = None,
    dump_dir: str | None = None,
    upstream_snapshot_keep: int | None = None,
    config_path: str | os.PathLike[str] | None = None,
) -> dict[str, object]:
    """更新 config.yaml 中的 logging 设置并刷新缓存。"""
    resolved_path = _resolve_config_path(config_path)
    with config_file_write_lock():
        content = (
            resolved_path.read_text(encoding="utf-8") if resolved_path.exists() else ""
        )
        parsed = yaml.safe_load(content) or {}
        if not isinstance(parsed, dict):
            parsed = {}

        raw_logging = parsed.get("logging")
        logging_dict = dict(raw_logging) if isinstance(raw_logging, dict) else {}
        if level is not None:
            logging_dict["level"] = level.strip().upper()
        if dump_requests is not None:
            logging_dict["dump_requests"] = dump_requests
        if dump_to_file is not None:
            logging_dict["dump_to_file"] = dump_to_file
        if dump_dir is not None:
            logging_dict["dump_dir"] = dump_dir
        if upstream_snapshot_keep is not None:
            logging_dict["upstream_snapshot_keep"] = _coerce_snapshot_keep(
                upstream_snapshot_keep
            )

        parsed["logging"] = logging_dict
        atomic_write_text(
            resolved_path, yaml.dump(parsed, allow_unicode=True, sort_keys=False)
        )
    invalidate_config_cache()
    return logging_dict


# ─── 订阅层级每日软额度 (Tier Quotas) 与预设方案 (Presets) ───
def _configured_dict_section(
    config_path: str | os.PathLike[str] | None, section: str
) -> dict[str, object]:
    config = _load_yaml_config(_resolve_config_path(config_path))
    value = config.get(section)
    if isinstance(value, dict) and config is not _default_config_template:
        return value
    fallback = _read_default_config().get(section)
    return copy.deepcopy(fallback) if isinstance(fallback, dict) else {}


def get_configured_tier_quotas(
    config_path: str | os.PathLike[str] | None = None,
) -> dict[str, object]:
    """获取 config.yaml 中配置的订阅层级软额度规则，若缺失则安全回退至系统默认配置。"""
    return _configured_dict_section(config_path, "tier_quotas")


def resolve_tier_quota(
    tier: str | None,
    model: str | None,
    config_path: str | os.PathLike[str] | None = None,
) -> int:
    """计算指定账号层级在目标模型上的每日软额度限制（仅用于轮询打分权重，超额绝不禁用账号）。"""
    normalized_model = _normalize_model_name(model) if model else ""
    resolved_path = _resolve_config_path(config_path)
    mtime = _cached_mtime(resolved_path)
    cache_key = (
        str(resolved_path.absolute()),
        mtime,
        (tier or "").strip().lower(),
        normalized_model,
    )
    with _TIER_QUOTA_CACHE_LOCK:
        cached_quota = _TIER_QUOTA_CACHE.pop(cache_key, None)
        if cached_quota is not None:
            _TIER_QUOTA_CACHE[cache_key] = cached_quota
            return cached_quota

    quota = _resolve_tier_quota_uncached(tier, normalized_model, resolved_path)
    with _TIER_QUOTA_CACHE_LOCK:
        if len(_TIER_QUOTA_CACHE) >= _TIER_QUOTA_CACHE_MAX:
            # 清掉最旧的一半，保留近期热点。
            for _ in range(_TIER_QUOTA_CACHE_MAX // 2):
                del _TIER_QUOTA_CACHE[next(iter(_TIER_QUOTA_CACHE))]
        _TIER_QUOTA_CACHE[cache_key] = quota
    return quota


def _resolve_tier_quota_uncached(
    tier: str | None,
    normalized_model: str,
    resolved_path: Path,
) -> int:
    """resolve_tier_quota 的实际计算（已归一化模型名与配置文件路径）。"""
    quotas = get_configured_tier_quotas(resolved_path)
    # 1. 精确模型覆盖 overrides (优先级最高)
    raw_overrides = quotas.get("overrides")
    if isinstance(raw_overrides, dict):
        for m_key, val in raw_overrides.items():
            if _normalize_model_name(str(m_key)) == normalized_model:
                try:
                    return int(str(val))
                except (ValueError, TypeError):
                    pass

    # 2. 匹配对应层级规则
    clean_tier = (tier or "Free").strip()
    if clean_tier not in quotas:
        matched_key = None
        for k in quotas:
            if k.lower() == clean_tier.lower():
                matched_key = k
                break
        if matched_key:
            clean_tier = matched_key
        elif "Free" in quotas:
            clean_tier = "Free"
        else:
            clean_tier = next(iter(quotas), "Free")

    tier_rules = quotas.get(clean_tier)
    if not isinstance(tier_rules, dict):
        return 20

    default_limit = _safe_int(tier_rules.get("default_limit", 20), 20)
    if not normalized_model:
        return default_limit

    for rule_key, rule_data in tier_rules.items():
        if rule_key == "default_limit" or not isinstance(rule_data, dict):
            continue
        raw_match = rule_data.get("match")
        if isinstance(raw_match, dict):
            contains = [
                str(c).lower()
                for c in (raw_match.get("contains") or [])
                if isinstance(c, str)
            ]
            prefixes = [
                str(p).lower()
                for p in (raw_match.get("prefixes") or [])
                if isinstance(p, str)
            ]
            exact = [
                _normalize_model_name(str(e))
                for e in (raw_match.get("exact") or [])
                if isinstance(e, str)
            ]
            if (
                (exact and normalized_model in exact)
                or any(normalized_model.startswith(p) for p in prefixes)
                or any(c in normalized_model for c in contains)
            ):
                return _safe_int(
                    rule_data.get("daily_limit", default_limit), default_limit
                )

    return default_limit


def get_configured_presets(
    config_path: str | os.PathLike[str] | None = None,
) -> list[dict[str, object]]:
    """获取 config.yaml 中配置的预设方案列表。"""
    resolved_path = _resolve_config_path(config_path)
    config = _load_yaml_config(resolved_path)
    raw_presets = config.get("account_presets")
    if isinstance(raw_presets, list) and config is not _default_config_template:
        return [p for p in raw_presets if isinstance(p, dict)]
    def_presets = copy.deepcopy(_read_default_config().get("account_presets"))
    if isinstance(def_presets, list):
        return [p for p in def_presets if isinstance(p, dict)]
    return []


def get_configured_rotator_settings(
    config_path: str | os.PathLike[str] | None = None,
) -> dict[str, object]:
    """获取 config.yaml 中配置的 rotator 调度策略、打分权重与冷却时间，若缺失安全回退至系统默认配置。"""
    return _configured_dict_section(config_path, "rotator")


def get_configured_paid_model_rules(
    config_path: str | os.PathLike[str] | None = None,
) -> dict[str, object]:
    """获取 config.yaml 中配置的 paid_model_rules 付费模型判定与准入规则，若缺失安全回退至系统默认配置。"""
    return _configured_dict_section(config_path, "paid_model_rules")


# ─── WAA 本地签名节点（固定唯一，无多节点切换） ───

# 唯一签名方式：容器内置的本地原生引擎（waa-signer Go 服务，
# 127.0.0.1:8081 的 /v1/proof/mint HTTP 协议）。多节点管理、远程公共
# 签名服务（spinsnow 等）与 AISTUDIO_WAA_SERVER 环境变量选择已整体
# 移除：签名节点固定为本机回环地址，特征绑定（UA / 指纹头）随节点固定。
_LOCAL_WAA_SERVER: dict[str, object] = {
    "id": "local_spidermonkey",
    "name": "本地原生引擎 (SpiderMonkey 152)",
    "url": "http://127.0.0.1:8081",
    "user_agent": (
        "Mozilla/5.0 (Windows NT 10.0; Win64; x64; rv:152.0) "
        "Gecko/20100101 Firefox/152.0"
    ),
    "headers": {"X-User-Agent": "grpc-web-javascript/0.1"},
}


def get_local_waa_server() -> dict[str, object]:
    """返回固定的本地 WAA 签名节点配置（含特征绑定的 UA 与指纹头）。

    返回浅拷贝：调用方（session / client / cookie_parser）只读；
    拷贝防止意外原地修改污染模块级常量。
    """
    return dict(_LOCAL_WAA_SERVER)
