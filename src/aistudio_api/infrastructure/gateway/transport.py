"""Direct HTTP streaming and non-streaming transport layer.

Provides high-performance, browserless HTTP communication with Google AI Studio
using connection pooling and chunk streaming.
"""

from __future__ import annotations

import asyncio
import contextlib
import contextvars
import inspect
import io
import math
import os
import re
import socket
import ssl
import struct
import time
from collections.abc import AsyncGenerator, AsyncIterator, Iterable
from contextlib import asynccontextmanager
from dataclasses import dataclass, field
from functools import partial
from typing import TypedDict

import anyio
import httpx

from aistudio_api.config import settings
from aistudio_api.domain.errors import (
    RequestMemoryLimitExceeded,
    TransportError,
    UpstreamResponseSizeExceeded,
)
from aistudio_api.infrastructure.account.cookie_parser import (
    apply_set_cookies,
    calculate_sapisid_hash,
    filter_minimal_cookies,
    get_tier_header_value,
    load_cookies_from_auth_file,
)
from aistudio_api.infrastructure.proxy_bridge import (
    resolve_proxy_url_async,
    resolve_proxy_url_cached,
)
from aistudio_api.infrastructure.request_memory import current_request_memory
from aistudio_api.infrastructure.utils.common import (
    drain_finalizer,
    mask_proxy_userinfo,
)
from aistudio_api.infrastructure.utils.logger import get_logger
from aistudio_api.infrastructure.utils.upstream_dump import (
    UpstreamResponseCapture,
    begin_model_exchange,
    is_model_rpc,
    run_upstream_capture_io,
    save_upstream_exchange,
    should_save_exchange,
    want_full_upstream_response,
)

logger = get_logger("transport")

# 非流式响应体读取上限：与流式解析器（stream_parser）的总块上限对齐。
# 足以容纳合法的大体积多模态响应，同时防住异常上游/中间层用巨型错误
# 页按并发数放大内存占用（流式路径的错误样本硬限 64KiB，aread 无界）。
_MAX_NONSTREAM_BODY_BYTES = 64 * 1024 * 1024
_AUX_READ_TIMEOUT = 300.0

__all__ = [
    "HTTPStreamTransport",
    "strip_to_aistudio_fingerprint",
]

# ---------------------------------------------------------------------------
# Firefox 152 真实浏览器线缆形态（waa-signer Go 浏览器模型 + 本地 H2 捕获实测）
# ---------------------------------------------------------------------------
# 真机模型源：waa-signer/internal/aistudio/transport_browser.go 的
# firefoxRequestHeaderOrder（Go 浏览器级传输层复刻，逐头逆向得出）。
# 本地 H2 捕获实证（aistudio-research/09_wire_fidelity.py）：httpx 按传入
# 头序列的顺序发送 HTTP/2 HEADERS 帧，故按此表排序即可对齐真实浏览器的
# 线缆头序。已知的 httpx 栈硬偏差（无法在本层修复，详见
# docs/REQUEST_BEHAVIOR_ALIGNMENT.md 线缆保真审计）：
#   - 伪头顺序 :method/:authority/:scheme/:path ≠ Firefox :method/:path/:authority/:scheme
#   - h2 库强制 cookie 合并置尾（Firefox：cookie 位于 sec-fetch-* 之前）
#   - H2 SETTINGS 帧参数集与窗口更新节奏（Go uTLS 通道已对齐）
_FIREFOX_RPC_HEADER_ORDER: tuple[str, ...] = (
    "user-agent",
    "accept",
    "accept-language",
    "accept-encoding",
    "referer",
    "x-aistudio-g1-tier",
    "x-aistudio-visit-id",
    "x-goog-ext-519733851-bin",
    "x-goog-api-key",
    "x-goog-authuser",
    "authorization",
    "content-type",
    "x-user-agent",
    "content-length",
    "origin",
    "cookie",
    "sec-fetch-dest",
    "sec-fetch-mode",
    "sec-fetch-site",
    "te",
)


def _firefox_accept_encoding() -> str:
    """Firefox 152 的 Accept-Encoding 值，按本机解码能力安全降级。

    真实 Firefox 152 发送 ``gzip, deflate, br, zstd``。上游会按此值压缩响应，
    httpx 必须具备对应解码器（brotli / zstandard）才能解开，否则 RPC 解析
    收到未解码字节。故仅当解码器齐全时广播完整 Firefox 值，否则按能力降级
    （安装 brotli+zstandard 后与浏览器逐字节一致）。
    """
    parts = ["gzip", "deflate"]
    try:
        import brotli  # noqa: F401  # pyright: ignore[reportUnusedImport]

        parts.append("br")
    except ImportError:
        pass
    try:
        import zstandard  # noqa: F401  # pyright: ignore[reportUnusedImport]

        parts.append("zstd")
    except ImportError:
        pass
    return ", ".join(parts)


# 浏览器自行附加、不进入 CORS 预检 access-control-request-headers 的头名
# （Go transport_browser.go browserManagedHeaders 同集）。
_BROWSER_MANAGED_HEADER_NAMES: frozenset[str] = frozenset(
    {
        "user-agent",
        "accept",
        "accept-language",
        "accept-encoding",
        "referer",
        "origin",
        "cookie",
        "content-length",
        "host",
        "upgrade-insecure-requests",
        "sec-fetch-dest",
        "sec-fetch-mode",
        "sec-fetch-site",
        "sec-fetch-user",
        "sec-fetch-storage-access",
        "priority",
        "te",
    }
)


def _firefox_wire_header_list(
    clean_headers: dict[str, str], body_length: int
) -> list[tuple[str, str]]:
    """把白名单头集重建为 Firefox 152 线缆顺序的有序头列表。

    - 顺序严格遵循 ``_FIREFOX_RPC_HEADER_ORDER``（真实浏览器 RPC 形态）；
    - 强制补齐浏览器必带的 ``te: trailers`` 与 Firefox 值的
      ``accept-encoding``（httpx 缺省会发 gzip,deflate[,br]，与浏览器不一致）；
    - 显式携带 ``content-length``（真实浏览器在头块中段携带；httpx 缺省会
      追加到尾部——显式提供可保位）；
    - 顺序表之外的白名单残头按字母序殿后（Go orderedHeaderNames 语义）。
    """
    lowered = {str(k).lower(): str(v) for k, v in clean_headers.items()}
    ordered: list[tuple[str, str]] = []
    seen: set[str] = set()
    for name in _FIREFOX_RPC_HEADER_ORDER:
        if name == "te":
            ordered.append(("Te", "trailers"))
            seen.add(name)
            continue
        if name == "accept-encoding":
            ordered.append(("Accept-Encoding", _firefox_accept_encoding()))
            seen.add(name)
            continue
        if name == "content-length":
            ordered.append(("Content-Length", str(body_length)))
            seen.add(name)
            continue
        value = lowered.get(name)
        if value is not None:
            ordered.append((_CANONICAL_HEADER_NAMES.get(name, name), value))
            seen.add(name)
    for name in sorted(set(lowered) - seen):
        ordered.append((_CANONICAL_HEADER_NAMES.get(name, name), lowered[name]))
    return ordered


# httpx 的 HTTP/2 支持是可选依赖（h2 包）。若环境未安装 h2 而仍传
# http2=True，AsyncClient 在创建时即抛 ImportError（"Using http2=True, but
# the 'h2' package is not installed"），所有上游请求全部 500——曾在
# Render 干净环境复现（requirements 只装了 httpx[socks]）。这里做一次性
# 探测：缺失时打一条 WARNING（会进面板日志环形缓冲）并降级 HTTP/1.1，
# 保证服务可用而不是整站瘫。安装 `pip install 'httpx[http2]'` 后重启
# 即恢复 HTTP/2 多路复用。
# 注意：变量名不能用全大写（如 _H2_AVAILABLE），pyright 会将其视为
# 常量并拒绝 global 重定义（reportConstantRedefinition）。
_h2_available: bool | None = None


def _http2_enabled() -> bool:
    """h2 包可用时启用 HTTP/2；缺失时告警一次并降级为 HTTP/1.1。"""
    global _h2_available
    if _h2_available is None:
        try:
            import h2  # noqa: F401  # pyright: ignore[reportUnusedImport]  # 仅为探测可选依赖是否存在
        except ImportError:
            _h2_available = False
            logger.warning(
                "未安装 h2 包（httpx 的 http2 extra），上游连接已降级为 "
                "HTTP/1.1；执行 `pip install 'httpx[http2]'` 并重启可启用 "
                "HTTP/2 多路复用"
            )
        else:
            _h2_available = True
    return _h2_available


# httpx.AsyncClient 未显式传 verify 时会为每个实例调用
# ssl.create_default_context()，在 Windows 上枚举系统证书库实测单次
# 0.7~1.4 秒（同步阻塞事件循环；带 proxy 时更慢）。进程级共享同一个
# SSLContext 可把这个开销降到亚毫秒级，语义与默认行为一致（仍校验证书，
# 仍加载系统 CA）。证书更新在进程重启后生效。
_ssl_context: ssl.SSLContext | None = None


def _shared_ssl_context() -> ssl.SSLContext:
    """返回进程级共享的 SSL 上下文，避免反复枚举系统证书库。"""
    global _ssl_context
    if _ssl_context is None:
        _ssl_context = ssl.create_default_context()
    return _ssl_context


# ---------------------------------------------------------------------------
# HTTP/2 PING / TCP 保活（移植自上游 DeconstructedCube/aistudio-api 同名机制，
# 间隔可配 + 计数可观测 + 安装自检 + ACK 不重置业务超时 增强适配自
# Mooece/ais-pg-upgrade 补丁）
# ---------------------------------------------------------------------------
# 上游长思考/长工具调用无数据时，周期性发送端到端 HTTP/2 PING 帧（穿透
# 代理与 NAT），防止中间代理或 Google GFE 在 60s~120s 静默期强制断连导致
# 502。httpcore 使用 hyper-h2 但长静默读期间从不主动发 PING，故按间隔切片
# 网络读并在 _write_lock 保护下经 TLS 流写 PING 帧，端到端重置应用层空闲
# 计时器（无后台任务与线程安全隐患）。
_h2_ping_installed = False
_h2_pings_sent = 0
_h2_acks_received = 0
_h2_last_error: str | None = None


def _configured_ping_interval() -> float:
    """读 AISTUDIO_UPSTREAM_H2_PING_INTERVAL_SECONDS（默认 25s，钳制 5..600）。

    默认保持 25s：比补丁的 240s 更保守（更频繁地穿透 NAT/中间设备空闲
    计时器），且 PING 帧本身仅 14 字节、每 25s 一次的带宽开销可忽略。
    上限 600s 对齐外层请求超时，防止配置成比整个请求寿命还长的无操作值。
    """
    global _h2_last_error
    raw = os.environ.get("AISTUDIO_UPSTREAM_H2_PING_INTERVAL_SECONDS", "25")
    try:
        parsed = float(raw)
        if math.isfinite(parsed) and 5.0 <= parsed <= 600.0:
            return parsed
    except ValueError:
        pass
    _h2_last_error = "无效的 HTTP/2 PING 间隔；回退 25 秒（允许范围: 5..600）"
    logger.warning("%s", _h2_last_error)
    return 25.0


H2_PING_INTERVAL_SECONDS = _configured_ping_interval()


class UpstreamKeepaliveStatus(TypedDict):
    """进程级上游保活协议计数（不含请求或凭据细节）。"""

    enabled: bool
    installed: bool
    interval_seconds: float
    pings_sent: int
    acks_received: int
    last_error: str | None


def get_upstream_keepalive_status() -> UpstreamKeepaliveStatus:
    """供 /rotation 状态端点读取的进程级保活快照。"""
    return {
        "enabled": True,
        "installed": _h2_ping_installed,
        "interval_seconds": H2_PING_INTERVAL_SECONDS,
        "pings_sent": _h2_pings_sent,
        "acks_received": _h2_acks_received,
        "last_error": _h2_last_error,
    }


def _build_keepalive_socket_options() -> list[tuple[int, int, int]]:
    """为长寿命流构建可移植的 TCP SO_KEEPALIVE 套接字选项。"""
    opts: list[tuple[int, int, int]] = [(socket.SOL_SOCKET, socket.SO_KEEPALIVE, 1)]
    keepidle = getattr(socket, "TCP_KEEPIDLE", None) or getattr(
        socket, "TCP_KEEPALIVE", None
    )
    if isinstance(keepidle, int):
        opts.append((socket.IPPROTO_TCP, keepidle, 30))
    keepintvl = getattr(socket, "TCP_KEEPINTVL", None)
    if isinstance(keepintvl, int):
        opts.append((socket.IPPROTO_TCP, keepintvl, 10))
    keepcnt = getattr(socket, "TCP_KEEPCNT", None)
    if isinstance(keepcnt, int):
        opts.append((socket.IPPROTO_TCP, keepcnt, 6))
    return opts


def _install_http2_ping_keepalive() -> None:
    """向 httpcore.AsyncHTTP2Connection 注入 RFC 9113 HTTP/2 PING 保活。

    把网络读按 H2_PING_INTERVAL_SECONDS 切片：切片读超时（且未到请求
    deadline、连接未终止）时发一帧 PING 并继续读。已有读取异常、写异常
    或连接终止标记时照常抛出，行为对正常连接零影响。

    两层防护（增强自 Mooece/ais-pg-upgrade）：
    - 安装前校验 httpcore 私有钩子签名并做 h2 双端 PING 自检，依赖升级
      改变契约时回退原实现（fail-open），不留半安装状态；
    - 另给 ``_receive_stream_event`` 包一层流级截止：PING ACK 等控制帧
      不再重置业务读超时——否则每 25s 一帧 ACK 会让切片循环反复
      break/re-enter，显式配置的读时限会被无限顺延。
    - 提前关闭的流发送 RST_STREAM(CANCEL)，让上游停止生成并保留同连接其他流。
    """
    global _h2_last_error, _h2_ping_installed
    if _h2_ping_installed:
        return
    try:
        import h2.config
        import h2.connection
        import h2.errors
        import h2.events
        import h2.exceptions
        import httpcore  # pyright: ignore[reportUnusedImport]
        from httpcore._async import http2 as hc_http2
    except Exception:
        # httpcore/h2 缺失属环境形态，不重试也不报错（H1 降级路径）。
        _h2_ping_installed = True
        return

    conn_cls = getattr(hc_http2, "AsyncHTTP2Connection", None)
    if conn_cls is None or getattr(conn_cls, "_aistudio_h2_ping_installed", False):
        _h2_ping_installed = True
        return

    # httpcore 私有钩子的签名即契约：升级后参数形态变化时保留原实现。
    try:
        for method, parameters in (
            (conn_cls._read_incoming_data, ["self", "request"]),
            (conn_cls._receive_stream_event, ["self", "request", "stream_id"]),
            (conn_cls._response_closed, ["self", "stream_id"]),
        ):
            if list(inspect.signature(method).parameters) != parameters:
                raise RuntimeError("不支持的 httpcore HTTP/2 钩子签名")
        # 改动任何方法前先用真实 hyper-h2 双端走一遍 PING 编码 + ACK 解码。
        client = h2.connection.H2Connection()
        server = h2.connection.H2Connection(
            config=h2.config.H2Configuration(client_side=False)
        )
        client.initiate_connection()
        server.initiate_connection()
        server.receive_data(client.data_to_send())
        client.receive_data(server.data_to_send())
        client.ping(b"aistudio")
        server.receive_data(client.data_to_send())
        if not any(
            isinstance(event, h2.events.PingAckReceived)
            for event in client.receive_data(server.data_to_send())
        ):
            raise RuntimeError("HTTP/2 PING 自检失败")
    except Exception as exc:
        _h2_last_error = f"HTTP/2 保活不可用（{type(exc).__name__}），保留原传输实现"
        logger.warning("%s", _h2_last_error)
        return

    original_receive_stream_event = conn_cls._receive_stream_event
    original_response_closed = conn_cls._response_closed

    async def _receive_stream_event_with_deadline(
        self: object, request: httpcore.Request, stream_id: int
    ) -> object:
        read_timeout = request.extensions.get("timeout", {}).get("read")
        try:
            # 取消会释放 _read_lock 且不落 _read_exception；超时流不得
            # 毒化同连接上其他多路复用请求。
            with anyio.fail_after(read_timeout):
                return await original_receive_stream_event(self, request, stream_id)
        except TimeoutError as exc:
            raise httpcore.ReadTimeout(
                "Timed out waiting for HTTP/2 response data"
            ) from exc

    async def _response_closed_with_reset(self: object, stream_id: int) -> None:
        global _h2_last_error
        write_started = False
        try:
            state = self._h2_state  # type: ignore[attr-defined]
            stream = state.streams.get(stream_id)
            if stream is None or stream.closed:
                return
            with anyio.fail_after(1, shield=True):
                async with self._write_lock:  # type: ignore[attr-defined]
                    if (
                        stream.closed
                        or getattr(self, "_connection_terminated", None) is not None
                        or getattr(self, "_connection_error", False)
                    ):
                        return
                    state.reset_stream(
                        stream_id, error_code=h2.errors.ErrorCodes.CANCEL
                    )
                    write_started = True
                    await self._network_stream.write(state.data_to_send(), 1.0)  # type: ignore[attr-defined]
        except (
            h2.exceptions.H2Error,
            httpcore.NetworkError,
            httpcore.TimeoutException,
            TimeoutError,
        ) as exc:
            if write_started:
                write_error = (
                    exc
                    if not isinstance(exc, TimeoutError)
                    else httpcore.WriteTimeout()
                )
                self._write_exception = write_error  # type: ignore[attr-defined]
                self._connection_error = True  # type: ignore[attr-defined]
            _h2_last_error = f"HTTP/2 流取消失败（{type(exc).__name__}）"
        finally:
            await original_response_closed(self, stream_id)

    async def _read_incoming_data_with_ping(
        self: object, request: httpcore.Request
    ) -> list[object]:
        global _h2_acks_received, _h2_last_error, _h2_pings_sent
        timeouts = request.extensions.get("timeout", {})
        total_timeout = timeouts.get("read", None)
        write_timeout = timeouts.get("write", 30.0)

        read_exc = getattr(self, "_read_exception", None)
        if read_exc is not None:
            raise read_exc

        deadline = (
            time.monotonic() + float(total_timeout)
            if total_timeout is not None
            else None
        )
        ping_seq = int(getattr(self, "_aistudio_ping_seq", 0))

        try:
            while True:
                if deadline is not None:
                    remaining = deadline - time.monotonic()
                    if remaining <= 0:
                        raise httpcore.ReadTimeout("Timed out reading HTTP/2 stream")
                    slice_timeout: float | None = min(
                        remaining, H2_PING_INTERVAL_SECONDS
                    )
                else:
                    slice_timeout = H2_PING_INTERVAL_SECONDS

                try:
                    data = await self._network_stream.read(  # type: ignore[attr-defined]
                        self.READ_NUM_BYTES,  # type: ignore[attr-defined]
                        slice_timeout,
                    )
                except httpcore.ReadTimeout:
                    if deadline is not None and time.monotonic() >= deadline:
                        raise
                    if (
                        getattr(self, "_connection_terminated", None) is not None
                        or getattr(self, "_write_exception", None) is not None
                    ):
                        raise
                    ping_seq += 1
                    self._aistudio_ping_seq = ping_seq  # type: ignore[attr-defined]
                    opaque = struct.pack("!Q", ping_seq & 0xFFFFFFFFFFFFFFFF)
                    async with self._write_lock:  # type: ignore[attr-defined]
                        self._h2_state.ping(opaque)  # type: ignore[attr-defined]
                        outgoing = self._h2_state.data_to_send()  # type: ignore[attr-defined]
                        if outgoing:
                            await self._network_stream.write(  # type: ignore[attr-defined]
                                outgoing, write_timeout
                            )
                            _h2_pings_sent += 1
                    continue

                if data == b"":
                    raise httpcore.RemoteProtocolError("Server disconnected")
                break
        except Exception as exc:
            _h2_last_error = f"HTTP/2 读失败（{type(exc).__name__}）"
            self._read_exception = exc  # type: ignore[attr-defined]
            self._connection_error = True  # type: ignore[attr-defined]
            raise exc

        events = list(self._h2_state.receive_data(data))  # type: ignore[attr-defined]
        _h2_acks_received += sum(
            isinstance(event, h2.events.PingAckReceived) for event in events
        )
        return events

    conn_cls._read_incoming_data = _read_incoming_data_with_ping  # type: ignore[method-assign]
    conn_cls._receive_stream_event = _receive_stream_event_with_deadline  # type: ignore[method-assign]
    conn_cls._response_closed = _response_closed_with_reset  # type: ignore[method-assign]
    conn_cls._aistudio_h2_ping_installed = True  # type: ignore[attr-defined]
    _h2_ping_installed = True


# 空 Cookie 的短 TTL 负缓存：账号 Cookie 加载失败/为空时，避免每个请求
# 都在事件循环里同步读一遍 auth.json + 查询 AccountStore（读盘虽小，
# 但在“账号损坏”这个持续状态下是每请求一次的纯浪费）。5 秒足够短，
# 面板修复账号后几乎立即恢复。
_empty_cookie_cache: dict[str, tuple[float, bool]] = {}
_EMPTY_COOKIE_TTL = 5.0


def _get_auth_cookies(auth_file: str | None = None) -> dict[str, str] | None:
    """Read credentials from the bound auth_file or active account."""
    if auth_file:
        # A bound request must never borrow the globally active account if
        # its own credential file has disappeared or become unreadable.
        return load_cookies_from_auth_file(auth_file) or None
    cache_key = auth_file or ""
    now = time.monotonic()
    cached = _empty_cookie_cache.get(cache_key)
    if cached is not None and now - cached[0] < _EMPTY_COOKIE_TTL:
        if cached[1]:
            return None  # 负缓存命中：已知无可用 Cookie
    else:
        cached = None
    with contextlib.suppress(Exception):
        from aistudio_api.infrastructure.account.account_store import AccountStore

        store = AccountStore()
        active = store.get_active_account()
        if not active:
            if cached is None:
                _empty_cookie_cache[cache_key] = (now, True)
            return None
        auth_path = store.get_auth_path_optional(active.id, require_exists=True)
        if auth_path:
            cookies = load_cookies_from_auth_file(auth_path)
            if cookies:
                _empty_cookie_cache.pop(cache_key, None)
                return cookies
    if cached is None:
        _empty_cookie_cache[cache_key] = (now, True)
    return None


def _get_active_account_tier() -> str:
    """Read active account's subscription tier."""
    with contextlib.suppress(Exception):
        from aistudio_api.infrastructure.account.account_store import AccountStore

        store = AccountStore()
        active = store.get_active_account()
        if active and getattr(active, "tier", None):
            return str(active.tier)
    return "Free"


def _persist_set_cookies(
    set_cookies: list[str],
    auth_file: str | None = None,
    cookies: dict[str, str] | None = None,
) -> None:
    """[仅限线程池调用] 将上游 Set-Cookie 合并回内存 Cookie 与 AccountStore。

    内部含逐账号读盘、合并、原子写回等同步 I/O，账号越多阻塞越重；
    必须经由 asyncio.to_thread 调用，禁止在事件循环线程内直接执行（3.4）。

    线程安全：``cookies`` 可能是事件循环线程正在迭代的共享 SessionContext
    字典（filter_minimal_cookies / calculate_sapisid_hash 等）。禁止在工作
    线程逐键就地变更（并发插入会触发 "dictionary changed size during
    iteration"，殃及无辜并发请求）；先在快照上合并，再一次性原子写回
    （单次 dict.update 为 C 级调用，读侧也先做快照，两者叠加后无撕裂窗口）。

    新鲜度仲裁：磁盘只接受本次 Set-Cookie 实际返回的键（``updated``）。
    原先把「请求开始时的快照 + 本次更新」全量写回——若期间后台 Cookie
    轮换/403 重签已把其它滚动键推进到新值，旧快照会把它们回退（SIDCC/
    3PSIDTS 回退 → 后续 401 风暴）。完整快照仍传给 update_account_cookies
    用于会话锚点计算，但匹配到的账号只覆盖 updated 键。
    """
    if cookies is not None:
        snapshot = dict(cookies)
        target_map = snapshot
    else:
        target_map = _get_auth_cookies(auth_file) or {}
    if not target_map:
        return
    updated = apply_set_cookies(target_map, set_cookies)
    if not updated:
        return
    if cookies is not None:
        # 单次原子写回共享 dict：其他线程要么看到旧值要么看到完整新值
        cookies.update({name: target_map[name] for name in updated})
    logger.debug("捕获上游 Set-Cookie 更新: %s", updated)
    try:
        from aistudio_api.infrastructure.account.account_store import AccountStore

        AccountStore().update_account_cookies(
            auth_file=auth_file,
            new_cookies=target_map,
            overwrite_keys=set(updated),
        )
    except Exception as e:
        logger.warning("持久化 Set-Cookie 失败: %s", e)


_CookieWrite = tuple[list[str], str | None, dict[str, str] | None]


def _persist_cookie_batch(batch: list[_CookieWrite]) -> None:
    for update in batch:
        try:
            _persist_set_cookies(*update)
        except Exception as exc:
            logger.warning("后台 Set-Cookie 持久化失败: %s", exc)


def _mask_proxy_url(proxy_url: str | None) -> str:
    """脱敏代理地址中的账号密码，避免日志泄漏凭据。"""
    if not proxy_url:
        return "(直连)"
    return mask_proxy_userinfo(str(proxy_url))


# ---------------------------------------------------------------------------
# 上游请求头白名单（指纹剥离核心）
# ---------------------------------------------------------------------------
# 项目对所有上游（alkalimakersuite-pa.clients6.google.com）请求**重建**
# 而非转发请求头：只有真实 aistudio.google.com 浏览器会发送的头才允许
# 出现（2026-11 HAR 抓包 + 消融矩阵对齐，见 docs/CAPTURE_ALIGNMENT_2026-11.md §2）。
# 调用方（兼容层路由 / 签名服务动态头 / 账号探活等）传入的任何其它头
# ——包括客户端应用自带头（Claude Code / one-api / curl 的 UA、
# x-stainless-*、x-app-* 等指纹）——一律在网关边界剥除，绝不透传上游，
# 防止客户端指纹混入逆向指纹集构成可识别特征。
#
# 允许集（值由白名单外的逻辑重建，这里只管名字）：
#   - 路由/浏览器基础头：Content-Type / Origin / Referer / User-Agent /
#     X-User-Agent / Accept / Accept-Language / Sec-Fetch-Site /
#     Sec-Fetch-Mode / Sec-Fetch-Dest（CORS fetch 三元组 + Accept 系）
#   - Google RPC 头：X-Goog-Api-Key / X-Goog-AuthUser /
#     X-Goog-Ext-519733851-bin / X-AIStudio-G1-Tier / X-AIStudio-Visit-Id
#   - 凭据头（本函数重建）：Authorization / Cookie
#   - WAA 签名服务动态头：X-Goog-Api-Key / X-Goog-AuthUser /
#     X-Goog-Ext-519733851-bin / X-AIStudio-Visit-Id / User-Agent /
#     X-User-Agent（waa-signer 返回的动态集即这些，全部落在允许集内）
#   - 抗截断等内部机制不会经由 headers 通道携带业务信息
_UPSTREAM_ALLOWED_HEADERS: frozenset[str] = frozenset(
    {
        # 基础 HTTP / 浏览器头
        "content-type",
        "origin",
        "referer",
        "user-agent",
        "x-user-agent",
        "accept",
        "accept-language",
        "sec-fetch-site",
        "sec-fetch-mode",
        "sec-fetch-dest",
        # Google AI Studio RPC 头
        "x-goog-api-key",
        "x-goog-authuser",
        "x-goog-ext-519733851-bin",
        "x-aistudio-g1-tier",
        "x-aistudio-visit-id",
        # 凭据头（值在本函数内重建）
        "authorization",
        "cookie",
    }
)

# 调用方必须显式设置、禁止透传推断值的头（host/content-length 由
# Firefox 线缆重建层按目标 URL 与请求体生成；accept-encoding 由
# _firefox_wire_header_list 重建为 Firefox 152 值——均不属于调用方可控头，
# 透传只会引入客户端痕迹）
_UPSTREAM_REBUILT_HEADERS: frozenset[str] = frozenset(
    {"host", "content-length", "accept-encoding"}
)


def strip_to_aistudio_fingerprint(
    headers: dict[str, str],
) -> dict[str, str]:
    """剥离一切非 AI Studio 逆向指纹头，仅保留白名单内的头名。

    黑名单式剔除（旧实现）无法防御未知客户端头的混入：任何调用方新增
    透传逻辑都会把客户端应用的头（SDK 指纹、代理头、自定义头）带上游。
    白名单取交集后，出站请求头集恒定为 ``_UPSTREAM_ALLOWED_HEADERS`` 的
    子集，与真实浏览器指纹对齐。

    返回键统一折叠为小写：WAA 签名服务（Go）返回 ``X-Goog-Authuser``，
    Python 侧字面量是 ``X-Goog-AuthUser``，若原样保留两种大小写变体，
    调用方 ``dict.update()`` 会新增而非覆盖，上游将收到重复且值冲突的
    头（真实浏览器只发单个 canonical 头，双变体本身构成非浏览器指纹）。
    同名变体后写入者胜出（调用方 update 语义下动态签名值优先于静态模板）。
    """
    stripped: dict[str, str] = {}
    for key, value in headers.items():
        lowered = key.lower()
        if lowered in _UPSTREAM_ALLOWED_HEADERS:
            stripped[lowered] = str(value)
    return stripped


# 小写头名 → canonical 形态（与真实 Chrome 浏览器发出的头名大小写一致）。
# 白名单键集的 canonical 重建在 ``_ensure_authorization_header`` 末尾执行，
# 保证出站指纹与浏览器一致而非全小写的非标准形态。
_CANONICAL_HEADER_NAMES: dict[str, str] = {
    "content-type": "Content-Type",
    "origin": "Origin",
    "referer": "Referer",
    "user-agent": "User-Agent",
    "x-user-agent": "X-User-Agent",
    "accept": "Accept",
    "accept-language": "Accept-Language",
    "sec-fetch-site": "Sec-Fetch-Site",
    "sec-fetch-mode": "Sec-Fetch-Mode",
    "sec-fetch-dest": "Sec-Fetch-Dest",
    "x-goog-api-key": "X-Goog-Api-Key",
    "x-goog-authuser": "X-Goog-AuthUser",
    "x-goog-ext-519733851-bin": "X-Goog-Ext-519733851-bin",
    "x-aistudio-g1-tier": "X-AIStudio-G1-Tier",
    "x-aistudio-visit-id": "X-AIStudio-Visit-Id",
    "authorization": "Authorization",
    "cookie": "Cookie",
}


def _ensure_authorization_header(
    headers: dict[str, str],
    auth_user: str = "0",
    tier: str | None = None,
    auth_file: str | None = None,
    cookies: dict[str, str] | None = None,
) -> dict[str, str]:
    """Ensure SAPISIDHASH Authorization, X-Goog-AuthUser, and X-AIStudio-G1-Tier are set.

    纯同步函数（L4）：无任何 await，声明为 async 只会让每个请求多一次
    协程创建与调度的纯开销。

    处理顺序：先白名单剥离并折叠为小写键（仅保留 AI Studio 逆向指纹头），
    再重建必需的凭据头，最后按 canonical 形态重建键名。凭据头
    （Authorization/Cookie）优先使用本地账号 Cookie 计算/组装——本地
    Cookie 经 Set-Cookie 回写持续轮换（__Secure-1PSIDTS/SIDCC），而签名
    服务 proof 缓存命中时回传的是缓存时刻的旧 Cookie 快照，用它压制
    本地新值会在滚动窗口内引发连环 401。``incoming_auth``/incoming
    Cookie 仅在本地无凭据时兜底。
    """
    # strip 后键恒为小写（大小写变体已折叠），后续用小写键操作即可
    clean_headers = strip_to_aistudio_fingerprint(headers)

    incoming_auth = clean_headers.get("authorization") or ""
    incoming_auth = incoming_auth if isinstance(incoming_auth, str) else ""
    # host / content-length / accept-encoding 由 Firefox 线缆重建层
    # （_firefox_wire_header_list）统一重建；白名单本就不含这三个头名，
    # 此处保留为纵深防御（防止未来白名单扩张）。
    clean_headers.pop("host", None)
    clean_headers.pop("content-length", None)
    clean_headers.pop("accept-encoding", None)

    clean_headers["x-goog-authuser"] = str(auth_user or "0")
    effective_tier = tier if tier is not None else _get_active_account_tier()
    tier_header = get_tier_header_value(effective_tier)
    if tier_header:
        clean_headers["x-aistudio-g1-tier"] = tier_header

    raw_cookie_dict = cookies if cookies is not None else _get_auth_cookies(auth_file)
    cookie_dict = filter_minimal_cookies(raw_cookie_dict) if raw_cookie_dict else None

    if cookie_dict:
        # 本地凭据权威：总是用最新 Cookie 计算/组装凭据头（覆盖签名服务
        # 缓存的旧值）；本地无凭据时才回退 incoming（聊胜于无）。
        fresh_auth = calculate_sapisid_hash(cookie_dict)
        if fresh_auth:
            clean_headers["authorization"] = fresh_auth
        clean_headers["cookie"] = "; ".join(
            f"{k}={v}" for k, v in cookie_dict.items() if v
        )
    if "authorization" not in clean_headers and incoming_auth:
        clean_headers["authorization"] = incoming_auth

    # canonical 重建：与真实浏览器头名大小写对齐（httpx 按传入键原样发送）
    return {
        _CANONICAL_HEADER_NAMES.get(key, key): value
        for key, value in clean_headers.items()
    }


def _is_browser_rpc_target(url: str) -> bool:
    """URL 是否为浏览器跨域 RPC 目标（aistudio 页面只跨域调 clients6）。

    预检仅对 https + *.clients6.google.com 生效；测试注入的本地/示例
    URL 不触发（也便于验证脚本打桩）。
    """
    match = re.match(r"^https://([^/:]+)", url)
    if not match:
        return False
    return match.group(1).lower().endswith(".clients6.google.com")


def _prepare_wire_exchange(
    *,
    headers: dict[str, str],
    body: str,
    auth_user: str,
    tier: str | None,
    auth_file: str | None,
    cookies: dict[str, str] | None,
    proxy_url: str | None,
    default_proxy: str | None,
) -> tuple[dict[str, str], bytes, list[tuple[str, str]], str | None]:
    """发送前奏三步：鉴权头重建 / 线缆头序重建 / 生效代理判定。

    send_request 与 send_streaming_request 的前奏逐字相同，收敛于此；
    返回 (clean_headers, body_bytes, wire_headers, effective_proxy)。
    """
    clean_headers = _ensure_authorization_header(
        headers,
        auth_user=auth_user,
        tier=tier,
        auth_file=auth_file,
        cookies=cookies,
    )
    # errors="replace"：客户端 JSON 可能携带孤立 UTF-16 代理项（Python str
    # 允许存在，如 emoji 截断/SDK 透传脏数据），严格编码会抛
    # UnicodeEncodeError 直接 500。替换为 U+FFFD 保请求可用（上游
    # DeconstructedCube 036e618 同款防御）。
    body_bytes = body.encode("utf-8", errors="replace")
    # Firefox 线缆形态重建：有序头列表（含 te/accept-encoding/content-length）
    wire_headers = _firefox_wire_header_list(clean_headers, len(body_bytes))
    effective_proxy = default_proxy if proxy_url is None else proxy_url
    return clean_headers, body_bytes, wire_headers, effective_proxy


def _build_rpc_request(
    client: httpx.AsyncClient,
    url: str,
    headers: list[tuple[str, str]],
    body: bytes,
) -> httpx.Request:
    request = client.build_request("POST", url, headers=headers, content=body)
    timeouts = request.extensions.get("timeout")
    if timeouts is not None and timeouts.get("read") is None and not is_model_rpc(url):
        timeouts["read"] = _AUX_READ_TIMEOUT
    if not any(name.lower() == "cookie" for name, _ in headers):
        # Pools are shared across accounts. Only explicit request credentials
        # are authoritative; httpx's cookie jar is not an account fallback.
        request.headers.pop("cookie", None)
    return request


_PreflightKey = tuple[httpx.AsyncClient, str, str, str]


@dataclass
class _PreflightLock:
    lock: asyncio.Lock = field(default_factory=asyncio.Lock)
    users: int = 0


class _CancellationSafeResponseStream(httpx.AsyncByteStream):
    """Protect httpx's automatic EOF close as well as explicit response close.

    Response.aclose marks is_closed before awaiting stream.aclose; once that
    await is interrupted, calling Response.aclose again cannot finish cleanup.
    Keep the actual close in an owned, bounded task and drain it on cancellation.
    """

    def __init__(self, stream: httpx.AsyncByteStream) -> None:
        self.stream = stream

    async def __aiter__(self) -> AsyncIterator[bytes]:
        async for chunk in self.stream:
            yield chunk

    async def aclose(self) -> None:
        async def close() -> None:
            with anyio.move_on_after(5):
                await self.stream.aclose()

        task = asyncio.create_task(close())
        try:
            await asyncio.shield(task)
        except asyncio.CancelledError:
            with anyio.CancelScope(shield=True):
                # Drain the owned task even under ASGI level cancellation.
                # Preserve the caller's cancellation after cleanup completes.
                with contextlib.suppress(Exception):
                    while not task.done():
                        try:
                            await asyncio.shield(task)
                        except asyncio.CancelledError:
                            # Shutdown may cancel the parent again while it
                            # drains. Do not forward that cancellation to close.
                            continue
                    task.result()
            raise


def _protect_response_close(response: httpx.Response) -> None:
    if isinstance(response.stream, httpx.AsyncByteStream):
        response.stream = _CancellationSafeResponseStream(response.stream)


class HTTPStreamTransport:
    """Direct HTTP streaming and non-streaming transport layer."""

    # 真实浏览器行为常量（waa-signer Go 浏览器模型同源）：
    # - Firefox network.http.max-persistent-connections-per-server = 6
    #   （对单一主机已建立与建立中的连接数上限；H2 多路复用下流量承载充裕）
    # - CORS 预检缓存：Access-Control-Max-Age 上限 24h（Firefox 行为），
    #   缺省回退 5s（Go 同值）；预检失败也缓存 5s，避免每请求一次 OPTIONS 风暴
    _FIREFOX_MAX_CONNECTIONS = 6
    # h2 缺失时的 H1 降级并发上限：每个在途生成独占一条连接直至完成，
    # 6 连接 + 30s pool 超时会让第 7 个并发请求排队失败（可用性优先于
    # H1 模式下本就无法达成的浏览器连接指纹）。
    _H1_FALLBACK_MAX_CONNECTIONS = 32
    _PREFLIGHT_MAX_AGE_CAP = 24.0 * 3600.0
    _PREFLIGHT_FALLBACK_MAX_AGE = 5.0

    def __init__(
        self, proxy_url: str | None = None, timeout: float | None = None
    ) -> None:
        self.proxy_url = proxy_url or settings.proxy_url
        self.timeout = settings.upstream_read_timeout if timeout is None else timeout
        self._pending_cookie_writes: list[_CookieWrite] = []
        self._cookie_writer: asyncio.Task[None] | None = None
        # 已退役代理池的延迟关闭任务（retire_stale_clients 创建）
        self._retired_close_tasks: set[asyncio.Task[None]] = set()
        # 已退役待回收的客户端（close 兜底用；延迟任务正常完成时自清）
        self._retired_clients: set[httpx.AsyncClient] = set()
        # 按代理地址分池的客户端缓存：key 为代理 URL（空串表示直连）
        self._clients: dict[str, httpx.AsyncClient] = {}
        # Cache/serialize per connection pool, URL, origin and header names.
        self._preflight_cache: dict[_PreflightKey, float] = {}
        self._preflight_locks: dict[_PreflightKey, _PreflightLock] = {}
        self._active_clients: dict[httpx.AsyncClient, int] = {}
        self._client_idle: dict[httpx.AsyncClient, asyncio.Event] = {}
        self._closed = False
        # 首次并发调用会同时走到建池分支，若不互斥会创建多个客户端并泄漏未关闭的连接池；
        # 锁按事件循环惰性创建，避免跨 loop 复用同一个 Lock 对象。
        self._client_lock: asyncio.Lock | None = None
        self._client_lock_loop: asyncio.AbstractEventLoop | None = None

    def _get_client_lock(self) -> asyncio.Lock:
        """返回与当前事件循环绑定的建池互斥锁。"""
        loop = asyncio.get_running_loop()
        if self._client_lock is None or self._client_lock_loop is not loop:
            self._client_lock = asyncio.Lock()
            self._client_lock_loop = loop
        return self._client_lock

    def _schedule_cookie_persist(
        self,
        set_cookies: list[str],
        auth_file: str | None,
        cookies: dict[str, str] | None,
    ) -> None:
        """Queue updates in response order without holding up the stream."""
        self._pending_cookie_writes.append((set_cookies, auth_file, cookies))
        if self._cookie_writer is None or self._cookie_writer.done():
            # Keep only the write inputs alive, without the caller's request context.
            self._cookie_writer = asyncio.create_task(
                self._cookie_persist_worker(), context=contextvars.Context()
            )

    async def _cookie_persist_worker(self) -> None:
        # AccountStore serializes these writes. A single worker avoids filling
        # the executor with threads waiting for the same store lock.
        while self._pending_cookie_writes:
            batch, self._pending_cookie_writes = self._pending_cookie_writes, []
            await asyncio.to_thread(_persist_cookie_batch, batch)

    async def _flush_cookie_persist(self) -> None:
        """关停前排空后台 Cookie 持久化任务，避免滚动凭据丢失。"""
        while (writer := self._cookie_writer) is not None:
            cancelled = await drain_finalizer(writer)
            if self._cookie_writer is writer:
                self._cookie_writer = None
            if cancelled is not None:
                raise cancelled

    async def close(self) -> None:
        # 与 _get_client 的建池分支互斥：否则并发建池插入 self._clients
        # 会让这里的迭代抛 "dictionary changed size during iteration"，
        # 且 close 之后新建的客户端将永远不会被关闭（连接泄漏）。
        self._closed = True
        await self._flush_cookie_persist()
        async with self._get_client_lock():
            for client in self._clients.values():
                if not client.is_closed:
                    await client.aclose()
            self._clients.clear()
            self._preflight_cache.clear()
        pending = list(self._retired_close_tasks)
        for task in pending:
            task.cancel()
        if pending:
            await asyncio.gather(*pending, return_exceptions=True)
            self._retired_close_tasks.clear()
        # 兜底：任务若在启动帧之前就被取消（retire 后立即 close），
        # CancelledError 不会经过 except 分支，aclose 从未执行；
        # 此时 retired 客户端已不在 _clients 中，须显式回收。
        for client in self._retired_clients:
            if not client.is_closed:
                with contextlib.suppress(Exception):
                    await client.aclose()
        self._retired_clients.clear()

    async def retire_stale_clients(self, keep_proxy: str | None) -> None:
        """退役除 keep_proxy 外的所有客户端池（面板切换全局代理时调用）。"""
        keep_key = resolve_proxy_url_cached(keep_proxy) or ""
        await self._retire_clients_except({keep_key})

    async def retire_clients_not_in_use(
        self, keep_proxies: Iterable[str | None]
    ) -> None:
        """退役不在 keep 集合内的客户端池（账号代理变更后按在用代理集清理）。

        账号级代理变更不会走 set_default_proxy，旧代理的满配连接池与
        turn/sstp 桥接子进程会滞留到进程退出；变更后以「全局代理 +
        全部账号代理」为保留集调用本方法回收其余池。直连键（空串）
        恒保留：全局代理为空时所有请求都落在直连池上。

        保留键用 resolve_proxy_url_cached（无副作用）：桥接代理（turn/sstp）
        的客户端池以「已解析的本地 SOCKS5」为键，而冷启动解析会在此处
        触发子进程拉起，退役路径绝不能有这种副作用。
        """
        keep_keys = {resolve_proxy_url_cached(p) or "" for p in keep_proxies}
        keep_keys.add("")
        await self._retire_clients_except(keep_keys)

    async def _retire_clients_except(self, keep_keys: set[str]) -> None:
        """照抄 WaaSigner.reconfigure 的「retired + 延迟关闭」模式：立即从
        池中摘除、延迟 aclose，让并发在途请求持有的引用能安全跑完，
        而非滞留到进程退出（反复切代理会累积多个满配连接池）。
        """
        retired: list[httpx.AsyncClient] = []
        async with self._get_client_lock():
            for key in [k for k in self._clients if k not in keep_keys]:
                retired.append(self._clients.pop(key))
            self._preflight_cache = {
                key: expiry
                for key, expiry in self._preflight_cache.items()
                if key[0] not in retired
            }
        if not retired:
            return

        self._retired_clients.update(retired)

        async def _delayed_close() -> None:
            try:
                # A generation can run for minutes. Drain actual leases rather
                # than interrupting long streams after an arbitrary grace period.
                for client in retired:
                    idle = self._client_idle.get(client)
                    if idle is not None:
                        await idle.wait()
            except asyncio.CancelledError:
                # 进程关停：宽限期作废，立即回收（cancel 时 sleep 抛出，
                # finally 统一关闭；重新 raise 让任务以取消态结束）
                try:
                    for client in retired:
                        if not client.is_closed:
                            await client.aclose()
                finally:
                    raise
            for client in retired:
                if not client.is_closed:
                    await client.aclose()
            self._retired_clients.difference_update(retired)

        task = asyncio.create_task(_delayed_close())
        self._retired_close_tasks.add(task)
        task.add_done_callback(self._retired_close_tasks.discard)

    async def _reset_stale_client(self, client: httpx.AsyncClient) -> None:
        """连接级故障后立即废弃池化客户端（移植自上游同名机制）。

        ConnectError/ConnectTimeout/PoolTimeout/RemoteProtocolError 意味着
        连接池本身已不可用：留在池里会让后续请求继续命中同一坏池（代理
        换网/上游断连后一连串失败直到池过期）。复用 _retire_clients_except
        的「立即摘池 + 延迟关闭」模式：在途流持有的引用仍能安全跑完，
        并发请求不会因一次连接失败被中断。
        """
        stale_keys = [k for k, c in self._clients.items() if c is client]
        if not stale_keys:
            return
        await self._retire_clients_except(set(self._clients) - set(stale_keys))

    @asynccontextmanager
    async def _lease_client(
        self, proxy_url: str | None
    ) -> AsyncIterator[httpx.AsyncClient]:
        while True:
            client = await self._get_client(proxy_url)
            async with self._get_client_lock():
                if self._closed:
                    raise RuntimeError("Transport is closed")
                if client in self._retired_clients:
                    continue
                self._active_clients[client] = self._active_clients.get(client, 0) + 1
                idle = self._client_idle.setdefault(client, asyncio.Event())
                idle.clear()
                break
        try:
            yield client
        finally:
            # No await: release remains deterministic during task cancellation.
            count = self._active_clients[client] - 1
            if count:
                self._active_clients[client] = count
            else:
                self._active_clients.pop(client)
                self._client_idle.pop(client).set()

    async def _get_client(self, proxy_url: str | None = None) -> httpx.AsyncClient:
        """获取（或创建）绑定指定出口代理的客户端；proxy_url=None 时使用全局默认代理。

        连接池上限对齐 Firefox network.http.max-persistent-connections-per-server
        = 6（每个代理出口对上游主机的持久连接数与真实浏览器一致；H2 多路复
        用下单连接可承载约 100 并发流，6 连接足够承载页面并发突发）。

        turn / turns / sstp 代理在此处解析为本地回环 SOCKS5（桥接子进程
        由 proxy_bridge 托管，首次冷启动放线程池，不阻塞事件循环）；
        客户端池以解析后的地址为键，同一桥接节点复用同一连接池。
        """
        if self._closed:
            raise RuntimeError("Transport is closed")
        effective_raw = self.proxy_url if proxy_url is None else (proxy_url or None)
        effective = (
            await resolve_proxy_url_async(effective_raw) if effective_raw else None
        )
        key = effective or ""
        client = self._clients.get(key)
        if client is not None and not client.is_closed:
            return client
        async with self._get_client_lock():
            if self._closed:
                raise RuntimeError("Transport is closed")
            client = self._clients.get(key)
            if client is not None and not client.is_closed:
                return client
            if _http2_enabled():
                _install_http2_ping_keepalive()
            # 显式构造 AsyncHTTPTransport：socket_options（TCP 保活）只在
            # transport 上接受（AsyncClient 不暴露该参数）；其余语义
            # （verify 共享 SSLContext / http2 降级 / limits）与原直建
            # AsyncClient 完全一致。
            transport = httpx.AsyncHTTPTransport(
                verify=_shared_ssl_context(),
                http1=True,
                http2=_http2_enabled(),
                proxy=effective,
                limits=httpx.Limits(
                    max_keepalive_connections=self._FIREFOX_MAX_CONNECTIONS,
                    max_connections=self._FIREFOX_MAX_CONNECTIONS
                    if _http2_enabled()
                    else self._H1_FALLBACK_MAX_CONNECTIONS,
                ),
                # TCP 保活（SO_KEEPALIVE + idle 30s/间隔 10s×6）：与 HTTP/2
                # PING 互补——H2 PING 穿透中间设备的应用层空闲计时器，TCP
                # 保活兜底操作系统级连接表项回收（长思考流可静默 >120s）。
                socket_options=_build_keepalive_socket_options(),
            )
            client = httpx.AsyncClient(
                timeout=httpx.Timeout(
                    self.timeout, connect=15.0, write=120.0, pool=30.0
                ),
                trust_env=False,
                transport=transport,
            )
            self._clients[key] = client
            return client

    async def _ensure_cors_preflight(
        self,
        *,
        url: str,
        rpc_headers: dict[str, str],
        client: httpx.AsyncClient,
    ) -> None:
        """像真实浏览器一样先发 CORS 预检 OPTIONS（结果按 Max-Age 缓存）。

        真实 AI Studio 页面脚本发 RPC（非简单请求：content-type 非 safelisted
        + authorization 等自定义头）前，浏览器必须先向同一 URL 发匿名 OPTIONS
        预检，并按 Access-Control-Max-Age 缓存（Firefox 上限 24h）。本项目
        主链路原先从不发预检——这是可观测的请求行为偏离，本方法补齐。

        形态对齐 waa-signer Go ensurePreflight：
        - 匿名（无 Cookie/Authorization）；
        - access-control-request-headers = 脚本设置头（非浏览器托管头）
          的小写字母序列表；
        - 预检头序同 Firefox 线缆序；预检失败仅告警不阻断主请求
          （浏览器语义下预检必成，失败属网络异常，阻断只会伤可用性）。

        预检与主请求共用连接池（连接层与 Go 匿名分池模型的差异已在
        docs/REQUEST_BEHAVIOR_ALIGNMENT.md 记录）。
        """
        if not _is_browser_rpc_target(url):
            return

        header_names = {str(k).lower() for k in rpc_headers}
        acr_names = sorted(
            name for name in header_names if name not in _BROWSER_MANAGED_HEADER_NAMES
        )
        acr_value = ",".join(acr_names)
        lowered = {str(k).lower(): str(v) for k, v in rpc_headers.items()}
        key = (client, url, lowered.get("origin", ""), acr_value)
        now = time.monotonic()
        expiry = self._preflight_cache.get(key)
        if expiry is not None and now < expiry:
            return

        if self._closed:
            raise RuntimeError("Transport is closed")
        state = self._preflight_locks.setdefault(key, _PreflightLock())
        state.users += 1
        try:
            async with state.lock:
                if self._closed:
                    raise RuntimeError("Transport is closed")
                if time.monotonic() < self._preflight_cache.get(key, 0):
                    return
                max_age = await self._send_cors_preflight(
                    url, lowered, acr_value, client
                )
                if client not in self._retired_clients and not self._closed:
                    now = time.monotonic()
                    if len(self._preflight_cache) >= 256:
                        self._preflight_cache = {
                            item: expiry
                            for item, expiry in self._preflight_cache.items()
                            if expiry > now
                        }
                        if len(self._preflight_cache) >= 256:
                            self._preflight_cache.pop(next(iter(self._preflight_cache)))
                    self._preflight_cache[key] = now + max_age
        finally:
            state.users -= 1
            if not state.users:
                self._preflight_locks.pop(key, None)

    async def _send_cors_preflight(
        self,
        url: str,
        lowered: dict[str, str],
        acr_value: str,
        client: httpx.AsyncClient,
    ) -> float:
        preflight_headers: list[tuple[str, str]] = [
            ("User-Agent", lowered.get("user-agent") or ""),
            ("Accept", "*/*"),
            ("Accept-Language", lowered.get("accept-language") or ""),
            ("Accept-Encoding", _firefox_accept_encoding()),
            ("Access-Control-Request-Method", "POST"),
            ("Access-Control-Request-Headers", acr_value),
            ("Referer", lowered.get("referer") or ""),
            ("Origin", lowered.get("origin") or ""),
            ("Sec-Fetch-Dest", "empty"),
            ("Sec-Fetch-Mode", "cors"),
            ("Sec-Fetch-Site", "same-site"),
            ("Priority", "u=4"),
            ("Te", "trailers"),
        ]
        preflight_headers = [
            (name, value) for name, value in preflight_headers if value
        ]

        max_age = self._PREFLIGHT_FALLBACK_MAX_AGE
        try:
            request = client.build_request("OPTIONS", url, headers=preflight_headers)
            timeouts = request.extensions.get("timeout")
            if timeouts is not None and timeouts.get("read") is None:
                timeouts["read"] = _AUX_READ_TIMEOUT
            # httpx automatically merges its cookie jar/default auth into
            # requests. Browser preflights must always be anonymous.
            request.headers.pop("cookie", None)
            request.headers.pop("authorization", None)
            resp = await client.send(request, stream=True, auth=None)
            _protect_response_close(resp)
            try:
                # Decode to EOF before trusting Max-Age, without retaining the
                # body. HTTPX's automatic EOF close now has the same ownership
                # as the foreground POST if the caller disconnects.
                async for _ in resp.aiter_bytes():
                    pass
            finally:
                with anyio.move_on_after(5, shield=True):
                    await resp.aclose()
            if not 200 <= resp.status_code < 300:
                logger.warning(
                    "CORS 预检返回 HTTP %d（不阻断主请求）: url=%s",
                    resp.status_code,
                    url,
                )
            else:
                raw_age = resp.headers.get("access-control-max-age")
                try:
                    parsed_age = float(raw_age) if raw_age else None
                except ValueError:
                    parsed_age = None
                if parsed_age is not None and math.isfinite(parsed_age):
                    max_age = max(0, min(parsed_age, self._PREFLIGHT_MAX_AGE_CAP))
                logger.debug(
                    "CORS 预检完成: url=%s, status=%d, max_age=%.0fs",
                    url,
                    resp.status_code,
                    max_age,
                )
        except Exception as e:
            logger.warning(
                "CORS 预检发送失败（不阻断主请求）: url=%s, error=%s",
                url,
                e,
            )
        return max_age

    async def send_request(
        self,
        *,
        url: str,
        headers: dict[str, str],
        body: str,
        auth_user: str = "0",
        tier: str | None = None,
        auth_file: str | None = None,
        cookies: dict[str, str] | None = None,
        proxy_url: str | None = None,
    ) -> tuple[int, bytes]:
        """Execute non-streaming HTTP request directly."""
        t0 = time.perf_counter()
        clean_headers, body_bytes, wire_headers, effective_proxy = (
            _prepare_wire_exchange(
                headers=headers,
                body=body,
                auth_user=auth_user,
                tier=tier,
                auth_file=auth_file,
                cookies=cookies,
                proxy_url=proxy_url,
                default_proxy=self.proxy_url,
            )
        )
        logger.debug(
            "发送请求: url=%s, body_len=%d, u/%s",
            url,
            len(body),
            auth_user,
        )
        async with self._lease_client(effective_proxy) as client:
            # 真实浏览器行为：首个（及缓存过期后的）跨域 RPC 前先发 CORS 预检
            await self._ensure_cors_preflight(
                url=url, rpc_headers=clean_headers, client=client
            )
            resp: httpx.Response | None = None
            try:
                request = _build_rpc_request(client, url, wire_headers, body_bytes)
                # Keep ownership before buffering the body. httpx's implicit
                # buffering can be cancelled before it returns a Response, so
                # its cleanup cannot be shielded by this transport otherwise.
                model_exchange = begin_model_exchange(url)
                resp = await client.send(request, stream=True, auth=None)
                _protect_response_close(resp)
                memory = current_request_memory.get()
                # BytesIO can hand off its internal immutable buffer via getvalue.
                with io.BytesIO() as body_buffer:
                    async for chunk in resp.aiter_bytes():
                        size = body_buffer.tell() + len(chunk)
                        if size > _MAX_NONSTREAM_BODY_BYTES:
                            raise UpstreamResponseSizeExceeded
                        if memory is not None:
                            memory.reserve_response(size)
                        body_buffer.write(chunk)
                    content = body_buffer.getvalue()
                # Set-Cookie 回写下放线程池（3.4）：逐账号读盘/写盘的同步 I/O
                # 若留在事件循环内会拖慢所有并发请求的首字延迟。与流式路径
                # 同款后台落盘，关停时由 _flush_cookie_persist 兜底排空。
                set_cookies = resp.headers.get_list("set-cookie")
                if set_cookies:
                    self._schedule_cookie_persist(set_cookies, auth_file, cookies)
                elapsed_ms = (time.perf_counter() - t0) * 1000
                logger.debug(
                    "请求完成: status=%d, 耗时=%.1fms, 响应长度=%d",
                    resp.status_code,
                    elapsed_ms,
                    len(content),
                )
                # 交换快照：成功与失败均采集（函数内部按 RPC 类型与保留策略
                # 决定落盘形态；httpx 最末请求头 multi_items 保真实线缆顺序）。
                # 门禁前置：辅助 RPC 成功 / 成功快照保留为 0 时无需构建
                # 头列表与派发线程（空跑 to_thread 约 78µs + 头拷贝分配）。
                if should_save_exchange(url, resp.status_code):
                    full_capture = want_full_upstream_response(
                        model_exchange, resp.headers.get("content-type", "")
                    )
                    full_response = (
                        content
                        if full_capture
                        and len(content) <= settings.upstream_capture_max_bytes
                        else None
                    )
                    await asyncio.to_thread(
                        save_upstream_exchange,
                        model_exchange=model_exchange,
                        url=url,
                        wire_headers=list(request.headers.multi_items()),
                        body=body,
                        status=resp.status_code,
                        response_sample=content,
                        response_headers=dict(resp.headers.multi_items()),
                        response_http_version=resp.http_version,
                        elapsed_ms=elapsed_ms,
                        proxy_url=effective_proxy,
                        full_response=full_response,
                        response_capture_reason="size_limit"
                        if full_capture and full_response is None
                        else "",
                    )
                return resp.status_code, content
            except (RequestMemoryLimitExceeded, UpstreamResponseSizeExceeded):
                raise
            except Exception as exc:
                err_detail = (
                    f"{type(exc).__name__}: {exc}" if str(exc) else type(exc).__name__
                )
                if isinstance(
                    exc,
                    (
                        httpx.ConnectTimeout,
                        httpx.ConnectError,
                        httpx.PoolTimeout,
                        httpx.RemoteProtocolError,
                    ),
                ):
                    # 连接级故障：废弃坏池，避免后续请求继续命中不可用连接。
                    with contextlib.suppress(Exception):
                        await self._reset_stale_client(client)
                logger.error(
                    "HTTP 请求失败: url=%s, proxy=%s, error=%s",
                    url,
                    _mask_proxy_url(effective_proxy),
                    err_detail,
                )
                raise TransportError(f"HTTP request failed: {err_detail}") from exc
            finally:
                if resp is not None:
                    with anyio.move_on_after(5, shield=True):
                        await resp.aclose()

    async def send_streaming_request(
        self,
        *,
        url: str,
        headers: dict[str, str],
        body: str,
        auth_user: str = "0",
        tier: str | None = None,
        auth_file: str | None = None,
        cookies: dict[str, str] | None = None,
        proxy_url: str | None = None,
    ) -> AsyncGenerator[tuple[str, object], None]:
        """Stream HTTP response chunks directly."""
        t0 = time.perf_counter()
        clean_headers, body_bytes, wire_headers, effective_proxy = (
            _prepare_wire_exchange(
                headers=headers,
                body=body,
                auth_user=auth_user,
                tier=tier,
                auth_file=auth_file,
                cookies=cookies,
                proxy_url=proxy_url,
                default_proxy=self.proxy_url,
            )
        )
        logger.debug("建立流式请求: url=%s, u/%s", url, auth_user)
        async with self._lease_client(effective_proxy) as client:
            # 真实浏览器行为：首个（及缓存过期后的）跨域 RPC 前先发 CORS 预检
            await self._ensure_cors_preflight(
                url=url, rpc_headers=clean_headers, client=client
            )
            resp = None
            capture: UpstreamResponseCapture | None = None
            try:
                req = _build_rpc_request(client, url, wire_headers, body_bytes)
                model_exchange = begin_model_exchange(url)
                resp = await client.send(req, stream=True, auth=None)
                _protect_response_close(resp)
                set_cookies = resp.headers.get_list("set-cookie")
                if set_cookies:
                    # 后台落盘：Google 上游普遍带滚动 Set-Cookie，
                    # 同步等待会把持锁磁盘 IO 排队进流式首字关键路径
                    self._schedule_cookie_persist(set_cookies, auth_file, cookies)
                yield ("status", resp.status_code)
                save_exchange = should_save_exchange(url, resp.status_code)
                if save_exchange and want_full_upstream_response(
                    model_exchange, resp.headers.get("content-type", "")
                ):
                    capture = UpstreamResponseCapture()
                head_sample = bytearray()
                async for chunk in resp.aiter_bytes():
                    if not chunk:
                        continue
                    if capture is not None:
                        await capture.feed(chunk)
                    sample = chunk[: 65536 - len(head_sample)]
                    head_sample.extend(sample)
                    if resp.status_code == 200:
                        yield ("chunk", chunk)
                    else:
                        if sample:
                            yield ("chunk", sample)
                        if len(head_sample) >= 65536 and (
                            capture is None or capture.reason
                        ):
                            break
                    del chunk, sample
                if save_exchange:
                    full_response = (
                        await capture.finish() if capture is not None else None
                    )
                    save = partial(
                        save_upstream_exchange,
                        model_exchange=model_exchange,
                        url=url,
                        wire_headers=list(req.headers.multi_items()),
                        body=body,
                        status=resp.status_code,
                        response_sample=bytes(head_sample),
                        response_headers=dict(resp.headers.multi_items()),
                        response_http_version=resp.http_version,
                        elapsed_ms=(time.perf_counter() - t0) * 1000,
                        proxy_url=effective_proxy,
                        full_response=full_response,
                        response_capture_reason=capture.reason
                        if capture is not None
                        else "",
                    )
                    if capture is None:
                        await asyncio.to_thread(save)
                    else:
                        await run_upstream_capture_io(save)

            except Exception as exc:
                err_detail = (
                    f"{type(exc).__name__}: {exc}" if str(exc) else type(exc).__name__
                )
                if isinstance(
                    exc,
                    (
                        httpx.ConnectTimeout,
                        httpx.ConnectError,
                        httpx.PoolTimeout,
                        httpx.RemoteProtocolError,
                    ),
                ):
                    # 连接级故障：废弃坏池，避免后续请求继续命中不可用连接。
                    with contextlib.suppress(Exception):
                        await self._reset_stale_client(client)
                logger.warning(
                    "流式传输异常: url=%s, proxy=%s, error=%s",
                    url,
                    _mask_proxy_url(effective_proxy),
                    err_detail,
                )
                yield ("error", err_detail)
            finally:
                if capture is not None:
                    capture.close()
                if resp is not None:
                    # Starlette disconnects use level cancellation: without a
                    # shield, HTTP/2 connection cleanup is cancelled at its next
                    # await and the pool can accumulate unusable leases.
                    with anyio.move_on_after(5, shield=True):
                        await resp.aclose()
