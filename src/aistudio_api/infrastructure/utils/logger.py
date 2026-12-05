"""Unified logging subsystem and request dump instrumentation.

Provides standardized log formatting, dynamic log level adjustments,
and full-payload request dumping controlled via the DEBUG environment
variable or web configuration.

Additionally mirrors every log record into an in-memory ring buffer so the
web console can expose runtime logs (including upstream errors) via
``GET /api/logs`` — the operator should never face an "empty reply with
no clue" situation again. New entries are also broadcast to registered
subscribers so the web panel can stream them live via
``GET /api/logs/stream`` (Server-Sent Events).
"""

from __future__ import annotations

import base64
import codecs
import contextlib
import json
import logging
import math
import os
import re
import shutil
import stat
import sys
import threading
import time
from collections import deque
from collections.abc import Callable, Iterator
from datetime import UTC, datetime
from pathlib import Path
from typing import BinaryIO
from uuid import uuid4

from aistudio_api.infrastructure.utils.common import (
    atomic_write_json,
    atomic_write_text,
    sync_directory,
)
from aistudio_api.infrastructure.utils.redaction import redact_record, redact_text

# ---------------------------------------------------------------------------
# 内存日志环形缓冲（供 Web 面板 /api/logs 查询运行日志与报错）
# ---------------------------------------------------------------------------

_LOG_RING_CAPACITY = 2000
_LEVEL_ORDER: dict[str, int] = {
    "DEBUG": 10,
    "INFO": 20,
    "WARNING": 30,
    "ERROR": 40,
    "CRITICAL": 50,
}

_log_ring: deque[dict[str, object]] = deque(maxlen=_LOG_RING_CAPACITY)
# 保护环形缓冲的并发访问：日志可能在任意线程产生（FastAPI 线程池、WAA
# daemon 线程等），而面板查询/SSE 快照在事件循环线程读取。deque 在迭代
# 期间被其他线程 append 会抛 RuntimeError，必须用锁串行化读写。
_log_ring_lock = threading.Lock()
# Both appends and clears advance the local ring position; neither resets it.
_log_seq = 0
_ring_instance = uuid4().hex


def log_ring_id() -> str:
    # Distinguish restarts and forked workers; their positions are unrelated.
    return f"{_ring_instance}:{os.getpid()}"


class RingBufferHandler(logging.Handler):
    """把日志记录同步镜像进内存环形缓冲，供面板实时查看。"""

    def emit(self, record: logging.LogRecord) -> None:
        try:
            # 记录级脱敏只做一次（见 redaction.redact_record）：本条记录
            # 无论先落到控制台、文件还是内存环，后到的落点都直接复用。
            redact_record(record)
            message = record.getMessage()
            if record.exc_info:
                exc_text = self._format_exc_tail(record)
                if exc_text:
                    # 异常尾文本首次进入（getMessage 不会包含它），单独脱敏；
                    # 主消息在首行已脱敏，不做第二遍全量扫描。
                    message = f"{message}\n{redact_text(exc_text)}"
            # 进环形缓冲前截断（L7）：开启 dump 时单条转储约 8KB，日志环
            # 容量固定且逐条 SSE 广播，超长消息会成倍放大内存占用与广播
            # 流量；截断到 2KB 保留头部足以定位问题。
            if len(message) > 2048:
                message = message[:2048] + f"\n...[已截断，原长 {len(message)} 字符]"
            entry: dict[str, object] = {
                "ts": datetime.now().strftime("%Y-%m-%d %H:%M:%S"),
                "ts_ms": int(record.created * 1000),
                "level": record.levelname,
                "name": record.name,
                "message": message,
                # 上下文由 redact_record 一次性写入记录（见其文档），这里直接读。
                **{
                    key: getattr(record, key, "system" if key == "category" else "")
                    for key in (
                        "request_id",
                        "category",
                        "model",
                        "account_id",
                        "stage",
                    )
                },
            }
            sig_meta = getattr(record, "sig_meta", None)
            if isinstance(sig_meta, dict):
                entry["sig_meta"] = sig_meta
            _append_log_entry(entry)
        except Exception:
            self.handleError(record)

    @staticmethod
    def _format_exc_tail(record: logging.LogRecord) -> str:
        import traceback

        exc = record.exc_info[1] if record.exc_info else None
        if exc is None:
            return ""
        try:
            return "".join(traceback.format_exception(exc, limit=4)).strip()
        except Exception:
            return ""


def get_recent_logs(
    *,
    min_level: str = "INFO",
    limit: int = 300,
    search: str | None = None,
    order: str = "desc",
    category: str = "all",
    request_id: str = "",
    model: str = "",
    account_id: str = "",
) -> list[dict[str, object]]:
    """读取环形缓冲中的最近日志，支持级别过滤与关键字检索。

    ``order='desc'`` 时最新日志排在最前（面板默认），``asc`` 按时间正序。
    """
    # 锁内快照：避免迭代期间其他线程 append 触发
    # "deque mutated during iteration" RuntimeError
    with _log_ring_lock:
        snapshot = list(_log_ring)
    return select_recent_logs(
        snapshot,
        min_level=min_level,
        limit=limit,
        search=search,
        order=order,
        category=category,
        request_id=request_id,
        model=model,
        account_id=account_id,
    )


def select_recent_logs(
    snapshot: list[dict[str, object]],
    *,
    min_level: str,
    limit: int,
    search: str | None,
    order: str,
    category: str,
    request_id: str,
    model: str,
    account_id: str,
) -> list[dict[str, object]]:
    """Select a window from a ring copy without holding the producer lock."""
    # 面板请求传入正整数：从最新条目起筛选，收满就不再检查更早的日志。
    bounded = type(limit) is int and limit > 0
    matched: list[dict[str, object]] = []
    for entry in reversed(snapshot) if bounded else snapshot:
        if not matches_log_entry(
            entry,
            min_level=min_level,
            search=search or "",
            category=category,
            request_id=request_id,
            model=model,
            account_id=account_id,
        ):
            continue
        matched.append(entry)
        if bounded and len(matched) == limit:
            break
    ascending = str(order).strip().lower() == "asc"
    if bounded:
        if ascending:
            matched.reverse()
        return matched
    # 直接调用的非常规 limit 保持原切片语义，包括 asc 的 [-0:] 和类型错误。
    if ascending:
        return matched[-limit:]
    return list(reversed(matched))[:limit]


def matches_log_entry(
    entry: dict[str, object],
    *,
    min_level: str = "INFO",
    search: str = "",
    category: str = "all",
    request_id: str = "",
    model: str = "",
    account_id: str = "",
) -> bool:
    if not passes_min_level(str(entry.get("level", "INFO")), min_level):
        return False
    if category == "thought_signature":
        if entry.get("name") != "aistudio.thought_signature":
            return False
    elif (
        category in ("model", "system") and entry.get("category", "system") != category
    ):
        return False
    if request_id and entry.get("request_id") != request_id:
        return False
    if account_id and entry.get("account_id") != account_id:
        return False
    if model and str(entry.get("model", "")).removeprefix(
        "models/"
    ) != model.removeprefix("models/"):
        return False
    return (
        not search
        or search.strip().lower()
        in " ".join(str(value) for value in entry.values()).lower()
    )


def clear_recent_logs() -> int:
    """清空内存日志缓冲，返回清空前条数。"""
    return clear_recent_logs_at_position()[0]


def clear_recent_logs_at_position() -> tuple[int, int]:
    """Return the removed count and the exact boundary, in the same critical section."""
    global _log_seq
    with _log_ring_lock:
        count = len(_log_ring)
        _log_ring.clear()
        _log_seq += 1
        return count, _log_seq


def get_log_buffer_stats(*, with_cursor: bool = False) -> dict[str, int]:
    """返回日志环形缓冲的容量与当前条数。"""
    with _log_ring_lock:
        stats = {"capacity": _LOG_RING_CAPACITY, "size": len(_log_ring)}
        if with_cursor:
            stats["ring_seq"] = _log_seq
        return stats


# ---------------------------------------------------------------------------
# 日志实时订阅（供 Web 面板 /api/logs/stream SSE 增量推送）
# ---------------------------------------------------------------------------

_LogSubscriber = Callable[[dict[str, object]], None]
_AppendSubscriber = Callable[[int, dict[str, object]], None]
_log_subscribers: dict[int, _AppendSubscriber] = {}
_log_subscriber_lock = threading.Lock()
_log_subscriber_seq = 0


def subscribe_log_entries(callback: _LogSubscriber) -> int:
    """注册实时日志订阅回调，返回可用于取消的订阅句柄。

    回调会在产生日志的线程中被同步调用，订阅方需自行保证线程安全
    （例如通过 ``loop.call_soon_threadsafe`` 把条目投递到自己的事件循环）。
    """
    return _subscribe_log_appends(lambda _seq, entry: callback(entry))


def _subscribe_log_appends(callback: _AppendSubscriber) -> int:
    global _log_subscriber_seq
    with _log_subscriber_lock:
        _log_subscriber_seq += 1
        handle: int = _log_subscriber_seq
        _log_subscribers[handle] = callback
    return handle


def unsubscribe_log_entries(handle: int) -> None:
    """按句柄取消实时日志订阅（句柄不存在时静默忽略）。"""
    with _log_subscriber_lock:
        _log_subscribers.pop(handle, None)


def get_log_subscriber_count() -> int:
    """返回当前活跃的实时日志订阅连接数。"""
    with _log_subscriber_lock:
        return len(_log_subscribers)


class LogStreamSubscription:
    """Deliver only appends after this subscription's snapshot, even if callbacks lag."""

    def __init__(self, callback: _AppendSubscriber) -> None:
        self._watermark: int | None = None

        def forward(seq: int, entry: dict[str, object]) -> None:
            watermark = self._watermark
            if watermark is not None and seq > watermark:
                callback(seq, entry)

        self._handle = _subscribe_log_appends(forward)

    def take_snapshot(self) -> tuple[list[dict[str, object]], int]:
        with _log_ring_lock:
            if self._watermark is not None:
                raise RuntimeError("log stream snapshot already taken")
            snapshot = list(_log_ring)
            # Set before the next append can acquire the lock. Earlier appends
            # belong exclusively to history, even if not in the visible window.
            self._watermark = _log_seq
            return snapshot, _log_seq

    def close(self) -> None:
        unsubscribe_log_entries(self._handle)


def _append_log_entry(entry: dict[str, object]) -> None:
    """Stamp the append under the ring lock, then broadcast outside it."""
    global _log_seq
    with _log_ring_lock:
        _log_ring.append(entry)
        _log_seq += 1
        seq = _log_seq
    if not _log_subscribers:
        return
    with _log_subscriber_lock:
        callbacks = tuple(_log_subscribers.values())
    for callback in callbacks:
        with contextlib.suppress(Exception):
            # 订阅方异常绝不影响日志主链路，也不影响其他订阅者
            callback(seq, entry)


def passes_min_level(level_name: str, min_level: str = "INFO") -> bool:
    """判断日志级别是否不低于给定最低级别（供查询与流式推送共用）。"""
    level_no = _LEVEL_ORDER.get(str(level_name).strip().upper())
    min_no = _LEVEL_ORDER.get(str(min_level).strip().upper(), logging.INFO)
    if level_no is None:
        level_no = logging.INFO
    return level_no >= min_no


_UNIFIED_LOG_FORMAT = "%(asctime)s [%(levelname)s] [%(name)s] %(message)s"
_UNIFIED_DATE_FORMAT = "%Y-%m-%d %H:%M:%S"

# ANSI Color codes for TTY output
_COLORS = {
    "DEBUG": "\033[36m",  # Cyan
    "INFO": "\033[32m",  # Green
    "WARNING": "\033[33m",  # Yellow
    "ERROR": "\033[31m",  # Red
    "CRITICAL": "\033[1;31m",  # Bold Red
}
_RESET = "\033[0m"


class UnifiedFormatter(logging.Formatter):
    """Unified formatter supporting optional ANSI colors on TTY streams."""

    def __init__(self, use_color: bool | None = None) -> None:
        super().__init__(fmt=_UNIFIED_LOG_FORMAT, datefmt=_UNIFIED_DATE_FORMAT)
        if use_color is None:
            use_color = hasattr(sys.stderr, "isatty") and sys.stderr.isatty()
        self.use_color = use_color

    def format(self, record: logging.LogRecord) -> str:
        redact_record(record)
        orig_levelname = record.levelname
        if self.use_color and record.levelname in _COLORS:
            color = _COLORS[record.levelname]
            record.levelname = f"{color}{record.levelname}{_RESET}"
        else:
            record.levelname = record.levelname

        try:
            return super().format(record)
        finally:
            record.levelname = orig_levelname


_root_handler: logging.Handler | None = None
_ring_handler: RingBufferHandler | None = None
# 记录本函数在第三方 logger 上装过哪些 handler：setup_logging 可被重复调用
# （测试/配置热更新），原先用 handlers.clear() 一把清空，会把 log_files 的
# 队列 handler 一并清掉——只所以今天不出问题，纯粹因为 app.py 的
# import 期 setup_logging 恰好早于 lifespan 的 start_file_logging。改成只
# 摘自己装过的，顺序就无关了。
_installed_on: dict[str, list[logging.Handler]] = {}
_current_level: str = "INFO"
_dump_requests_override: bool | None = None
_dump_to_file_override: bool | None = None
_dump_dir_override: str | None = None


def is_dump_to_file_enabled() -> bool:
    """检查是否启用将请求与响应转储至本地文件。

    优先级：
    1. 运行时动态配置 (_dump_to_file_override)
    2. 环境变量 AISTUDIO_DUMP_FILE / AISTUDIO_DUMP_TO_FILE
    3. config.yaml 中 logging.dump_to_file
    控制台与文件转储独立配置。
    """
    global _dump_to_file_override
    if _dump_to_file_override is not None:
        return _dump_to_file_override

    for name in ("AISTUDIO_DUMP_FILE", "AISTUDIO_DUMP_TO_FILE"):
        val = os.getenv(name)
        if val is not None:
            return val.strip().lower() in ("1", "true", "yes", "on", "dump", "y", "t")

    from aistudio_api.config import settings

    if getattr(settings, "dump_to_file", False):
        return True

    try:
        from aistudio_api.infrastructure.gateway.model_defaults import (
            get_configured_logging_settings,
        )

        cfg = get_configured_logging_settings()
        return bool(cfg.get("dump_to_file", False))
    except Exception:
        return False


def set_dump_to_file(enabled: bool | None) -> None:
    """动态设置是否将转储数据持久化为文件；传 None 清除运行时覆盖。"""
    global _dump_to_file_override
    _dump_to_file_override = enabled
    if enabled is not None:
        from aistudio_api.config import settings

        settings.dump_to_file = enabled


def get_dump_dir() -> Path:
    """获取或创建请求转储文件存放目录。"""
    global _dump_dir_override

    def resolve_directory(value: str | Path) -> Path:
        path = Path(value)
        if not path.is_absolute():
            from aistudio_api.config import resolve_data_dir

            path = resolve_data_dir() / path
        path.mkdir(parents=True, exist_ok=True)
        return path

    if _dump_dir_override:
        return resolve_directory(_dump_dir_override)

    val = os.getenv("AISTUDIO_DUMP_DIR")
    if val and val.strip():
        return resolve_directory(val.strip())

    try:
        from aistudio_api.infrastructure.gateway.model_defaults import (
            get_configured_logging_settings,
        )

        cfg = get_configured_logging_settings()
        custom_dir = str(cfg.get("dump_dir") or "").strip()
        if custom_dir:
            from aistudio_api.config import resolve_data_dir

            p = Path(custom_dir)
            if not p.is_absolute():
                p = resolve_data_dir() / p
            p.mkdir(parents=True, exist_ok=True)
            return p
    except Exception:
        pass

    from aistudio_api.config import settings

    cfg_dir = getattr(settings, "dump_dir", None)
    if cfg_dir and str(cfg_dir).strip():
        return resolve_directory(str(cfg_dir).strip())

    from aistudio_api.config import resolve_data_dir

    default_dir = resolve_data_dir() / "dumps"
    default_dir.mkdir(parents=True, exist_ok=True)
    return default_dir


def set_dump_dir(dump_dir: str | Path | None) -> None:
    """动态设置转储文件存放目录。"""
    global _dump_dir_override
    _dump_dir_override = str(dump_dir) if dump_dir is not None else None
    if dump_dir is not None:
        from aistudio_api.config import settings

        settings.dump_dir = str(dump_dir)


def is_debug_env_active() -> bool:
    """检查是否通过 DEBUG / AISTUDIO_DEBUG 环境变量显式启用了请求转储。

    注意：此环境变量专用于触发请求信息 Dump，绝不作为显示 DEBUG 级别日志的依据。
    """
    for name in ("DEBUG", "AISTUDIO_DEBUG", "AISTUDIO_DUMP_REQUESTS"):
        val = os.getenv(name)
        if val is not None and val.strip().lower() in (
            "1",
            "true",
            "yes",
            "on",
            "dump",
            "y",
            "t",
        ):
            return True
    return False


def is_dump_requests_enabled() -> bool:
    """判断当前是否开启了请求信息转储 (Dump) 功能。

    优先级：
    1. 运行时动态配置 (_dump_requests_override)
    2. DEBUG / AISTUDIO_DEBUG 环境变量
    3. config.yaml 中 logging.dump_requests 配置
    """
    global _dump_requests_override
    if _dump_requests_override is not None:
        return _dump_requests_override

    if is_debug_env_active():
        return True

    from aistudio_api.config import settings

    if getattr(settings, "dump_requests", False):
        return True

    try:
        from aistudio_api.infrastructure.gateway.model_defaults import (
            get_configured_logging_settings,
        )

        cfg = get_configured_logging_settings()
        return bool(cfg.get("dump_requests", False))
    except Exception:
        return False


def set_dump_requests(enabled: bool | None) -> None:
    """动态更新请求转储开关；传 None 清除运行时覆盖，恢复 env/config 优先级。"""
    global _dump_requests_override
    _dump_requests_override = enabled
    if enabled is not None:
        from aistudio_api.config import settings

        settings.dump_requests = enabled


def get_log_level() -> str:
    """获取当前全局配置的日志级别名称 (如 'INFO', 'DEBUG')。"""
    return _current_level


def set_log_level(level: str | int) -> None:
    """动态设置全局与 aistudio 系列日志器的日志级别。"""
    global _current_level
    if isinstance(level, int):
        level_name = logging.getLevelName(level)
    else:
        level_name = str(level).strip().upper()

    numeric_level = getattr(logging, level_name, logging.INFO)
    _current_level = level_name

    root = logging.getLogger()
    root.setLevel(numeric_level)

    aistudio_logger = logging.getLogger("aistudio")
    aistudio_logger.setLevel(numeric_level)

    # 同步更新已挂载的 handler 级别
    if _root_handler:
        _root_handler.setLevel(numeric_level)
    if _ring_handler:
        _ring_handler.setLevel(numeric_level)

    for logger_name in ("uvicorn", "uvicorn.error", "uvicorn.access"):
        logging.getLogger(logger_name).setLevel(numeric_level)

    # 非 DEBUG 模式下静默外部 HTTP 客户端的冗余网络日志
    httpx_level = logging.DEBUG if level_name == "DEBUG" else logging.WARNING
    for logger_name in ("httpx", "httpcore"):
        logging.getLogger(logger_name).setLevel(httpx_level)


def setup_logging(level: str | int = "INFO") -> None:
    """初始化全局日志系统并统一所有子系统的格式与输出。"""
    global _root_handler, _ring_handler
    formatter = UnifiedFormatter()

    if _root_handler is None:
        # 强制 UTF-8 输出，避免 cp936 等 locale 下中文/emoji 触发
        # UnicodeEncodeError 刷屏。
        stderr = sys.stderr
        if hasattr(stderr, "reconfigure"):
            with contextlib.suppress(Exception):
                stderr.reconfigure(encoding="utf-8")  # type: ignore[union-attr]
        _root_handler = logging.StreamHandler(stderr)
        _root_handler.setFormatter(formatter)
        root = logging.getLogger()
        root.handlers.clear()
        root.addHandler(_root_handler)
    else:
        _root_handler.setFormatter(formatter)

    # 内存环形缓冲镜像：供 Web 面板 /api/logs 查询运行日志
    if _ring_handler is None:
        _ring_handler = RingBufferHandler()
        root = logging.getLogger()
        if _ring_handler not in root.handlers:
            root.addHandler(_ring_handler)
    else:
        _ring_handler.setFormatter(formatter)

    # 将 uvicorn 与 httpx 的日志器也接入统一格式
    for logger_name in (
        "uvicorn",
        "uvicorn.error",
        "uvicorn.access",
        "httpx",
        "httpcore",
    ):
        lgr = logging.getLogger(logger_name)
        ours = _installed_on.setdefault(logger_name, [])
        # 只移除本函数此前装上的 handler，保留 log_files 的队列 handler。
        for handler in ours:
            lgr.removeHandler(handler)
        ours.clear()
        installed: list[logging.Handler] = []
        if _root_handler is not None:
            lgr.addHandler(_root_handler)
            installed.append(_root_handler)
        # 同时也挂环形缓冲 handler，让上游/uvicorn 错误能进 /api/logs。
        # 这些 logger 的 propagate 关闭，仅靠 root 无法镜像到 ring。
        if _ring_handler is not None:
            lgr.addHandler(_ring_handler)
            installed.append(_ring_handler)
        ours.extend(installed)
        lgr.propagate = False

    set_log_level(level)


def get_logger(name: str = "aistudio") -> logging.Logger:
    """获取遵循统一命名空间的日志器实例。"""
    if not name.startswith("aistudio.") and name != "aistudio":
        full_name = f"aistudio.{name}"
    else:
        full_name = name
    return logging.getLogger(full_name)


dump_logger = get_logger("dump")

# 敏感键名匹配：按非字母数字边界切词后整体比对，避免子串误伤。
# 旧实现用无边界正则，把 max_tokens / total_tokens / cached_tokens /
# promptTokenCount / token_count / author / session_id / ticket 之外的
# 大量无关字段一并打成 "***"，导致 dump 里 token 计量与参数上限失真。
_STRONG_SENSITIVE_SEGMENTS = frozenset(
    {
        "authorization",
        "cookie",
        "password",
        "passwd",
        "secret",
        "credential",
        "credentials",
        "proof",
        "ticket",
        "sapisid",
        "apisid",
        "sapisidhash",
        # Google 会话 Cookie 名（__Secure-1PSIDTS 等），dump 里若以键名出现同样属于凭据
        "psid",
        "psidts",
        "osid",
        "hsid",
        "ssid",
        # Google 会话 Cookie 的变体与复数形式（__Secure-3PAPISID、X-Google-Cookies）
        "papisid",
        "sid",
        "sidcc",
        "cookies",
    }
)
# 这些词过于常见（key=分页键、token=计量、auth=作者等），只有出现在
# 键名末尾（api_key / x-goog-api-key / token / auth）才视为凭据。
_WEAK_SENSITIVE_SEGMENTS = frozenset({"key", "keys", "token", "auth", "session"})

_SEGMENT_SPLIT_RE = re.compile(r"[^a-z0-9]+")
# camelCase / PascalCase 边界：refreshToken -> refresh Token，APIKey -> API Key
_CAMEL_BOUNDARY_RE = re.compile(r"(?<=[a-z0-9])(?=[A-Z])|(?<=[A-Z])(?=[A-Z][a-z])")


def _key_segments(key: str) -> list[str]:
    """把键名切成小写词段（api_key / api-key / refreshToken / APIKey 均可切）。"""
    spaced = _CAMEL_BOUNDARY_RE.sub(" ", key.strip())
    return [seg for seg in _SEGMENT_SPLIT_RE.split(spaced.lower()) if seg]


def _is_sensitive_key(key: str) -> bool:
    """判断键名是否代表凭据类字段。"""
    segments = _key_segments(key)
    if not segments:
        return False
    # 强段（cookie/password/secret/... 与 Google 会话 Cookie 名）命中即凭据，
    # 不受分页豁免影响：否则 pagePassword / page_cookie 这类键会把真实凭据
    # 原样写进 dump。
    if any(seg in _STRONG_SENSITIVE_SEGMENTS for seg in segments):
        return True
    # nextPageToken / pageToken 是分页游标，不是凭据；脱敏只会干扰排查。
    # 该豁免只对弱规则（末段 key/token/auth/session）生效。
    if "page" in segments:
        return False
    return segments[-1] in _WEAK_SENSITIVE_SEGMENTS


def _mask_sensitive_value(key: str, val: str) -> str:
    """对敏感字段值做固定掩码，绝不保留任何原始前缀。"""
    if not val:
        return "***"
    from urllib.parse import unquote

    if _is_sensitive_key(unquote(key)):
        return "***"
    return val


def _mask_url(url: str) -> str:
    """脱敏 URL 查询串中的敏感参数（如 ?key=<管理密码>）。"""
    url = redact_text(url)
    if "?" not in url:
        return url
    base, _, query = url.partition("?")
    parts: list[str] = []
    for pair in query.split("&"):
        name, sep, value = pair.partition("=")
        parts.append(f"{name}{sep}{_mask_sensitive_value(name, value)}")
    return f"{base}?{'&'.join(parts)}"


def _mask_headers(h: dict[str, str] | None) -> dict[str, str]:
    if not h:
        return {}
    return {k: _mask_sensitive_value(k, str(v)) for k, v in h.items()}


def _mask_query_params(qp: dict[str, str] | None) -> dict[str, str]:
    if not qp:
        return {}
    return {k: _mask_sensitive_value(k, str(v)) for k, v in qp.items()}


def _mask_json_value(value: object) -> object:
    """递归脱敏 JSON 结构：键名命中敏感词的值整体替换为 '***'。

    用于请求/响应体，避免 Authorization/Cookie/API Key 等凭据随 Dump
    落到控制台、内存环形缓冲（/api/logs、SSE）或磁盘文件。
    """
    # Request history repeats the same fields in its events and attempts.
    # Remember only a bounded number of decisions for this document.
    return _mask_json_tree(value, {})


def _mask_json_tree(value: object, masks: dict[str, bool]) -> object:
    if isinstance(value, dict):
        result: dict[str, object] = {}
        for key, entry in value.items():
            name = str(key)
            hidden = masks.get(name)
            if hidden is None:
                hidden = _is_sensitive_key(name) or name.lower() == "yaml_content"
                if len(masks) < 128:
                    masks[name] = hidden
            result[name] = "***" if hidden else _mask_json_tree(entry, masks)
        return result
    if isinstance(value, list):
        return [_mask_json_tree(entry, masks) for entry in value]
    if isinstance(value, str):
        return redact_text(value)
    if isinstance(value, float) and not math.isfinite(value):
        return None
    return value


def _client_dump_chunks(
    record: dict[str, object], source: BinaryIO, encoding: str
) -> Iterator[str]:
    """Write the client body as a JSON string without copying the whole request."""
    # The caller appends client_request last and leaves its body out of record.
    header = json.dumps(record, ensure_ascii=False, separators=(",", ":"))
    yield header[:-2] + ',"body":"'
    source.seek(0)
    # Multiples of three avoid Base64 padding between chunks.
    chunks = iter(lambda: source.read(48 * 1024), b"")
    if encoding == "base64":
        for chunk in chunks:
            yield base64.b64encode(chunk).decode("ascii")
    else:
        decoder = codecs.getincrementaldecoder("utf-8")()
        for chunk in chunks:
            yield json.dumps(decoder.decode(chunk), ensure_ascii=False)[1:-1]
        yield json.dumps(decoder.decode(b"", final=True), ensure_ascii=False)[1:-1]
    yield '"}}'


def dump_request_exchange(
    *,
    req_id: str,
    method: str,
    url: str,
    client: str,
    headers: dict[str, str],
    query_params: dict[str, str],
    body_text: str | None,
    status_code: int,
    elapsed_ms: float,
    response_headers: dict[str, str] | None = None,
    response_text: str | None = None,
    is_stream: bool = False,
    model: str | None = None,
    account_id: str | None = None,
    auth_user: str | None = None,
    token_usage: dict[str, object] | None = None,
    finish_reason: str | None = None,
    error_detail: str | None = None,
    stream_complete: bool = False,
    console: bool = True,
    request_body_truncated: bool = False,
    response_body_truncated: bool = False,
    client_request: dict[str, object] | None = None,
    client_body_file: BinaryIO | None = None,
) -> None:
    """转储单次完整请求与响应详细信息。"""
    timestamp = time.strftime("%Y-%m-%d %H:%M:%S")

    safe_headers = _mask_headers(headers)
    safe_query_params = _mask_query_params(query_params)
    safe_url = _mask_url(url)

    # 解析 + 脱敏：请求/响应体都可能携带凭据，不能直接打印/落盘原文。
    def _parse_and_mask(text: str | None) -> object | None:
        if not text:
            return None
        try:
            return _mask_json_value(json.loads(text))
        except Exception:
            return "(non-JSON payload omitted)"

    parsed_body = None if request_body_truncated else _parse_and_mask(body_text)
    parsed_resp = (
        None if is_stream or response_body_truncated else _parse_and_mask(response_text)
    )

    safe_resp_headers = _mask_headers(response_headers)
    dump_file_path: Path | None = None
    if is_dump_to_file_enabled():
        try:
            dump_folder = get_dump_dir()
            clean_id = re.sub(r"[^\w\-.]", "_", req_id)
            dump_file_path = dump_folder / f"{clean_id}.json"

            # Legacy views and console remain redacted. The opt-in client
            # capture separately preserves the original body for diagnostics.
            def _masked_text(text: str | None, parsed: object | None) -> str | None:
                if not text:
                    return None
                if isinstance(parsed, (dict, list)):
                    return json.dumps(parsed, ensure_ascii=False)
                return "(non-JSON payload omitted)"

            safe_body_text = _masked_text(body_text, parsed_body)
            safe_resp_text = _masked_text(response_text, parsed_resp)

            record_data = {
                "req_id": req_id,
                "timestamp": timestamp,
                "iso_timestamp": datetime.now(UTC).strftime("%Y-%m-%dT%H:%M:%SZ"),
                "method": method,
                "url": safe_url,
                "client": client,
                "model": model,
                "account_id": account_id,
                "auth_user": auth_user,
                "headers": safe_headers,
                "safe_headers": safe_headers,
                "query_params": safe_query_params,
                "safe_query_params": safe_query_params,
                "body": parsed_body,
                "raw_body": safe_body_text,
                "request_body_truncated": request_body_truncated,
                "status_code": status_code,
                "elapsed_ms": elapsed_ms,
                "is_stream": is_stream,
                "stream_complete": stream_complete,
                "response_headers": safe_resp_headers,
                "safe_response_headers": safe_resp_headers,
                "response_body": parsed_resp,
                "raw_response_body": safe_resp_text,
                "response_body_truncated": response_body_truncated,
                "token_usage": token_usage,
                "finish_reason": finish_reason,
                "error_detail": redact_text(error_detail or ""),
            }
            latest_file = dump_folder / "latest_request.json"
            if client_request is not None:
                record_data["client_request"] = client_request
            if client_body_file is not None and client_request is not None:
                client_request.pop("body", None)
                encoding = "utf-8"
                try:
                    atomic_write_text(
                        dump_file_path,
                        _client_dump_chunks(record_data, client_body_file, encoding),
                        private=True,
                    )
                except UnicodeDecodeError:
                    encoding = "base64"
                    client_request["body_encoding"] = encoding
                    atomic_write_text(
                        dump_file_path,
                        _client_dump_chunks(record_data, client_body_file, encoding),
                        private=True,
                    )
            else:
                atomic_write_json(dump_file_path, record_data, private=True)
            _publish_latest_dump(dump_file_path, latest_file)
            _prune_dumps(dump_folder)
        except Exception as e:
            dump_logger.warning("请求文件转储失败: %s", e)

    if not console:
        return

    def _console_body(parsed: object, original: str | None, empty: str) -> str:
        if parsed is None:
            return empty
        preview = json.dumps(parsed, ensure_ascii=False, indent=2)
        if len(preview) > 4000:
            return (
                preview[:4000] + f"\n... [truncated, total {len(original or '')} chars]"
            )
        return preview

    pretty_body = (
        "(请求体超过转储上限，已省略)"
        if request_body_truncated
        else _console_body(parsed_body, body_text, "(空请求体)")
    )
    if is_stream:
        pretty_resp = f"(流式响应{'已结束' if stream_complete else '已开始'}，耗时 {elapsed_ms:.1f}ms；正文不转储)"
    elif response_body_truncated:
        pretty_resp = "(响应体超过转储上限，已省略)"
    else:
        pretty_resp = _console_body(parsed_resp, response_text, "(空响应体)")
    header_lines = "\n".join(f"    {k}: {v}" for k, v in safe_headers.items())
    resp_header_lines = ""
    if response_headers:
        resp_header_lines = (
            "响应头:\n"
            + "\n".join(f"    {k}: {v}" for k, v in safe_resp_headers.items())
            + "\n"
        )
    file_line = f"转储文件:     {dump_file_path}\n" if dump_file_path else ""
    model_line = f"目标模型:     {model}\n" if model else ""
    acc_line = (
        f"调度账号:     {account_id} (u/{auth_user or '0'})\n" if account_id else ""
    )
    usage_line = (
        f"Token统计:    {json.dumps(token_usage, ensure_ascii=False)}\n"
        if token_usage
        else ""
    )
    finish_line = f"结束原因:     {finish_reason}\n" if finish_reason else ""
    error_line = f"错误详情:     {error_detail}\n" if error_detail else ""
    dump_msg = (
        f"\n==================== [请求报文转储: {req_id}] ====================\n"
        f"记录时间:     {timestamp}\n"
        f"客户端:       {client}\n"
        f"请求接口:     {method} {safe_url}\n"
        f"{model_line}"
        f"{acc_line}"
        f"{file_line}"
        f"查询参数:     {safe_query_params if safe_query_params else '(无)'}\n"
        f"请求头:\n{header_lines}\n"
        f"请求体:\n{pretty_body}\n"
        f"-------------------- [响应报文转储: {req_id}] --------------------\n"
        f"响应状态:     HTTP {status_code}\n"
        f"处理耗时:     {elapsed_ms:.2f} ms\n"
        f"{usage_line}"
        f"{finish_line}"
        f"{error_line}"
        f"{resp_header_lines}"
        f"响应内容:\n{pretty_resp}\n"
        f"==================== [转储结束: {req_id}] ===================="
    )

    dump_logger.info(dump_msg)


_last_dump_cleanup = 0.0
_dump_cleanup_lock = threading.Lock()


def _publish_latest_dump(source: Path, latest: Path) -> None:
    staged = latest.with_suffix(f".tmp.{os.getpid()}_{time.time_ns()}")
    try:
        try:
            staged.hardlink_to(source)
        except OSError:
            # Some mounted filesystems lack hard links. Preserve the archived
            # bytes with a bounded copy, including the original file's privacy.
            staged.touch(mode=0o600, exist_ok=False)
            with source.open("rb") as original, staged.open("wb") as output:
                shutil.copyfileobj(original, output, length=128 * 1024)
                output.flush()
                os.fsync(output.fileno())
        with _dump_cleanup_lock:
            staged.replace(latest)
        sync_directory(latest.parent)
    finally:
        with contextlib.suppress(OSError):
            staged.unlink(missing_ok=True)


def _prune_dumps(folder: Path) -> None:
    """Bound debug payload retention by age, file count, and total disk use."""
    global _last_dump_cleanup
    with _dump_cleanup_lock:
        now = time.time()
        if now - _last_dump_cleanup < 60:
            return
        _last_dump_cleanup = now
        from aistudio_api.config import settings

        # 上游交换快照使用独立的保留策略。
        latest = folder / "latest_request.json"
        files: list[tuple[Path, os.stat_result]] = []
        for path in [latest, *folder.glob("req_*.json")]:
            if path.name.endswith((".upstream.json", ".upstream.ok.json")):
                continue
            try:
                info = path.stat(follow_symlinks=False)
            except OSError:
                continue
            if stat.S_ISREG(info.st_mode):
                files.append((path, info))

        cutoff = now - settings.dump_max_age_days * 86400
        total = count = 0
        counted_links: set[tuple[int, int]] = set()
        for path, info in sorted(
            files, key=lambda entry: entry[1].st_mtime_ns, reverse=True
        ):
            expired = info.st_mtime < cutoff
            if path != latest and not expired:
                count += 1
            link = (
                (info.st_dev, info.st_ino)
                if info.st_ino and info.st_nlink > 1
                else None
            )
            size = 0 if link in counted_links else info.st_size
            if (
                expired
                or (path != latest and count > settings.dump_max_files)
                or total + size > settings.dump_max_total_bytes
            ):
                with contextlib.suppress(OSError):
                    path.unlink(missing_ok=True)
            else:
                total += size
                if link is not None:
                    counted_links.add(link)
