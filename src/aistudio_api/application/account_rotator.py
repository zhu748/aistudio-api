"""Account rotation and sticky dispatch for multi-account management."""

from __future__ import annotations

import asyncio
import contextvars
import json
import threading
import time
from dataclasses import asdict, dataclass, field, fields, replace
from datetime import UTC, datetime, timedelta
from functools import cache
from typing import TYPE_CHECKING
from zoneinfo import ZoneInfo

from aistudio_api.config import resolve_rotator_state_file, settings
from aistudio_api.infrastructure.utils.common import atomic_write_json

if TYPE_CHECKING:
    from aistudio_api.infrastructure.account.account_store import (
        AccountMeta,
        AccountStore,
    )
from aistudio_api.infrastructure.gateway.model_defaults import (
    normalize_model_name,
    resolve_tier_quota,
)
from aistudio_api.infrastructure.utils.logger import get_logger

logger = get_logger("rotator")

# ZoneInfo("America/Los_Angeles") 需要系统 tzdata 或 tzdata 包。缺少时每次
# 构造都会抛 ZoneInfoNotFoundError（还要试探 import tzdata），实测单次约
# 108µs，而选路路径会为每个候选账号各调一次——属于纯浪费。
# 这里只探测一次并缓存结果，缺失时走纯算术回退。
# 注意：这两个是可变缓存，名字必须小写——pyright 会把全大写模块变量当作
# 常量并拒绝 `global` 重赋值（reportConstantRedefinition）。
_tz_probe_done = False
_pacific_zone_cache: ZoneInfo | None = None


def _pacific_zone() -> ZoneInfo | None:
    global _tz_probe_done, _pacific_zone_cache
    if not _tz_probe_done:
        try:
            _pacific_zone_cache = ZoneInfo("America/Los_Angeles")
        except Exception:
            _pacific_zone_cache = None
        _tz_probe_done = True
    return _pacific_zone_cache


def _pacific_offset_seconds(utc_ts: float) -> int:
    """无 tzdata 时的太平洋时间偏移（PST -8h / PDT -7h）。

    按美国现行 DST 规则计算：3 月第二个周日 02:00 本地时间开始，
    11 月第一个周日 02:00 本地时间结束。旧实现硬编码 -28800，
    在 PDT 期间会偏移 1 小时。
    """
    dt = datetime.fromtimestamp(utc_ts, tz=UTC)
    year = dt.year
    march_first = datetime(year, 3, 1, tzinfo=UTC)
    first_sunday_march = march_first + timedelta(days=(6 - march_first.weekday()) % 7)
    dst_start = (first_sunday_march + timedelta(days=7)).replace(hour=10)  # 02:00 PST
    nov_first = datetime(year, 11, 1, tzinfo=UTC)
    first_sunday_nov = nov_first + timedelta(days=(6 - nov_first.weekday()) % 7)
    dst_end = first_sunday_nov.replace(hour=9)  # 02:00 PDT
    if dst_start <= dt < dst_end:
        return -7 * 3600
    return -8 * 3600


def _pacific_datetime(ts: float | None = None) -> datetime:
    """把 UTC 时间戳转成太平洋时间 datetime（有 tzdata 时用 ZoneInfo）。"""
    stamp = time.time() if ts is None else ts
    zone = _pacific_zone()
    if zone is not None:
        return datetime.fromtimestamp(stamp, tz=zone)
    return datetime.fromtimestamp(stamp + _pacific_offset_seconds(stamp), tz=UTC)


# 日期键缓存（下次太平洋午夜的 UTC 时间戳, 当日键）：选路与配额打分在
# 每请求/每候选账号上多次调用 get_pacific_date_key，而键只在太平洋午夜
# 翻转。热路径仅一次浮点比较；午夜后首个调用自动重算，无陈旧窗口。
# 元组整体替换赋值原子，并发竞争最坏多算一次，无害。
_pacific_date_key_cache: tuple[float, str] | None = None


def get_pacific_date_key(ts: float | None = None) -> str:
    """获取美西太平洋时间（America/Los_Angeles）日期键值 YYYY-MM-DD。

    默认（``ts=None``，即热路径）走缓存；显式传入 ts（测试/回填历史）
    精确计算，不经过缓存。
    """
    global _pacific_date_key_cache
    stamp = time.time() if ts is None else ts
    if ts is None:
        cached = _pacific_date_key_cache
        if cached is not None and stamp < cached[0]:
            return cached[1]
    dt = _pacific_datetime(stamp)
    key = dt.strftime("%Y-%m-%d")
    if ts is None:
        # 明日 00:00 的 UTC 时间戳（DST 安全：用 timestamp() 差而非同区
        # datetime 相减的墙钟小时）
        tomorrow = (dt + timedelta(days=1)).replace(
            hour=0, minute=0, second=0, microsecond=0
        )
        _pacific_date_key_cache = (tomorrow.timestamp(), key)
    return key


def get_seconds_until_pacific_midnight() -> float:
    """获取距离下一次美西太平洋时间午夜 00:00 的秒数。"""
    now = time.time()
    zone = _pacific_zone()
    if zone is not None:
        now_dt = datetime.fromtimestamp(now, tz=zone)
        tomorrow_dt = (now_dt + timedelta(days=1)).replace(
            hour=0, minute=0, second=0, microsecond=0
        )
        # Subtract UTC timestamps: same-zone datetime subtraction counts wall
        # hours and is off by one hour on Pacific DST transition days.
        return max(0.0, tomorrow_dt.timestamp() - now)
    offset = _pacific_offset_seconds(now)
    local = now + offset
    next_local_midnight = (local // 86400 + 1) * 86400
    approximate_utc = next_local_midnight - offset
    midnight = next_local_midnight - _pacific_offset_seconds(approximate_utc)
    return max(0.0, midnight - now)


def normalize_model_key(model: str | None) -> str | None:
    """统一模型标识（去除 models/ 前缀并转小写），确保单模型统计准确隔离。"""
    if not model:
        return None
    return normalize_model_name(model)


# Parse persisted stats through text: True is not 1, and 3.0 is not an integer counter.
def _as_int(v: object) -> int:
    try:
        return int(str(v)) if v is not None else 0
    except (ValueError, TypeError):
        return 0


def _as_float(v: object) -> float:
    try:
        return float(str(v)) if v is not None else 0.0
    except (ValueError, TypeError):
        return 0.0


def _report_availability(enabled: bool, expired: bool, cooling: bool) -> str:
    if not enabled:
        return "disabled"
    if expired:
        return "expired"
    return "partial" if cooling else "ready"


@dataclass(slots=True)
class AccountModelDailyStats:
    """单账号在特定模型当天的统计数据。"""

    requests: int = 0
    success: int = 0
    rate_limited: int = 0
    rate_limited_total: int = 0
    errors: int = 0
    prompt_tokens: int = 0
    completion_tokens: int = 0
    reasoning_tokens: int = 0
    cached_tokens: int = 0
    total_tokens: int = 0
    last_used: float = 0.0
    cooldown_until: float = 0.0
    drip_mode: bool = False

    def to_dict(self) -> dict[str, object]:
        # Flushes snapshot every model under the stats lock. Plain counters need
        # no recursive copy; keep asdict semantics for extensions and mutable values.
        if type(self) is not AccountModelDailyStats:
            return asdict(self)
        result: dict[str, object] = {}
        for name in _MODEL_DAILY_STAT_FIELDS:
            value = getattr(self, name)
            kind = type(value)
            if kind is not int and kind is not float and kind is not bool:
                return asdict(self)
            result[name] = value
        return result

    @classmethod
    def from_dict(cls, data: dict[str, object]) -> AccountModelDailyStats:
        return cls(
            requests=_as_int(data.get("requests")),
            success=_as_int(data.get("success")),
            rate_limited=_as_int(data.get("rate_limited")),
            rate_limited_total=_as_int(
                data.get("rate_limited_total", data.get("rate_limited"))
            ),
            errors=_as_int(data.get("errors")),
            prompt_tokens=_as_int(data.get("prompt_tokens")),
            completion_tokens=_as_int(data.get("completion_tokens")),
            reasoning_tokens=_as_int(data.get("reasoning_tokens")),
            cached_tokens=_as_int(data.get("cached_tokens")),
            total_tokens=_as_int(data.get("total_tokens")),
            last_used=_as_float(data.get("last_used")),
            cooldown_until=_as_float(data.get("cooldown_until")),
            drip_mode=bool(data.get("drip_mode")),
        )


_MODEL_DAILY_STAT_FIELDS = tuple(f.name for f in fields(AccountModelDailyStats))


@dataclass
class AccountStats:
    """账号多维透视与运行调度统计（按 Account x Model x Date 原生划分）。"""

    account_id: str
    total_requests: int = 0
    total_success: int = 0
    total_rate_limited: int = 0
    total_errors: int = 0
    auth_errors: int = 0
    last_used: float = 0.0
    last_rate_limited: float = 0.0
    last_auth_error: float = 0.0
    session_expired: bool = False
    last_session_expired: float = 0.0
    daily_date_la: str = ""
    daily_models: dict[str, AccountModelDailyStats] = field(default_factory=dict)

    def _report_models(self, day: str) -> dict[str, AccountModelDailyStats]:
        # 只读视图，报告调用方持统计锁；过期日不参与，未标记或未来日沿用原语义。
        return (
            {} if self.daily_date_la and self.daily_date_la < day else self.daily_models
        )

    # 快捷属性，保持调用方代码简洁
    @property
    def requests(self) -> int:
        return self.total_requests

    @requests.setter
    def requests(self, val: int) -> None:
        self.total_requests = val

    @property
    def success(self) -> int:
        return self.total_success

    @success.setter
    def success(self, val: int) -> None:
        self.total_success = val

    @property
    def rate_limited(self) -> int:
        return self.total_rate_limited

    @rate_limited.setter
    def rate_limited(self, val: int) -> None:
        self.total_rate_limited = val

    @property
    def errors(self) -> int:
        return self.total_errors

    @errors.setter
    def errors(self, val: int) -> None:
        self.total_errors = val

    def _check_date_reset(self, current_la: str) -> None:
        """若跨入新的一天（美西 00:00 PST），自动清零今日模型统计。"""
        if not self.daily_date_la:
            self.daily_date_la = current_la
            return
        if self.daily_date_la < current_la:
            self.daily_models.clear()
            self.daily_date_la = current_la

    def get_model_daily(self, model: str | None) -> AccountModelDailyStats:
        """获取或创建指定模型在当天的统计对象。"""
        current_la = get_pacific_date_key()
        self._check_date_reset(current_la)
        norm_m = normalize_model_key(model) or "general"
        if norm_m not in self.daily_models:
            self.daily_models[norm_m] = AccountModelDailyStats()
        return self.daily_models[norm_m]

    def is_available(self, model: str | None = None) -> bool:
        """检查账号在指定模型下是否可用（软限额超标不禁用，仅上游真 429 冷却与登录态失效不可用）。"""
        now = time.time()
        if self.session_expired:
            return False
        # 走默认缓存路径：选路时每账号每模型都会调用本方法，显式 ts 的
        # 精确换算（时区转换 ~3µs）在热路径上纯属浪费；缓存命中是单次
        # 浮点比较。_check_date_reset 语义不变（仍按当日键就地翻日）。
        current_la = get_pacific_date_key()
        self._check_date_reset(current_la)

        if model:
            # 上游按「配额家族」共享当日额度：同族兄弟任一模型 429 冷却后，
            # 该账号在本模型上同样打不通，继续选它只会白烧一次请求。
            for key in self._quota_siblings(model):
                m_stats = self.daily_models.get(key)
                if m_stats is not None and m_stats.cooldown_until > now:
                    return False

        return True

    def _quota_siblings(self, model: str | None) -> tuple[str, ...]:
        """返回与目标模型共享同一上游配额桶的模型键（含自身）。

        目录未拉到配额分组时退化为「只有自己」，行为与移植前一致。
        """
        if not model:
            return ()
        norm_m = normalize_model_key(model)
        if not norm_m:
            return ()
        try:
            from aistudio_api.infrastructure.gateway.model_discovery import (
                model_discovery,
            )

            siblings = model_discovery.get_quota_family_siblings(norm_m)
            if siblings:
                return tuple(normalize_model_key(s) or s for s in siblings)
        except Exception:
            pass
        return (norm_m,)

    def get_cooldown_remaining(self, model: str | None = None) -> float:
        """获取距离配额刷新的剩余秒数。"""
        if self.is_available(model):
            return 0.0
        now = time.time()
        if model:
            # 与 is_available 同源：配额家族任一成员在冷却中，本模型的实际
            # 可恢复时间就是兄弟里最晚的那个（否则会给客户端偏小的 Retry-After）。
            remaining = 0.0
            for key in self._quota_siblings(model):
                m_stats = self.daily_models.get(key)
                if m_stats is not None and m_stats.cooldown_until > now:
                    remaining = max(remaining, m_stats.cooldown_until - now)
            if remaining > 0:
                return remaining
        return get_seconds_until_pacific_midnight()

    def record_success(
        self, model: str | None = None, usage: dict[str, object] | None = None
    ) -> None:
        now = time.time()
        self.total_requests += 1
        self.total_success += 1
        self.last_used = now
        self.auth_errors = 0

        m_stats = self.get_model_daily(model)
        m_stats.requests += 1
        m_stats.success += 1
        m_stats.last_used = now
        m_stats.cooldown_until = 0.0
        if not m_stats.drip_mode:
            m_stats.rate_limited = 0

        if usage:
            pt = int(str(usage.get("prompt_tokens") or 0))
            ct = int(str(usage.get("completion_tokens") or 0))
            tt = int(str(usage.get("total_tokens") or 0))
            details = usage.get("completion_tokens_details")
            rt = 0
            if isinstance(details, dict):
                rt = int(str(details.get("reasoning_tokens") or 0))
            cached = int(str(usage.get("cached_tokens") or 0))
            m_stats.prompt_tokens += pt
            m_stats.completion_tokens += ct
            m_stats.reasoning_tokens += rt
            m_stats.cached_tokens += cached
            m_stats.total_tokens += tt if tt else (pt + ct)

    def record_rate_limited(self, model: str | None = None) -> None:
        now = time.time()
        self.total_requests += 1
        self.total_rate_limited += 1
        self.last_rate_limited = now
        cooldown_seconds = get_seconds_until_pacific_midnight()

        m_stats = self.get_model_daily(model)
        m_stats.requests += 1
        m_stats.rate_limited += 1
        m_stats.rate_limited_total += 1
        m_stats.last_used = now
        from aistudio_api.infrastructure.gateway.model_defaults import (
            get_configured_rotator_settings,
        )

        rot_cfg = get_configured_rotator_settings()
        cooldowns = rot_cfg.get("cooldowns")
        if not isinstance(cooldowns, dict):
            raise RuntimeError("rotator 配置缺少 cooldowns 配置块")
        default_cds = {
            "rate_limited_short": 120,
            "rate_limited_drip": 30,
            "rate_limited_drip_extended": 120,
        }
        cd_short = float(
            str(cooldowns.get("rate_limited_short", default_cds["rate_limited_short"]))
        )
        cd_drip = float(
            str(cooldowns.get("rate_limited_drip", default_cds["rate_limited_drip"]))
        )
        cd_drip_ext = float(
            str(
                cooldowns.get(
                    "rate_limited_drip_extended",
                    default_cds["rate_limited_drip_extended"],
                )
            )
        )

        is_drip = m_stats.drip_mode
        limit_count = m_stats.rate_limited
        if is_drip:
            cooldown_duration = cd_drip if limit_count <= 4 else cd_drip_ext
        elif limit_count <= 2:
            cooldown_duration = cd_short
        else:
            m_stats.drip_mode = True
            cooldown_duration = cd_drip

        # 冷却下限 60s，但永不超过太平洋午夜配额刷新时刻（max 保持对
        # cooldown_seconds 的钳制语义；DST 日午夜可达 23/25h，取 min 防
        # 冷却穿透重置点导致整日误锁）。
        effective_cooldown = min(cooldown_duration, max(60.0, cooldown_seconds))
        m_stats.cooldown_until = now + effective_cooldown

    def record_error(self, model: str | None = None) -> None:
        now = time.time()
        self.total_requests += 1
        self.total_errors += 1
        self.last_used = now
        m_stats = self.get_model_daily(model)
        m_stats.requests += 1
        m_stats.errors += 1
        m_stats.last_used = now

    def record_auth_error(self, model: str | None = None) -> None:
        now = time.time()
        self.total_requests += 1
        self.total_errors += 1
        self.auth_errors += 1
        self.last_auth_error = now
        self.last_used = now
        m_stats = self.get_model_daily(model)
        m_stats.requests += 1
        m_stats.errors += 1

    def record_session_expired(self, model: str | None = None) -> None:
        now = time.time()
        self.total_requests += 1
        self.total_errors += 1
        self.auth_errors += 1
        self.session_expired = True
        self.last_session_expired = now
        self.last_auth_error = now
        self.last_used = now
        m_stats = self.get_model_daily(model)
        m_stats.requests += 1
        m_stats.errors += 1

    def clear_cooldown(self, model: str | None = None) -> None:
        """清除冷却与 429/403/失效锁定。"""
        self.auth_errors = 0
        self.session_expired = False
        self.last_session_expired = 0.0
        if model:
            norm_m = normalize_model_key(model)
            if norm_m and norm_m in self.daily_models:
                st = self.daily_models[norm_m]
                st.cooldown_until = 0.0
                st.rate_limited = 0
                st.drip_mode = False
        else:
            for st in self.daily_models.values():
                st.cooldown_until = 0.0
                st.rate_limited = 0
                st.drip_mode = False

    def to_dict(self) -> dict[str, object]:
        return {
            "account_id": self.account_id,
            "total_requests": self.total_requests,
            "total_success": self.total_success,
            "total_rate_limited": self.total_rate_limited,
            "total_errors": self.total_errors,
            "auth_errors": self.auth_errors,
            "last_used": self.last_used,
            "last_rate_limited": self.last_rate_limited,
            "last_auth_error": self.last_auth_error,
            "session_expired": self.session_expired,
            "last_session_expired": self.last_session_expired,
            "daily_date_la": self.daily_date_la,
            "daily_models": {
                m: m_stats.to_dict() for m, m_stats in self.daily_models.items()
            },
        }

    @classmethod
    def from_dict(cls, data: dict[str, object]) -> AccountStats:
        raw_daily = data.get("daily_models")
        daily_models: dict[str, AccountModelDailyStats] = {}
        if isinstance(raw_daily, dict):
            for m, m_data in raw_daily.items():
                if isinstance(m_data, dict):
                    daily_models[str(m)] = AccountModelDailyStats.from_dict(m_data)

        # 兼容旧版本保存的扁平字段
        tot_req = _as_int(data.get("total_requests") or data.get("requests"))
        tot_succ = _as_int(data.get("total_success") or data.get("success"))
        tot_limit = _as_int(data.get("total_rate_limited") or data.get("rate_limited"))
        tot_err = _as_int(data.get("total_errors") or data.get("errors"))

        old_model_reqs = data.get("model_requests")
        old_model_cds = data.get("model_cooldowns")
        old_model_rates = data.get("model_rate_limited")
        old_model_drips = data.get("model_drip_mode")
        if not daily_models and (
            isinstance(old_model_reqs, dict)
            or isinstance(old_model_cds, dict)
            or isinstance(old_model_rates, dict)
            or isinstance(old_model_drips, dict)
        ):
            all_keys: set[str] = set()
            for source in (
                old_model_reqs,
                old_model_cds,
                old_model_rates,
                old_model_drips,
            ):
                if isinstance(source, dict):
                    all_keys.update(str(k) for k in source)
            for m_k in all_keys:
                daily_models[str(m_k)] = AccountModelDailyStats(
                    requests=_as_int(old_model_reqs.get(m_k))
                    if isinstance(old_model_reqs, dict)
                    else 0,
                    rate_limited=_as_int(old_model_rates.get(m_k))
                    if isinstance(old_model_rates, dict)
                    else 0,
                    cooldown_until=_as_float(old_model_cds.get(m_k))
                    if isinstance(old_model_cds, dict)
                    else 0.0,
                    drip_mode=bool(old_model_drips.get(m_k))
                    if isinstance(old_model_drips, dict)
                    else False,
                )
        return cls(
            account_id=str(data.get("account_id") or ""),
            total_requests=tot_req,
            total_success=tot_succ,
            total_rate_limited=tot_limit,
            total_errors=tot_err,
            auth_errors=_as_int(data.get("auth_errors")),
            last_used=_as_float(data.get("last_used")),
            last_rate_limited=_as_float(data.get("last_rate_limited")),
            last_auth_error=_as_float(data.get("last_auth_error")),
            session_expired=bool(data.get("session_expired")),
            last_session_expired=_as_float(data.get("last_session_expired")),
            daily_date_la=str(data.get("daily_date_la") or get_pacific_date_key()),
            daily_models=daily_models,
        )


@dataclass(frozen=True)
class _RotatorWeights:
    """选路打分所需的配置常量（一次解析，供全部候选复用）。"""

    tier_weights: dict[str, float]
    strategy: str
    stickiness_bonus: float
    stickiness_threshold: float
    drip_penalty: float


def _load_rotator_weights() -> _RotatorWeights:
    """从 config.yaml 读取 rotator 打分权重并归一化为可直接比较的字典。"""
    from aistudio_api.infrastructure.gateway.model_defaults import (
        get_configured_rotator_settings,
    )

    rot_cfg = get_configured_rotator_settings()
    raw_weights = rot_cfg["tier_weights"]
    if not isinstance(raw_weights, dict):
        raise RuntimeError("rotator 配置缺少 tier_weights 配置块")
    tier_weights = {
        str(k).strip().lower(): float(str(v)) for k, v in raw_weights.items()
    }
    return _RotatorWeights(
        tier_weights=tier_weights,
        strategy=str(rot_cfg.get("strategy") or "sticky").strip().lower(),
        stickiness_bonus=float(str(rot_cfg["stickiness_bonus"])),
        stickiness_threshold=float(str(rot_cfg["stickiness_threshold"])),
        drip_penalty=float(str(rot_cfg["drip_penalty"])),
    )


class AccountRotator:
    """账号调度管理器。

    核心流程：
    1. 候选过滤（使能开关、登录态、分组、订阅要求、429 冷却）；
    2. 基于配额消耗比与订阅保护的打分择优；
    3. 业务分组与方案预设。
    """

    def __init__(self, account_store: AccountStore) -> None:
        self._store = account_store
        self._stats: dict[str, AccountStats] = {}
        self._stats_lock = threading.RLock()
        self._async_lock: asyncio.Lock | None = None
        self._async_lock_loop: asyncio.AbstractEventLoop | None = None
        self._last_saved_time: float = 0.0
        self._save_task: asyncio.Task[None] | None = None
        self._state_version: int = 0
        self.load_state()
        self.cleanup_ghost_accounts()
        initial_accounts = self._store.list_accounts()
        with self._get_stats_lock():
            for account in initial_accounts:
                if account.id not in self._stats:
                    self._stats[account.id] = AccountStats(account_id=account.id)

    def _version(self) -> int:
        """当前统计变更版本号（``__new__`` 裸构造实例按 0 起算）。"""
        return getattr(self, "_state_version", 0)

    def _bump_version(self) -> None:
        """统计变更版本号 +1（调用方须已持有 ``_get_stats_lock()``）。"""
        self._state_version = self._version() + 1

    def _get_stats_lock(self) -> threading.RLock:
        """统计字典的进程级 RLock；``__new__`` 裸构造实例（测试）按需补建。"""
        lock = getattr(self, "_stats_lock", None)
        if lock is None:
            lock = threading.RLock()
            self._stats_lock = lock
        return lock

    def _get_lock(self) -> asyncio.Lock:
        """按当前事件循环惰性创建协程锁，防止跨 loop 复用报错。"""
        try:
            loop = asyncio.get_running_loop()
        except RuntimeError:
            loop = None
        lock = getattr(self, "_async_lock", None)
        if lock is None or getattr(self, "_async_lock_loop", None) is not loop:
            lock = asyncio.Lock()
            self._async_lock = lock
            self._async_lock_loop = loop
        return lock

    @property
    def _lock(self) -> asyncio.Lock:
        return self._get_lock()

    def load_state(self) -> None:
        """从持久化文件恢复账号统计状态。"""
        if not settings.persist_rotator:
            return
        state_file = resolve_rotator_state_file()
        if not state_file.is_file():
            return
        try:
            raw = state_file.read_text(encoding="utf-8")
            data = json.loads(raw)
            if isinstance(data, dict):
                with self._get_stats_lock():
                    for acc_id, item in data.items():
                        if isinstance(item, dict):
                            self._stats[str(acc_id)] = AccountStats.from_dict(item)
                    self._bump_version()
                    count = len(self._stats)
                logger.info(
                    "加载账号统计: path=%s, 数量=%d",
                    state_file,
                    count,
                )
        except Exception as e:
            logger.warning("读取账号统计失败 (%s): %s", state_file, e)

    def _snapshot_state(self) -> dict[str, dict[str, object]]:
        """线程安全地对 _stats 做一致性快照。

        落盘被下放线程池以及 /stats 工作线程读取时，均在 _stats_lock 保护下
        复制状态字典，防止与事件循环线程上 record_* 的写入产生数据竞争。
        """
        with self._get_stats_lock():
            return {acc_id: stats.to_dict() for acc_id, stats in self._stats.items()}

    def _persist_state(self, payload: dict[str, dict[str, object]]) -> None:
        """纯文件写入部分（可安全在线程池执行）。"""
        state_file = resolve_rotator_state_file()
        try:
            atomic_write_json(state_file, payload)
            self._last_saved_time = time.time()
        except Exception as e:
            logger.warning("保存账号统计失败 (%s): %s", state_file, e)

    def save_state(self) -> None:
        """持久化保存账号调度与统计状态（同步写，供无事件循环的上下文直接调用）。"""
        if not settings.persist_rotator:
            return
        self._persist_state(self._snapshot_state())

    def _save_state_offloaded(self) -> None:
        """[事件循环线程调用] 先快照再把文件 I/O 下放线程池，不阻塞事件循环。

        复用 _save_task 去重：飞行中的任务执行时会重新快照最新统计，
        立即重排只会产生并发写竞争；同时保证同一时刻只有一个写者。
        """
        if not settings.persist_rotator:
            return
        try:
            loop = asyncio.get_running_loop()
        except RuntimeError:
            # 无事件循环（同步上下文/测试）：退化为直接写
            self.save_state()
            return
        if self._save_task is not None and not self._save_task.done():
            return

        self._save_task = loop.create_task(
            self._flush_latest_state(), context=contextvars.Context()
        )

    async def _flush_latest_state(self) -> None:
        while True:
            with self._get_stats_lock():
                version_at_write = self._version()
                payload = self._snapshot_state()
            write = asyncio.create_task(asyncio.to_thread(self._persist_state, payload))
            try:
                await asyncio.shield(write)
            except asyncio.CancelledError:
                await write
                raise
            with self._get_stats_lock():
                if self._version() == version_at_write:
                    return
            # Coalesce updates arriving during disk I/O without dropping the
            # last one or writing continuously under sustained traffic.
            await asyncio.sleep(2.0)

    def _schedule_debounced_save(self, delay: float = 2.0) -> None:
        if not settings.persist_rotator:
            return
        now = time.time()
        if now - self._last_saved_time >= 5.0:
            # 距上次落盘已久：立即落盘，但同样下放线程池（原本同步写盘
            # 会阻塞请求路径上的事件循环）。
            self._save_state_offloaded()
            return

        try:
            loop = asyncio.get_running_loop()
        except RuntimeError:
            self.save_state()
            return

        if self._save_task is not None and not self._save_task.done():
            return

        async def _delayed():
            await asyncio.sleep(delay)
            # 快照在事件循环线程做，仅文件写入入线程池（save_state 同理）
            await self._flush_latest_state()

        self._save_task = loop.create_task(_delayed(), context=contextvars.Context())

    def get_account_stats(self, account_id: str) -> AccountStats | None:
        """获取指定账号的统计对象。"""
        with self._get_stats_lock():
            stats = self._stats.get(account_id)
        if stats is None and self._store.get_account(account_id) is not None:
            with self._get_stats_lock():
                stats = self._stats.get(account_id)
                if stats is None:
                    stats = AccountStats(account_id=account_id)
                    self._stats[account_id] = stats
        return stats

    def snapshot_daily_models(
        self, account_ids: list[str], current_la: str
    ) -> dict[str, tuple[bool, dict[str, AccountModelDailyStats]]]:
        """线程安全地返回指定账号当天的日统计快照（纯只读，无重置写副作用）。"""
        snapshots: dict[str, tuple[bool, dict[str, AccountModelDailyStats]]] = {}
        with self._get_stats_lock():
            for acc_id in account_ids:
                st = self._stats.get(acc_id)
                if st is None:
                    continue
                if st.daily_date_la and st.daily_date_la < current_la:
                    daily_copy: dict[str, AccountModelDailyStats] = {}
                else:
                    daily_copy = {
                        m_key: replace(m_stats)
                        for m_key, m_stats in st.daily_models.items()
                    }
                snapshots[acc_id] = (st.session_expired, daily_copy)
        return snapshots

    def is_account_available(self, account_id: str, model: str | None = None) -> bool:
        """检查指定账号在特定模型下是否可用（遵循使能开关、登录态与真 429 冷却）。"""
        account = self._store.get_account(account_id)
        if not account or not account.enabled:
            return False
        stats = self.get_account_stats(account_id)
        if stats is None:
            return False
        with self._get_stats_lock():
            return stats.is_available(model)

    def get_health_summary(self) -> dict[str, dict[str, object]]:
        """只读取池健康字段，不创建统计记录、计算配额或构建模型明细。"""
        accounts = self._store.list_accounts()
        current_la = get_pacific_date_key()
        now = time.time()
        result: dict[str, dict[str, object]] = {}
        with self._get_stats_lock():
            for account in accounts:
                stats = self._stats.get(account.id)
                expired = stats.session_expired if stats is not None else False
                available = account.enabled and not expired
                # 完整报告按剩余整秒判断；不足一秒不算冷却。
                cooling = (
                    available
                    and stats is not None
                    and any(
                        model.cooldown_until - now >= 1
                        for model in stats._report_models(current_la).values()
                    )
                )
                result[account.id] = {
                    "enabled": account.enabled,
                    "verification_required": bool(
                        getattr(account, "verification_required", False)
                    ),
                    "availability": _report_availability(
                        account.enabled, expired, cooling
                    ),
                    "is_available": available,
                    "session_expired": expired,
                }
        return result

    def get_all_stats(self) -> dict[str, dict[str, object]]:
        """获取所有账号的运行透视与配额状态。"""
        from aistudio_api.infrastructure.gateway.model_defaults import (
            resolve_tier_quota,
        )

        accounts = self._store.list_accounts()
        result: dict[str, dict[str, object]] = {}
        quota_for = cache(resolve_tier_quota)
        current_la = get_pacific_date_key()
        # 循环外取一次时钟：原先每账号每模型调用两次 time.time()（比较 +
        # 取整各一次），面板透视拉取一次即数十次系统调用，纯属浪费。
        now = time.time()

        with self._get_stats_lock():
            for account in accounts:
                stats = self._stats.get(account.id)
                if stats is None:
                    stats = AccountStats(account_id=account.id)
                tier_str = getattr(account, "tier", "Free") or "Free"
                active_daily = stats._report_models(current_la)

                today_models_data: dict[str, dict[str, object]] = {}
                model_cooldowns_dict: dict[str, int] = {}
                today_total_requests = 0
                today_total_tokens = 0

                for m_key, m_stats in active_daily.items():
                    today_total_requests += m_stats.requests
                    today_total_tokens += m_stats.total_tokens
                    quota = quota_for(tier_str, m_key)
                    rem_cd = (
                        max(0, int(m_stats.cooldown_until - now))
                        if m_stats.cooldown_until > now
                        else 0
                    )
                    if rem_cd > 0:
                        model_cooldowns_dict[m_key] = rem_cd

                    today_models_data[m_key] = {
                        "requests": m_stats.requests,
                        "success": m_stats.success,
                        "rate_limited": m_stats.rate_limited_total,
                        "consecutive_rate_limited": m_stats.rate_limited,
                        "errors": m_stats.errors,
                        "prompt_tokens": m_stats.prompt_tokens,
                        "completion_tokens": m_stats.completion_tokens,
                        "reasoning_tokens": m_stats.reasoning_tokens,
                        "cached_tokens": m_stats.cached_tokens,
                        "total_tokens": m_stats.total_tokens,
                        "configured_quota": quota,
                        "quota_used_percent": round(
                            (m_stats.requests / max(1, quota)) * 100, 1
                        ),
                        "cooldown_remaining": rem_cd,
                        "drip_mode": m_stats.drip_mode,
                        "is_available": account.enabled
                        and not stats.session_expired
                        and rem_cd == 0,
                    }

                acc_available = account.enabled and not stats.session_expired
                cooldown_rem = (
                    0
                    if not stats.session_expired
                    else int(get_seconds_until_pacific_midnight())
                )

                result[account.id] = {
                    "name": account.name,
                    "email": account.email,
                    "auth_user": account.auth_user,
                    "tier": tier_str,
                    "enabled": account.enabled,
                    "verification_required": bool(
                        getattr(account, "verification_required", False)
                    ),
                    "group": account.group,
                    "notes": account.notes,
                    "requests": stats.total_requests,
                    "success": stats.total_success,
                    "rate_limited": stats.total_rate_limited,
                    "errors": stats.total_errors,
                    "today_total_requests": today_total_requests,
                    "today_total_tokens": today_total_tokens,
                    "last_used": (
                        datetime.fromtimestamp(stats.last_used, tz=UTC).isoformat()
                        if stats.last_used
                        else None
                    ),
                    "last_rate_limited": (
                        datetime.fromtimestamp(
                            stats.last_rate_limited, tz=UTC
                        ).isoformat()
                        if stats.last_rate_limited
                        else None
                    ),
                    "is_available": acc_available,
                    "availability": _report_availability(
                        account.enabled,
                        stats.session_expired,
                        bool(model_cooldowns_dict),
                    ),
                    "session_expired": stats.session_expired,
                    "auth_errors": stats.auth_errors,
                    "cooldown_remaining": cooldown_rem,
                    "model_cooldowns": model_cooldowns_dict,
                    "today_models": today_models_data,
                    # 保持前端现有组件向下读取容错
                    "model_requests": {m: s.requests for m, s in active_daily.items()},
                    "model_rate_limited": {
                        m: s.rate_limited for m, s in active_daily.items()
                    },
                    "model_drip_mode": {
                        m: s.drip_mode for m, s in active_daily.items()
                    },
                }
        return result

    def _get_eligible_candidates(
        self,
        model: str | None = None,
        required_tiers: tuple[str, ...] | list[str] | None = None,
        active_groups: tuple[str, ...] | list[str] | None = None,
    ) -> list[tuple[AccountMeta, AccountStats]]:
        """过滤可用账号候选（使能开关、登录态、分组、订阅准入、429 冷却）。"""
        accounts = self._store.list_accounts()
        candidates: list[tuple[AccountMeta, AccountStats]] = []

        with self._get_stats_lock():
            for account in accounts:
                # 1. 主开关门禁
                if not account.enabled:
                    continue
                # 2. 业务分组过滤
                if active_groups and account.group not in active_groups:
                    continue
                # 3. 目标模型显式要求订阅过滤 (如 Pro/Ultra 抢切)
                if required_tiers and account.tier not in required_tiers:
                    continue

                stats = self._stats.get(account.id)
                if stats is None:
                    stats = AccountStats(account_id=account.id)
                    self._stats[account.id] = stats
                # 4. 登录态与真 429 冷却检查
                if not stats.is_available(model):
                    continue

                candidates.append((account, stats))

        # 5. 上游模型能力要求过滤 (如果未传 required_tiers，按模型自身 accessModes 过滤)
        if model and candidates and not required_tiers:
            try:
                from aistudio_api.infrastructure.gateway.model_discovery import (
                    model_discovery,
                )

                tier_matched = [
                    (acc, st)
                    for acc, st in candidates
                    if model_discovery.is_model_allowed_for_tier(
                        model, getattr(acc, "tier", "Free")
                    )
                ]
                if tier_matched:
                    return tier_matched
            except Exception as e:
                # 模型目录异常时保持 fail-open（不过滤、不阻断流量），
                # 但必须留痕：否则 Free 账号被选去做付费模型会以难以定位的
                # 上游 403 形式暴露，日志里没有任何线索。
                logger.warning(
                    "模型订阅准入过滤失败，候选集未按 tier 过滤 (model=%s): %s",
                    model,
                    e,
                )

        return candidates

    def _score_candidate(
        self,
        account: AccountMeta,
        stats: AccountStats,
        model: str | None,
        current_account_id: str | None,
        rot_weights: _RotatorWeights | None = None,
    ) -> float:
        """评估候选账号权重，综合考虑配额使用率、订阅层级、错误历史与空闲时间，选择成本最低的可用账号。"""
        quota = resolve_tier_quota(account.tier, model)
        m_stats = stats.get_model_daily(model)
        req_today = m_stats.requests

        # 1. 配额消耗比 (0.0 ~ 1.0+，超额不禁用，仅增加成本分)
        exhaustion_rate = req_today / max(1, quota)

        # 2. 调度配置与加权读取 (严格由 config.yaml 驱动，禁止硬编码与 fallback)
        # 权重配置对同一次选路的全部候选相同，由 get_next_account 一次取出后
        # 传入，避免每个候选都重新解析一次 config.yaml（实测每次约 113µs）。
        weights = rot_weights if rot_weights is not None else _load_rotator_weights()
        tier_clean = (account.tier or "Free").strip()
        tier_weight = weights.tier_weights.get(tier_clean.lower())
        if tier_weight is None:
            tier_weight = weights.tier_weights.get("free", 0.0)

        # 3. 黏性奖励：若启用 sticky 策略且当前账号为活跃账号且未超设定配额阈值，给予减分奖励
        stickiness_bonus = (
            -weights.stickiness_bonus
            if (
                weights.strategy == "sticky"
                and account.id == current_account_id
                and exhaustion_rate < weights.stickiness_threshold
            )
            else 0.0
        )
        drip_penalty = weights.drip_penalty if m_stats.drip_mode else 0.0

        # 5. 错误与空闲时间
        now = time.time()
        idle_minutes = max(0.0, (now - stats.last_used) / 60.0)

        # 综合成本分：得分越低越优先选派
        return (
            (exhaustion_rate * 1000.0)
            + (tier_weight * 150.0)
            + (req_today * 5.0)
            + (stats.auth_errors * 200.0)
            + (stats.total_errors * 20.0)
            + drip_penalty
            + stickiness_bonus
            - min(100.0, idle_minutes * 0.5)
        )

    async def get_next_account(
        self,
        model: str | None = None,
        current_account_id: str | None = None,
        failed_account_id: str | None = None,
        required_tiers: tuple[str, ...] | list[str] | None = None,
        active_groups: tuple[str, ...] | list[str] | None = None,
        *,
        is_session_expired: bool = False,
    ) -> AccountMeta | None:
        """通过硬性过滤与软配额打分挑选最佳就绪账号。"""
        async with self._get_lock():
            candidates = self._get_eligible_candidates(
                model=model,
                required_tiers=required_tiers,
                active_groups=active_groups,
            )
            if not candidates:
                return None

            # 过滤失败账号
            valid_candidates = [
                (a, s)
                for a, s in candidates
                if not (failed_account_id and a.id == failed_account_id)
            ]
            if not valid_candidates:
                if is_session_expired:
                    return None
                # 单账号重置刷新场景
                if failed_account_id:
                    for a, _ in candidates:
                        if a.id == failed_account_id:
                            return a
                return candidates[0][0]

            # 多维软打分选优。权重配置对全部候选相同，这里只解析一次
            # （每个候选各解析一次 config.yaml 曾占选路耗时的一半以上）。
            rot_weights = _load_rotator_weights()
            with self._get_stats_lock():
                best_account, _ = min(
                    valid_candidates,
                    key=lambda item: self._score_candidate(
                        item[0], item[1], model, current_account_id, rot_weights
                    ),
                )
            if current_account_id and best_account.id != current_account_id:
                logger.info(
                    "切换账号: %s -> %s, model=%s, tier=%s",
                    current_account_id,
                    best_account.id,
                    model,
                    best_account.tier,
                )
            return best_account

    def record_success(
        self,
        account_id: str,
        model: str | None = None,
        usage: dict[str, object] | None = None,
    ) -> None:
        with self._get_stats_lock():
            stats = self._stats.get(account_id)
            if stats is None:
                stats = AccountStats(account_id=account_id)
                self._stats[account_id] = stats
            stats.record_success(model, usage=usage)
            self._bump_version()
        self._schedule_debounced_save()

    def record_rate_limited(
        self,
        account_id: str,
        model: str | None = None,
    ) -> None:
        with self._get_stats_lock():
            stats = self._stats.get(account_id)
            if stats is None:
                stats = AccountStats(account_id=account_id)
                self._stats[account_id] = stats
            stats.record_rate_limited(model)
            self._bump_version()
        logger.warning("账号 %s 触发 429 限流: model=%s", account_id, model or "all")
        # 429 冷却直接决定下一次选路，必须立即落盘（内存状态已即时生效，
        # 落盘下放线程池防抖去重）；高放大倍数的 403/错误计数则走防抖，
        # 避免单请求阻塞事件循环。
        self._save_state_offloaded()

    def record_error(self, account_id: str, model: str | None = None) -> None:
        with self._get_stats_lock():
            stats = self._stats.get(account_id)
            if stats is None:
                stats = AccountStats(account_id=account_id)
                self._stats[account_id] = stats
            stats.record_error(model)
            self._bump_version()
        self._schedule_debounced_save()

    def record_auth_error(
        self,
        account_id: str,
        model: str | None = None,
    ) -> None:
        with self._get_stats_lock():
            stats = self._stats.get(account_id)
            if stats is None:
                stats = AccountStats(account_id=account_id)
                self._stats[account_id] = stats
            stats.record_auth_error(model)
            self._bump_version()
        logger.warning(
            "账号 %s 触发 HTTP 403",
            account_id,
        )
        # 同一个请求在 403 重试链里可能连续记账 5 次；同步全量落盘会把
        # 事件循环阻塞数十毫秒，因此与其他高频计数一样走防抖合并写入。
        self._schedule_debounced_save()

    def record_session_expired(
        self,
        account_id: str,
        model: str | None = None,
    ) -> None:
        with self._get_stats_lock():
            stats = self._stats.get(account_id)
            if stats is None:
                stats = AccountStats(account_id=account_id)
                self._stats[account_id] = stats
            stats.record_session_expired(model)
            self._bump_version()
        logger.error("账号 %s 登录态失效，已隔离", account_id)
        # 登录态失效是重要状态（会隔离账号），立即落盘而非防抖
        self._save_state_offloaded()

    def clear_cooldown(self, account_id: str, model: str | None = None) -> None:
        """清除指定账号的 429 锁定。"""
        with self._get_stats_lock():
            stats = self._stats.get(account_id)
            if stats is None:
                stats = AccountStats(account_id=account_id)
                self._stats[account_id] = stats
            stats.clear_cooldown(model)
            self._bump_version()
        logger.info("清除账号冷却: account=%s, model=%s", account_id, model)
        # 清除冷却是「恢复类」动作而不是故障记账：每次成功切号后
        # account_orchestrator 都会调用它，同步全量落盘会给每次请求
        # 无条件增加 1.4ms 的写盘开销。跨重启丢掉已清除的冷却只会让
        # 账号多休息一会儿（下次选路仍会重新判定），不值得同步阻塞。
        self._schedule_debounced_save()

    def clear_all_cooldowns(self) -> None:
        """清除全部账号的所有模型 429 锁定。"""
        with self._get_stats_lock():
            for stats in self._stats.values():
                stats.clear_cooldown()
            self._bump_version()
        logger.info("已清除全部账号冷却状态")
        self.save_state()

    def add_account(self, account_id: str) -> None:
        with self._get_stats_lock():
            if account_id not in self._stats:
                self._stats[account_id] = AccountStats(account_id=account_id)
                self._bump_version()
        self.save_state()

    def remove_account(self, account_id: str) -> None:
        with self._get_stats_lock():
            if self._stats.pop(account_id, None) is not None:
                self._bump_version()
        self.save_state()

    def cleanup_ghost_accounts(self) -> list[str]:
        """清理已从 AccountStore 中删除但仍残留在 rotator_state 中的幽灵账号。"""
        existing_ids = {a.id for a in self._store.list_accounts()}
        with self._get_stats_lock():
            ghost_ids = [acc_id for acc_id in self._stats if acc_id not in existing_ids]
            for gid in ghost_ids:
                self._stats.pop(gid, None)
            if ghost_ids:
                self._bump_version()
        if ghost_ids:
            logger.info(
                "清理已删除账号残留状态: count=%d, ids=%s", len(ghost_ids), ghost_ids
            )
            self.save_state()
        return ghost_ids


_rotator: AccountRotator | None = None


def init_rotator(account_store: AccountStore) -> AccountRotator:
    global _rotator
    _rotator = AccountRotator(account_store)
    return _rotator
