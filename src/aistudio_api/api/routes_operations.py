"""Request history, proxy diagnostics and readiness for operators."""

from __future__ import annotations

import asyncio
import hashlib
import json
import os
import re
import ssl
import threading
import time
from collections.abc import Iterator
from contextlib import ExitStack, suppress
from functools import partial
from typing import Any, BinaryIO

import anyio
import httpx
from fastapi import APIRouter, HTTPException, Query
from fastapi.responses import JSONResponse, Response, StreamingResponse
from pydantic import BaseModel
from starlette.requests import ClientDisconnect
from starlette.types import Receive, Scope, Send

from aistudio_api.api.responses import ReportResponse
from aistudio_api.api.state import runtime_state
from aistudio_api.config import settings
from aistudio_api.infrastructure.gateway.model_defaults import get_local_waa_server
from aistudio_api.infrastructure.request_context import (
    active_request_count,
    active_request_snapshot,
    active_requests,
)
from aistudio_api.infrastructure.request_history import (
    HistoryExportStopped,
    RequestHistoryFilters,
    request_history,
)
from aistudio_api.infrastructure.utils.client_dump import (
    _HEADER_LIMIT as _CAPTURE_HEADER_PROBE,
    client_body_chunks,
    preview_client_body,
    split_client_dump,
)
from aistudio_api.infrastructure.utils.common import drain_finalizer
from aistudio_api.infrastructure.utils.log_files import read_log_history
from aistudio_api.infrastructure.utils.logger import _mask_json_value, get_dump_dir
from aistudio_api.infrastructure.utils.redaction import redact_text
from aistudio_api.infrastructure.utils.upstream_dump import (
    clear_upstream_snapshots,
    matches_model_exchange,
    read_upstream_snapshot_preview,
    upstream_snapshot_stats,
)

router = APIRouter(prefix="/api")
_statistics_worker = anyio.CapacityLimiter(1)
_history_export_slot = anyio.CapacityLimiter(1)
_capture_reader = anyio.CapacityLimiter(1)
_log_history_reader = anyio.CapacityLimiter(2)
_CAPTURE_STREAM_THRESHOLD = 256 * 1024
_LEGACY_CAPTURE_LIMIT = 8 * 1024 * 1024
_CLIENT_CAPTURE_NOTE = "客户端请求正文按接收原文保存，未经协议转换或正文脱敏；请求头及查询串中的凭据已打码。流式响应不保存正文。"


@router.get("/requests")
async def list_requests(
    page: int = Query(1, ge=1),
    page_size: int = Query(50, ge=1, le=200),
    model: str = "",
    account_id: str = "",
    key_id: str = "",
    result: str = "",
    search: str = Query("", max_length=256),
    since: float = Query(0, ge=0),
    until: float = Query(0, ge=0),
    protocol: str = "",
    retried: bool = False,
    min_elapsed_ms: float = Query(0, ge=0),
    summary: bool = False,
) -> dict[str, object]:
    return await asyncio.to_thread(
        request_history().query,
        page=page,
        page_size=page_size,
        model=model,
        account_id=account_id,
        key_id=key_id,
        result=result,
        search=search,
        since=since,
        until=until,
        protocol=protocol,
        retried=retried,
        min_elapsed_ms=min_elapsed_ms,
        summary=summary,
    )


class _HistoryExportResponse(Response):
    media_type = "application/json"

    def __init__(self, filters: RequestHistoryFilters, items_only: bool) -> None:
        super().__init__()
        self.filters = filters
        self.items_only = items_only

    async def __call__(self, scope: Scope, receive: Receive, send: Send) -> None:
        try:
            _history_export_slot.acquire_nowait()
        except anyio.WouldBlock:
            await JSONResponse(
                {"detail": "已有请求历史正在导出，请稍后重试。"},
                status_code=429,
                headers={"Retry-After": "1", "Cache-Control": "no-store"},
            )(scope, receive, send)
            return
        with ExitStack() as cleanup:
            cleanup.callback(_history_export_slot.release)
            stop = threading.Event()
            worker = asyncio.create_task(
                anyio.to_thread.run_sync(
                    request_history().export, self.filters, self.items_only, stop
                )
            )
            tasks: list[asyncio.Task[Any]] = [worker]
            peer = None
            if _bodyless_history_download(scope):
                peer = asyncio.create_task(_wait_for_history_disconnect(receive))
                tasks.append(peer)
            try:
                finished, _ = await asyncio.wait(
                    tasks, return_when=asyncio.FIRST_COMPLETED
                )
            finally:
                # The worker may still be writing or may already own a finished
                # spool. Join it even on repeated host cancellation, then close
                # the spool before returning the slot.
                stop.set()
                if peer is not None:
                    peer.cancel()
                cancelled = await drain_finalizer(
                    asyncio.gather(*tasks, return_exceptions=True)
                )
                if not worker.cancelled() and worker.exception() is None:
                    cleanup.callback(worker.result().file.close)
                if cancelled:
                    raise cancelled

            if peer is not None and (peer in finished or not peer.cancelled()):
                peer.result()  # A broken receive is not a reported disconnect.
                with suppress(HistoryExportStopped):
                    worker.result()  # Preserve unrelated reader/spool errors.
                raise ClientDisconnect

            # Starlette's streaming response now owns receive; no rival listener.
            export = worker.result()
            await StreamingResponse(
                iter(lambda: export.file.read(64 * 1024), b""),
                media_type=self.media_type,
                headers={
                    "Content-Length": str(export.size),
                    "Cache-Control": "no-store",
                    "X-AIStudio-Export-Count": str(export.count),
                    "X-AIStudio-Export-Total": str(export.total),
                },
            )(scope, receive, send)


def _bodyless_history_download(scope: Scope) -> bool:
    # Receiving early can solicit 100 Continue or drain an upload. Leave such
    # requests to StreamingResponse. HTTP/2+ can carry DATA without a length.
    empty = False
    for name, value in scope.get("headers", ()):
        name = name.lower()
        if name in (b"expect", b"transfer-encoding"):
            return False
        if name == b"content-length":
            if value.strip() != b"0":
                return False
            empty = True
    return empty or scope.get("http_version") in ("1.0", "1.1")


async def _wait_for_history_disconnect(receive: Receive) -> None:
    while (await receive())["type"] != "http.disconnect":
        pass


@router.get("/requests/export", response_class=JSONResponse)
async def export_requests(
    since: float = Query(0, ge=0),
    until: float = Query(0, ge=0),
    model: str = "",
    result: str = "",
    account_id: str = "",
    key_id: str = "",
    search: str = Query("", max_length=256),
    protocol: str = "",
    retried: bool = False,
    min_elapsed_ms: float = Query(0, ge=0),
    items_only: bool = False,
) -> Response:
    return _HistoryExportResponse(
        RequestHistoryFilters(
            since=since,
            until=until,
            model=model,
            result=result,
            account_id=account_id,
            key_id=key_id,
            search=search,
            protocol=protocol,
            retried=retried,
            min_elapsed_ms=min_elapsed_ms,
        ),
        items_only,
    )


@router.get("/requests/upstream-snapshots")
async def upstream_snapshot_inventory() -> dict[str, object]:
    """上游交换快照库存（成功/错误条数、总字节、保留条数配置）。"""
    return await asyncio.to_thread(upstream_snapshot_stats)


@router.delete("/requests/upstream-snapshots")
async def clear_upstream_snapshot_files(
    scope: str = Query("all", pattern="^(all|success)$"),
) -> dict[str, object]:
    """手动清理上游交换快照（scope=all 全部 / success 仅成功快照，错误现场保留）。"""
    removed = await asyncio.to_thread(clear_upstream_snapshots, scope)
    return {"ok": True, "scope": scope, "removed": removed}


@router.get("/requests/active")
async def list_active_requests(summary: bool = False) -> dict[str, object]:
    def _snapshot() -> list[dict[str, object]]:
        masked = _mask_json_value(active_requests(summary=summary))
        return masked if isinstance(masked, list) else []

    # asdict 全量快照 + 递归脱敏是毫秒级纯 CPU：并发流式请求越多（events/
    # attempts 满额），面板轮询期间的事件循环停顿越长，必须下放线程池。
    records = await asyncio.to_thread(_snapshot)
    return {"items": records, "total": len(records)}


@router.get("/requests/stats", response_model=dict[str, object])
async def request_statistics(
    since: float = Query(0, ge=0),
    until: float = Query(0, ge=0),
    model: str = "",
    account_id: str = "",
    lookback_hours: int = Query(24, ge=1, le=336),
) -> ReportResponse:
    def _render() -> ReportResponse:
        try:
            result = request_history().dashboard_metrics(
                since=since,
                until=until,
                lookback_hours=lookback_hours,
                model=model,
                account_id=account_id,
            )
        except ValueError as exc:
            raise HTTPException(400, str(exc)) from exc
        return ReportResponse(
            {
                **result,
                "history_days": settings.history_days,
                "history_enabled": settings.request_history,
                "active": active_request_count(),
            }
        )

    # Keep encoding large reports on the same bounded worker as aggregation.
    return await anyio.to_thread.run_sync(_render, limiter=_statistics_worker)


@router.get("/requests/options")
async def request_options() -> dict[str, object]:
    from aistudio_api.infrastructure.gateway.model_defaults import (
        get_configured_api_key_items,
    )

    def _collect_options() -> dict[str, object]:
        result = request_history().options()
        service = runtime_state.account_service
        result["accounts"] = (
            [
                {"id": account.id, "name": account.email or account.name or account.id}
                for account in service.list_accounts()
            ]
            if service
            else []
        )
        result["key_names"] = {
            hashlib.sha256(str(item.get("key") or "").encode()).hexdigest()[:12]: str(
                item.get("name") or "API Key"
            )
            for item in get_configured_api_key_items()
        } | {"admin": "管理员"}
        return result

    return await asyncio.to_thread(_collect_options)


@router.get("/requests/{request_id}/payload", response_model=None)
async def request_payload(
    request_id: str, preview: bool = False, download: bool = False
) -> dict[str, object] | Response:
    if not re.fullmatch(r"req_[A-Za-z0-9_-]{1,100}", request_id):
        raise HTTPException(400, "请求 ID 格式无效")
    record = await asyncio.to_thread(request_history().get, request_id)
    if record is None:
        raise HTTPException(404, "请求记录不存在或已过保留期")

    def read() -> dict[str, object] | Response:
        target = get_dump_dir() / f"{request_id}.json"
        source: BinaryIO | None = None
        try:
            source = target.open("rb")
            size = os.fstat(source.fileno()).st_size
            max_bytes = (
                settings.max_request_bytes * 6 + settings.dump_max_bytes * 32 + 65536
            )
            if size > max_bytes:
                return {
                    "available": False,
                    "note": "转储超过当前读取上限，请在服务器端查看。",
                }
            stream = (
                split_client_dump(source, extended=size > _LEGACY_CAPTURE_LIMIT)
                if size > _CAPTURE_STREAM_THRESHOLD
                else None
            )
            if stream is not None:
                payload, offset = stream
                if preview and not download:
                    body, clipped = preview_client_body(source, offset)
                    safe = _capture_payload(payload, body, clipped=clipped)
                    # Encode expanded response metadata on this reader worker.
                    return (
                        JSONResponse(safe) if offset > _CAPTURE_HEADER_PROBE else safe
                    )
                safe = _capture_payload(payload, None)
                response = _stream_capture_body(
                    source, offset, safe, request_id, download
                )
                source = None
                return response
            if size > min(_LEGACY_CAPTURE_LIMIT, max_bytes):
                return {
                    "available": False,
                    "note": "旧格式转储超过页面读取上限，请在服务器端查看。",
                }
            source.seek(0)
            read_limit = min(_LEGACY_CAPTURE_LIMIT, max_bytes)
            content = source.read(min(size, read_limit) + 1)
            if len(content) > read_limit:
                return {"available": False, "note": "转储文件正在变化，请稍后重试。"}
            payload = json.loads(content)
            del content
            raw_client = (
                payload.get("client_request") if isinstance(payload, dict) else None
            )
            body = (
                raw_client.pop("body", None) if isinstance(raw_client, dict) else None
            )
            clipped = (
                preview and not download and isinstance(body, str) and len(body) > 32768
            )
            if clipped and isinstance(body, str):
                body = body[:32768]
            safe = _capture_payload(payload, body, clipped=clipped)
            if download:
                client = _capture_client(safe)
                return JSONResponse(
                    client, headers=_capture_download_headers(request_id)
                )
            # Large legacy views also render their JSON in the worker thread.
            return JSONResponse(safe) if size > _CAPTURE_STREAM_THRESHOLD else safe
        except FileNotFoundError:
            return {
                "available": False,
                "note": "此请求未采集正文，或转储已过保留期。可在日志与调试中为后续请求开启文件转储。",
            }
        except (OSError, ValueError, RecursionError):
            return {"available": False, "note": "转储文件暂时不可读取。"}
        finally:
            if source is not None:
                source.close()

    result = await anyio.to_thread.run_sync(read, limiter=_capture_reader)
    if download and isinstance(result, dict):
        raise HTTPException(404, str(result.get("note") or "无客户端转储"))
    return result


def _capture_payload(
    payload: object, body: object, *, clipped: bool = False
) -> dict[str, object]:
    client = payload.pop("client_request", None) if isinstance(payload, dict) else None
    safe = _mask_json_value(payload)
    note = (
        "旧版正文已脱敏并重新序列化，不是逐字原文；后续请求开启文件转储后可保留原文。"
    )
    if (
        isinstance(safe, dict)
        and isinstance(client, dict)
        and client.get("source") == "client"
    ):
        safe_client = _mask_json_value(client)
        if isinstance(safe_client, dict):
            safe_client["body"] = body
            if clipped:
                safe_client["preview_truncated"] = True
            safe["client_request"] = safe_client
            note = _CLIENT_CAPTURE_NOTE
    return {"available": True, "note": note, "payload": safe}


def _capture_client(result: dict[str, object]) -> dict[str, object]:
    payload = result.get("payload")
    client = payload.get("client_request") if isinstance(payload, dict) else None
    if not isinstance(client, dict):
        raise HTTPException(404, "此请求没有保存客户端原文")
    return client


def _capture_download_headers(request_id: str) -> dict[str, str]:
    return {
        "Content-Disposition": f'attachment; filename="{request_id}.client.json"',
        "Cache-Control": "no-store",
    }


class _CaptureFileResponse(StreamingResponse):
    def __init__(
        self, source: BinaryIO, chunks: Iterator[bytes], headers: dict[str, str]
    ) -> None:
        super().__init__(chunks, media_type="application/json", headers=headers)
        self.source = source

    async def __call__(self, scope: Scope, receive: Receive, send: Send) -> None:
        try:
            await super().__call__(scope, receive, send)
        finally:
            self.source.close()


def _stream_capture_body(
    source: BinaryIO,
    offset: int,
    result: dict[str, object],
    request_id: str,
    download: bool,
) -> StreamingResponse:
    client = _capture_client(result)
    client.pop("body", None)
    header = json.dumps(
        client if download else result, ensure_ascii=False, separators=(",", ":")
    ).encode()
    suffix = b"}" if download else b"}}}"

    def chunks() -> Iterator[bytes]:
        yield header[: -len(suffix)] + b',"body":"'
        yield from client_body_chunks(source, offset)
        yield b'"' + suffix

    return _CaptureFileResponse(
        source,
        chunks(),
        _capture_download_headers(request_id)
        if download
        else {"Cache-Control": "no-store"},
    )


@router.get("/requests/{request_id}/upstream")
async def request_upstream_exchange(
    request_id: str, download: bool = Query(False)
) -> Response:
    """上游交换快照（URL/脱敏头/wire 体/响应样本与响应头）。

    成功与失败请求均可能存在快照。重试场景下同一 request_id 会同时
    留下失败现场（``<id>.upstream.json``）与最终成功快照
    （``<id>.upstream.ok.json``）：优先展示与最后一次模型调用标记匹配的快照。
    未采集到匹配快照时仍可查看保留的交换记录。download=1 时以 attachment 形式
    返回 JSON 文件（文件名 ``<request_id>.upstream.json``），用于
    离线排查与共享。大请求的页面预览只读取请求体开头。
    """
    if not re.fullmatch(r"req_[A-Za-z0-9_-]{1,100}", request_id):
        raise HTTPException(400, "请求 ID 格式无效")
    record = await asyncio.to_thread(request_history().get, request_id)
    if record is None:
        raise HTTPException(404, "请求记录不存在或已过保留期")

    # Local HTTP status only defines the legacy / unmatched fallback order.
    final_status = record.get("status_code")
    record_success = isinstance(final_status, int) and 200 <= final_status < 300
    order = (
        (".upstream.ok.json", ".upstream.json")
        if record_success
        else (".upstream.json", ".upstream.ok.json")
    )

    ordinal = record.get("last_model_exchange")
    marker = f"{request_id}:{ordinal}" if type(ordinal) is int and ordinal > 0 else None
    fallback_note = "保留的交换快照未确认对应最后一次模型调用。"

    def read() -> Response:
        dump_dir = get_dump_dir()
        unreadable_fallback = False
        # Try an exact match first, then keep the historical file/preview order.
        for target in (marker, None) if marker else (None,):
            for suffix in order:
                source = None
                matched = False
                try:
                    source = (dump_dir / f"{request_id}{suffix}").open("rb")
                    if target is not None:
                        matched = matches_model_exchange(source, target)
                        if not matched:
                            continue
                    fallback = marker is not None and not matched
                    if download:
                        # The response owns this same file even if its path is replaced.
                        response = _CaptureFileResponse(
                            source,
                            iter(partial(source.read, 65536), b""),
                            {
                                "Content-Disposition": f'attachment; filename="{request_id}.upstream.json"',
                                "Content-Length": str(
                                    os.fstat(source.fileno()).st_size
                                ),
                                **(
                                    {"X-AIStudio-Snapshot-Match": "fallback"}
                                    if fallback
                                    else {}
                                ),
                            },
                        )
                        source = None
                        return response
                    preview = read_upstream_snapshot_preview(
                        source, legacy_max_bytes=settings.dump_max_bytes * 4 + 65536
                    )
                    if fallback:
                        preview["note"] = (
                            str(preview.get("note") or "") + " " + fallback_note
                        ).strip()
                    return Response(
                        content=json.dumps(preview, ensure_ascii=False, indent=1),
                        media_type="application/json",
                    )
                except (OSError, ValueError):
                    if matched and not download:
                        return JSONResponse(
                            {
                                "available": False,
                                "note": "最后一次模型调用的快照暂时无法预览。",
                            }
                        )
                    if source is not None and marker and target is None:
                        unreadable_fallback = True
                finally:
                    if source is not None:
                        source.close()
        if download:
            raise HTTPException(404, "此请求无上游交换快照")
        return JSONResponse(
            {
                "available": False,
                "note": "快照暂时无法预览。" + fallback_note
                if unreadable_fallback
                else "此请求无上游交换快照（成功快照超保留条数被淘汰，或辅助 RPC 成功形态不采集）。",
            }
        )

    return await anyio.to_thread.run_sync(read, limiter=_capture_reader)


@router.get("/requests/{request_id}")
async def get_request(request_id: str) -> dict[str, object]:
    record = active_request_snapshot(request_id)
    if record is not None:
        safe = _mask_json_value(record)
        return safe if isinstance(safe, dict) else {}
    record = await asyncio.to_thread(request_history().get, request_id)
    if record is None:
        raise HTTPException(404, "请求记录不存在或已过保留期")
    return record


@router.delete("/requests")
async def clear_requests() -> dict[str, object]:
    return {"removed": await asyncio.to_thread(request_history().clear)}


@router.get("/logs/history")
async def historical_logs(
    level: str = "INFO",
    search: str = Query("", max_length=256),
    request_id: str = "",
    page: int = Query(1, ge=1),
    page_size: int = Query(100, ge=1, le=500),
    category: str = "model",
    model: str = "",
    account_id: str = "",
    order: str = "desc",
) -> dict[str, object]:
    return await anyio.to_thread.run_sync(
        partial(
            read_log_history,
            level=level.upper(),
            search=search,
            request_id=request_id,
            page=page,
            page_size=page_size,
            category=category,
            model=model,
            account_id=account_id,
            order=order,
        ),
        limiter=_log_history_reader,
    )


@router.get("/proxies")
async def list_proxies() -> dict[str, object]:
    from aistudio_api.infrastructure.proxy_bridge import bridge_status

    service = runtime_state.account_service
    accounts = service.list_accounts() if service else []
    status = bridge_status()
    return {
        "global_proxy": redact_text(settings.proxy_url or ""),
        "signer": redact_text(str(get_local_waa_server().get("url") or "")),
        "bridge": {
            "available": status["available"],
            "binary": status["binary"],
            "idle_minutes": status["idle_minutes"],
            "instances": status["instances"],
        },
        "accounts": [
            {
                "account_id": a.id,
                "name": a.name,
                "enabled": a.enabled,
                "source": "account"
                if a.proxy_url
                else "global"
                if settings.proxy_url
                else "direct",
                "proxy": redact_text(a.proxy_url or settings.proxy_url or ""),
            }
            for a in accounts
        ],
    }


class ProxyTestRequest(BaseModel):
    account_id: str | None = None
    proxy_url: str | None = None


@router.post("/proxies/test")
async def test_proxy(req: ProxyTestRequest) -> dict[str, object]:
    from aistudio_api.infrastructure.account.cookie_parser import normalize_proxy_url
    from aistudio_api.infrastructure.proxy_bridge import (
        ProxyBridgeError,
        resolve_proxy_url_async,
    )

    proxy = settings.proxy_url
    if req.account_id:
        service = runtime_state.account_service
        account = service.get_account(req.account_id) if service else None
        if account is None:
            raise HTTPException(404, "账号不存在")
        proxy = account.proxy_url or settings.proxy_url
    elif req.proxy_url is not None:
        proxy = normalize_proxy_url(req.proxy_url) if req.proxy_url.strip() else None
        if req.proxy_url.strip() and not proxy:
            raise HTTPException(400, "代理地址无效")

    # turn/turns/sstp 需先拉起桥接子进程转换为本地 SOCKS5；冷启动失败
    # 直接把可操作的中文指引返回给面板（fail-closed，不静默改直连测试）。
    try:
        resolved_proxy = await resolve_proxy_url_async(proxy)
    except ProxyBridgeError as exc:
        raise HTTPException(400, str(exc)) from exc

    async def check(name: str, url: str) -> dict[str, object]:
        start = time.perf_counter()
        try:
            async with httpx.AsyncClient(
                proxy=resolved_proxy, trust_env=False, timeout=8, follow_redirects=False
            ) as client:
                response = await client.get(url)
                result: dict[str, object] = {
                    "name": name,
                    "ok": response.status_code < 400,
                    "status_code": response.status_code,
                }
                if name == "出口 IP" and response.is_success:
                    value = response.json().get("ip", "")
                    result["ip"] = str(value)[:64]
        except Exception as exc:
            result = {"name": name, "ok": False, "error": redact_text(str(exc))[:300]}
        result["elapsed_ms"] = round((time.perf_counter() - start) * 1000, 1)
        return result

    checks = await asyncio.gather(
        check("Google 网络", "https://www.google.com/generate_204"),
        check("AI Studio", "https://aistudio.google.com/"),
        check("出口 IP", "https://api.ipify.org?format=json"),
    )
    return {
        "proxy": redact_text(proxy or ""),
        "effective_proxy": redact_text(resolved_proxy or ""),
        "checks": checks,
        "ok": all(c["ok"] for c in checks),
    }


@router.get("/ready")
async def readiness() -> JSONResponse:
    service, rotator = runtime_state.account_service, runtime_state.rotator
    accounts = service.list_accounts() if service else []
    available = sum(
        1
        for a in accounts
        if a.enabled and rotator and rotator.is_account_available(a.id)
    )
    # 本地签名引擎（127.0.0.1:8081）是唯一签名方式：探活直连本机
    # 回环，不走出站代理（代理只会把回环请求发往代理侧的 localhost）。
    health_url = str(get_local_waa_server().get("url") or "").rstrip("/") + "/health"
    signer_ok = False
    signer_starting = runtime_state.signer_starting
    if not signer_starting:
        try:
            # HTTPX 构造客户端时就加载 CA。仅这个不跟随重定向的明文请求
            # 不会使用 TLS；地址若改变，仍交给 HTTPX 选择默认受信 CA。
            verify = (
                ssl.SSLContext(ssl.PROTOCOL_TLS_CLIENT)
                if health_url == "http://127.0.0.1:8081/health"
                else True
            )
            async with httpx.AsyncClient(
                timeout=3, trust_env=False, follow_redirects=False, verify=verify
            ) as client:
                response = await client.get(health_url)
                signer_ok = response.is_success
        except httpx.HTTPError:
            pass
    ready = bool(runtime_state.client and available and signer_ok)
    return JSONResponse(
        {
            "ready": ready,
            "available_accounts": available,
            "signer_ok": signer_ok,
            "signer_starting": signer_starting,
            "history_enabled": settings.request_history,
            "history_days": settings.history_days,
            "max_concurrent_requests": settings.max_concurrent_requests,
            "inflight_memory_bytes": settings.inflight_memory_bytes,
            "request_timeout": settings.request_timeout,
        },
        status_code=200 if ready else 503,
        headers={"Cache-Control": "no-store"},
    )
