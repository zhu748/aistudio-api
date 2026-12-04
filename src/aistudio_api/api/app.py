"""FastAPI application entrypoint."""

from __future__ import annotations

import argparse
import asyncio
import logging
import os
import time
from contextlib import asynccontextmanager, suppress
from pathlib import Path
from typing import TYPE_CHECKING

import httpx
from fastapi import Depends, FastAPI, HTTPException, Request
from fastapi.exception_handlers import (
    http_exception_handler as default_http_exception_handler,
)
from fastapi.exceptions import RequestValidationError
from fastapi.responses import FileResponse, JSONResponse, Response
from fastapi.staticfiles import StaticFiles
from pydantic import BaseModel
from starlette.exceptions import HTTPException as StarletteHTTPException

from aistudio_api.application.api_service_gemini import classify_gemini_error_payload
from aistudio_api.application.compat_service import build_compat_error_response
from aistudio_api.config import settings
from aistudio_api.infrastructure.gateway.client import AIStudioClient
from aistudio_api.infrastructure.gateway.model_defaults import (
    get_configured_logging_settings,
)
from aistudio_api.infrastructure.gateway.model_discovery import model_discovery
from aistudio_api.infrastructure.utils.logger import (
    get_logger,
    setup_logging,
)

from .dependencies import require_api_key, require_web_auth
from .request_middleware import RequestMiddleware
from .request_resume import ATTACH_PATH, ResumeRegistry
from .routes_account_imports import router as account_imports_router
from .routes_accounts import router as accounts_router
from .routes_compat import router as compat_router
from .routes_config import (
    protected_router as config_protected_router,
    public_router as config_public_router,
)
from .routes_gemini import router as gemini_router
from .routes_logs import (
    protected_router as logs_protected_router,
    public_router as logs_public_router,
)
from .routes_models import router as models_router
from .routes_operations import router as operations_router
from .routes_signer import (
    protected_router as signer_protected_router,
    public_router as signer_public_router,
)
from .routes_system import (
    protected_router as system_protected_router,
    public_router as system_public_router,
)
from .state import runtime_state

if TYPE_CHECKING:
    from aistudio_api.application.account_rotator import AccountRotator
    from aistudio_api.application.account_service import AccountService
    from aistudio_api.application.env_account_injector import EnvInjectionReport
    from aistudio_api.infrastructure.account.account_store import AccountStore

_log_cfg = get_configured_logging_settings()
setup_logging(str(_log_cfg.get("level", "INFO")))
logger = get_logger("server")


async def _pooled_probe_client(
    pool: dict[str, httpx.AsyncClient], proxy_url: str | None
) -> httpx.AsyncClient:
    """Reuse a probe client for each proxy, including the global default."""
    key = proxy_url or ""
    existing = pool.get(key)
    if existing is not None:
        return existing
    from aistudio_api.infrastructure.proxy_bridge import resolve_effective_proxy_async

    resolved = await resolve_effective_proxy_async(proxy_url)
    # Proxy resolution can yield. Recheck before loading TLS certificates
    # and constructing the client. No await separates the check and insert.
    existing = pool.get(key)
    if existing is None:
        existing = httpx.AsyncClient(timeout=8.0, proxy=resolved, follow_redirects=True)
        pool[key] = existing
    return existing


async def _init_core_services(
    client: AIStudioClient,
) -> tuple[AccountStore, AccountService, AccountRotator, EnvInjectionReport]:
    """初始化核心服务（账号存储/服务/调度器 + 环境变量 Cookie 注入）。

    返回 (account_store, account_service, rotator, env_report)；调用方
    负责 runtime_state 赋值与后台任务派生。
    """
    from aistudio_api.application.account_rotator import init_rotator
    from aistudio_api.application.account_service import AccountService
    from aistudio_api.application.env_account_injector import inject_env_accounts
    from aistudio_api.infrastructure.account.account_store import AccountStore

    def load_accounts() -> tuple[
        AccountStore, AccountRotator, EnvInjectionReport, Path | None
    ]:
        store = AccountStore()
        report = inject_env_accounts(store)
        return store, init_rotator(store), report, store.get_active_auth_path()

    account_store, rotator, env_report, active_auth_path = await asyncio.to_thread(
        load_accounts
    )
    account_service = AccountService(account_store)
    if env_report.total:
        logger.info(
            "环境变量账号注入完成: 共 %d 条（新建=%d, 更新=%d, 清理=%d）",
            env_report.total,
            len(env_report.created_ids),
            len(env_report.updated_ids),
            len(env_report.pruned_ids),
        )

    if active_auth_path is not None:
        await client.switch_auth(str(active_auth_path))
    accounts = account_store.list_accounts()
    logger.info(
        "服务启动完成: port=%d, 账号数=%d",
        settings.port,
        len(accounts),
    )
    if logger.isEnabledFor(logging.DEBUG):
        logger.debug(
            "账号列表: %s",
            [
                f"{a.id}(u/{a.auth_user},tier={a.tier},enabled={a.enabled})"
                for a in accounts
            ],
        )
    return account_store, account_service, rotator, env_report


async def _auto_refresh_tiers(
    account_store: AccountStore,
) -> None:
    """启动时校验账号邮箱与订阅等级（并发 4 路、按代理分池探活）。"""

    from aistudio_api.infrastructure.account.cookie_parser import (
        load_cookies_from_auth_file,
        probe_account_benefit_tier,
        probe_account_email,
    )

    now_ts = time.time()
    accounts_to_check = [
        a
        for a in account_store.list_accounts()
        if not a.email
        or (a.tier_checked_at is None)
        or (now_ts - (a.tier_checked_at or 0) > 86400 * 3)
    ]
    if not accounts_to_check:
        return

    logger.info("校验账号邮箱与订阅等级: 待检测=%d", len(accounts_to_check))
    upgraded_count = 0
    checked_count = 0

    # 按代理分池的探活客户端：绑定独立代理的账号各走各的出口。
    # turn/turns/sstp 先解析为本地回环 SOCKS5（桥接子进程冷启动放
    # 线程池），解析失败抛错 → _check_one 捕获后跳过该账号（fail-
    # closed，绝不静默改直连）。同一代理经 _pooled_probe_client 共享客户端。
    probe_clients: dict[str, httpx.AsyncClient] = {}

    def _load_probe_cookies(account_id: str) -> dict[str, str]:
        return load_cookies_from_auth_file(account_store.get_auth_path(account_id))

    pending = iter(accounts_to_check)

    async def _check_accounts() -> None:
        nonlocal checked_count, upgraded_count
        for a in pending:
            try:
                cdict = await asyncio.to_thread(_load_probe_cookies, a.id)
                if not cdict:
                    continue
                checked_count += 1
                probe_client = await _pooled_probe_client(
                    probe_clients, getattr(a, "proxy_url", None)
                )
                if not a.email:
                    email = await probe_account_email(
                        cdict,
                        auth_user=a.auth_user or "0",
                        client=probe_client,
                    )
                    if email:
                        await asyncio.to_thread(
                            account_store.update_account_email, a.id, email
                        )
                tier = await probe_account_benefit_tier(
                    cdict, auth_user=a.auth_user or "0", client=probe_client
                )
                resolved_tier = tier or "Free"
                previous_tier = a.tier
                await asyncio.to_thread(
                    account_store.update_account_tier,
                    a.id,
                    resolved_tier,
                    checked_at=now_ts,
                )
                if resolved_tier != "Free" and previous_tier == "Free":
                    upgraded_count += 1
                    logger.info(
                        "账号订阅等级更新: id=%s (u/%s) -> %s",
                        a.id,
                        a.auth_user,
                        resolved_tier,
                    )
            except Exception as e:
                logger.debug("账号 %s 订阅检测失败: %s", a.id, e)

    try:
        async with asyncio.TaskGroup() as workers:
            for _ in range(min(4, len(accounts_to_check))):
                workers.create_task(_check_accounts())
    finally:
        for probe_client in probe_clients.values():
            with suppress(Exception):
                await probe_client.aclose()

    logger.info(
        "账号校验完成: 已检测=%d, 付费升级=%d",
        checked_count,
        upgraded_count,
    )


async def _cookie_rotation_loop(
    account_store: AccountStore,
    account_service: AccountService,
    rotator: AccountRotator,
    client: AIStudioClient,
) -> None:
    """后台定时轮换账号滚动 Cookie (__Secure-1PSIDTS / SIDCC)，间隔 7 分钟。"""

    # 连续失败计数：首次失败与每 5 次连续失败升级 warning（见下方 except）
    _rotation_failures = 0
    from aistudio_api.infrastructure.account.cookie_parser import (
        compute_session_anchor,
        load_cookies_from_auth_file,
        probe_aistudio_session,
    )

    def _read_cookies(account_id: str) -> dict[str, str]:
        return load_cookies_from_auth_file(account_store.get_auth_path(account_id))

    await asyncio.sleep(5.0)
    while True:
        try:
            now_ts = time.time()
            seen_anchors: set[str] = set()
            accounts = await asyncio.to_thread(account_store.list_accounts)
            # 按代理分池的轮换客户端：账号绑定独立代理时走各自出口
            rot_clients: dict[str, httpx.AsyncClient] = {}
            try:
                for acc in accounts:
                    if not acc.enabled:
                        continue
                    st = rotator.get_account_stats(acc.id)
                    if st and st.session_expired:
                        continue
                    last_rot = acc.last_rotated_at or 0.0
                    if last_rot and (now_ts - last_rot < 420.0):
                        continue
                    cdict = await asyncio.to_thread(_read_cookies, acc.id)
                    if not cdict:
                        continue
                    anchor = compute_session_anchor(cdict)
                    if anchor:
                        if anchor in seen_anchors:
                            continue
                        seen_anchors.add(anchor)

                    acc_proxy = getattr(acc, "proxy_url", None)
                    client_key = acc_proxy or ""
                    rot_client = rot_clients.get(client_key)
                    if rot_client is None:
                        from aistudio_api.infrastructure.proxy_bridge import (
                            resolve_effective_proxy_async,
                        )

                        rot_client = httpx.AsyncClient(
                            timeout=15.0,
                            proxy=await resolve_effective_proxy_async(acc_proxy),
                            follow_redirects=False,
                        )
                        rot_clients[client_key] = rot_client

                    before_ts = cdict.get("__Secure-1PSIDTS", "")
                    rot_res = await account_service.rotate_account_cookies(
                        acc.id, client.session, client=rot_client
                    )
                    status_code = rot_res.get("status", 0)
                    if status_code == 401:
                        alive, _ = await probe_aistudio_session(
                            cdict, client=rot_client
                        )
                        if not alive:
                            rotator.record_session_expired(acc.id)
                        continue
                    new_cdict = rot_res.get("cookies")
                    after_ts = (
                        new_cdict.get("__Secure-1PSIDTS", "")
                        if isinstance(new_cdict, dict)
                        else ""
                    )
                    if (
                        status_code == 200
                        and before_ts
                        and after_ts
                        and before_ts == after_ts
                    ):
                        alive, _ = await probe_aistudio_session(
                            new_cdict if isinstance(new_cdict, dict) else cdict,
                            client=rot_client,
                        )
                        if not alive:
                            rotator.record_session_expired(acc.id)
            finally:
                for rot_client in rot_clients.values():
                    with suppress(Exception):
                        await rot_client.aclose()
        except asyncio.CancelledError:
            break
        except Exception as e:
            # 持续性后台机制静默死亡不可接受：滚动凭据（__Secure-1PSIDTS）
            # 在 ~7 天窗口内无法续期会让账号渐进失效，只记 debug 的话运维
            # 只能从「账号批量过期」倒查。首次失败升级 warning，此后每 5 次
            # 连续失败再报一次（避免代理抖动期刷屏）。
            _rotation_failures += 1
            if _rotation_failures == 1 or _rotation_failures % 5 == 0:
                logger.warning(
                    "后台 Cookie 轮换巡检异常（连续第 %d 次）: %s",
                    _rotation_failures,
                    e,
                )
            else:
                logger.debug(
                    "后台 Cookie 轮换巡检异常（连续第 %d 次）: %s",
                    _rotation_failures,
                    e,
                )
        else:
            if _rotation_failures:
                logger.info(
                    "后台 Cookie 轮换巡检恢复（此前连续失败 %d 次）",
                    _rotation_failures,
                )
            _rotation_failures = 0
        await asyncio.sleep(60.0)


async def _env_subaccount_probe(
    account_store: AccountStore, created_ids: list[str]
) -> None:
    """新注入的环境变量账号：后台探活多登子账号 (u/1..u/N)。"""
    from aistudio_api.application.env_account_injector import probe_env_sub_accounts

    try:
        imported = await probe_env_sub_accounts(account_store, created_ids)
        if imported:
            logger.info("环境变量子账号探活导入完成: 新增 %d 个", imported)
    except Exception as e:
        logger.debug("环境变量子账号探活失败: %s", e)


def _log_memory_posture() -> None:
    """启动时输出内存预算、缓存档位与分配器姿态（小容器排障的第一手信息）。"""
    from aistudio_api.config import detect_memory_budget_mb, memory_snapshot
    from aistudio_api.infrastructure.gateway.model_turns import _turn_limits

    budget = detect_memory_budget_mb()
    cache_bytes, entries, turn_bytes = _turn_limits()
    if budget is None:
        logger.info(
            "内存预算：未检测到 cgroup 限额（或非容器部署），缓存上限取默认档："
            "model_turns 回放缓存 %.0fMB/%d 条/单条 %.0fMB",
            cache_bytes / 1048576,
            entries,
            turn_bytes / 1048576,
        )
    else:
        logger.info(
            "内存预算：%dMB（cgroup/AISTUDIO_MEMORY_BUDGET_MB），缓存档位自适应："
            "model_turns 回放缓存 %.0fMB/%d 条/单条 %.0fMB",
            budget,
            cache_bytes / 1048576,
            entries,
            turn_bytes / 1048576,
        )
    # 分配器姿态：MALLOC_ARENA_MAX 未生效（Render 面板覆盖/旧镜像）时
    # glibc 每线程一个 arena，长会话线程池会把空闲页留在高水位不归还。
    snapshot = memory_snapshot()
    children = snapshot["children"]
    child_text = (
        [
            f"{item.get('name', '?')}:{item.get('rss_mb')}MB"
            for item in children
            if isinstance(item, dict)
        ]
        if isinstance(children, list)
        else []
    )
    logger.info(
        "分配器姿态：MALLOC_ARENA_MAX=%s，启动 RSS=%sMB，cgroup=%s/%sMB，子进程=%s",
        snapshot["malloc_arena_max"] or "<unset: glibc 默认 8×CPU 核>",
        snapshot["rss_mb"],
        snapshot["cgroup_current_mb"],
        snapshot["cgroup_limit_mb"],
        child_text,
    )


def _warn_ephemeral_data_dir() -> None:
    """数据目录落在容器临时文件系统上时告警（重启即清零的根因提示）。

    512MB 级容器上长代理会话曾因 OOM 崩溃重启后「全部数据清零」——落盘
    写入本身是崩溃安全的（SQLite WAL 即时提交），清零根因是 Render 免费
    档/未挂卷容器的根文件系统为临时盘。启动即给出根因与持久化方案，
    避免用户误判为「历史没写进数据库」。
    """
    from aistudio_api.config import (
        is_ephemeral_data_dir,
        path_mount_info,
        resolve_data_dir,
    )

    data_dir = resolve_data_dir()
    if not is_ephemeral_data_dir():
        logger.info("数据目录: %s", data_dir)
        return
    mount, filesystem = path_mount_info(data_dir)
    logger.warning(
        "数据目录 %s 位于容器临时文件系统（%s%s）：进程崩溃重启或重新部署后，"
        "账号 Cookie、请求历史、签名缓存与统计数据将全部清零。持久化方案："
        "挂载持久盘并将 AISTUDIO_DATA_DIR 指向挂载点，或定期导出备份。",
        data_dir,
        filesystem,
        f"，挂载于 {mount}" if mount else "",
    )


async def _start_signer() -> None:
    from aistudio_api.infrastructure.waa.daemon import ensure_signer_ready

    started = time.perf_counter()
    try:
        reason = await asyncio.to_thread(ensure_signer_ready)
        if reason:
            logger.warning("本地签名器未就绪: %s", reason)
        else:
            logger.info(
                "本地签名器就绪，耗时 %.0f ms", (time.perf_counter() - started) * 1000
            )
    except Exception:
        logger.exception("本地签名器启动失败")
    finally:
        runtime_state.signer_starting = False


@asynccontextmanager
async def lifespan(_app: FastAPI):
    ensure_auth_configured()
    _resume_registry.closed = False
    from aistudio_api.infrastructure.utils.log_files import start_file_logging

    start_file_logging()
    _log_memory_posture()
    _warn_ephemeral_data_dir()
    if settings.request_history:
        from aistudio_api.infrastructure.request_history import request_history

        await asyncio.to_thread(request_history().recover_interrupted)
    client = AIStudioClient()
    runtime_state.client = client

    tier_task: asyncio.Task[None] | None = None
    rotate_task: asyncio.Task[None] | None = None
    env_probe_task: asyncio.Task[None] | None = None
    try:
        account_store, account_service, rotator, env_report = await _init_core_services(
            client
        )
        runtime_state.account_service = account_service
        runtime_state.rotator = rotator

        tier_task = asyncio.create_task(_auto_refresh_tiers(account_store))
        rotate_task = asyncio.create_task(
            _cookie_rotation_loop(account_store, account_service, rotator, client)
        )

        # 模型目录（含思考档位/付费状态元数据）后台周期刷新：启动即预热，
        # 此后每 60s 唤醒一次（真实拉网频率由 get_models 内部 600s TTL 控制，
        # 失败按内部退避 ≤60s 在下一 tick 重试）。此前刷新是"被动周期"——
        # 仅当 /v1beta/models、/v1/models 或管理端模型列表被请求时触发，
        # 从不访问模型列表端点的客户端（模型名写死）会让聊天路径长期读到
        # 静态保底快照，目录档位迁移（如 2026-11-15 hydrogen 5→6）随之漏过。
        model_discovery.start_background_refresh()

        # 新注入的环境变量账号：后台探活多登子账号 (u/1..u/N)
        if env_report.created_ids:
            env_probe_task = asyncio.create_task(
                _env_subaccount_probe(account_store, list(env_report.created_ids))
            )

        # 出站保活（AISTUDIO_KEEPALIVE_URL，未配置时不启动、零开销，
        # 见 infrastructure/outbound_keepalive.py）。
        from aistudio_api.infrastructure.outbound_keepalive import (
            outbound_keepalive_service,
        )

        try:
            await outbound_keepalive_service.start()
        except Exception as e:
            logger.warning(
                "保活服务启动失败（不影响主服务）: %s - %s", type(e).__name__, e
            )
    except BaseException:
        # 启动段（后台任务创建之后）抛异常时 lifespan 不会进入 yield/finally，
        # 已创建的后台任务与已初始化的服务将无人回收：这里显式走优雅关停
        # 后重抛，保证与正常关停同一清理语义。
        await _graceful_shutdown(
            tier_task,
            rotate_task,
            env_probe_task,
            client,
        )
        raise

    runtime_state.signer_starting = True
    signer_task = asyncio.create_task(_start_signer(), name="start-local-signer")
    try:
        yield
    finally:
        # Fence and drain producers before shutting down shared resources.
        try:
            await _resume_registry.drain()
        finally:
            # A cancelled to_thread await cannot prevent a child from starting
            # later. Preserve launch ownership before stopping the daemon.
            try:
                await asyncio.shield(signer_task)
            finally:
                await _graceful_shutdown(tier_task, rotate_task, env_probe_task, client)


async def _graceful_shutdown(
    tier_task: asyncio.Task[None] | None,
    rotate_task: asyncio.Task[None] | None,
    env_probe_task: asyncio.Task[None] | None,
    client: AIStudioClient,
) -> None:
    logger.info("正在关闭服务")
    bg_tasks = [t for t in (tier_task, rotate_task, env_probe_task) if t]
    for bg_task in bg_tasks:
        if not bg_task.done():
            bg_task.cancel()
    # 等待取消真正落地，避免残留 pending task 在事件循环关闭时告警
    if bg_tasks:
        await asyncio.gather(*bg_tasks, return_exceptions=True)
    # 停止出站保活任务（幂等；未启动时为空操作）
    from aistudio_api.infrastructure.outbound_keepalive import (
        outbound_keepalive_service,
    )

    await outbound_keepalive_service.stop()
    # 停止模型目录后台刷新（跨循环调用时仅清理句柄，内部已防挂死）
    await model_discovery.stop_background_refresh()
    if client:
        try:
            await client.close()
        except Exception as e:
            logger.debug("关闭客户端异常: %s", e)
    from aistudio_api.infrastructure.waa.daemon import stop_signer_daemon

    await asyncio.to_thread(stop_signer_daemon)
    # 终止全部 TURN/SSTP 桥接子进程（fail-closed 组件随主进程同生命周期）
    from aistudio_api.infrastructure.proxy_bridge import shutdown_bridge_processes

    await asyncio.to_thread(shutdown_bridge_processes)
    # 统计与调度状态都改成了防抖写入（record 后 2s 才落盘）；若进程在最后一次
    # 记账后 2s 内退出，最后一次增量会丢失。关闭时显式刷新一次内存态。
    try:
        pending_save = runtime_state._save_task
        # 只 await 仍在运行的防抖任务：已取消/已完成的残留任务（如测试
        # 事件循环销毁时被取消的旧任务）会把 CancelledError 抛进优雅关停
        # 流程；无论如何后面都会同步补一次快照，这里跳过即可。
        if pending_save is not None and not pending_save.done():
            await pending_save
        await asyncio.to_thread(runtime_state.save_stats)
        pending_rotator = runtime_state.rotator
        if pending_rotator is not None:
            # rotator 自己的防抖 flush 任务同样先排干再补快照：飞行中的
            # _flush_latest_state 慢写盘若不被等待，会与下面的同步快照
            # 并发写同一 rotator_state.json（tmp+rename 完成顺序不定），
            # 后完成的旧快照会覆盖含最后一批记账的新快照。
            flush_task = getattr(pending_rotator, "_save_task", None)
            if flush_task is not None and not flush_task.done():
                try:
                    await flush_task
                except Exception as e:
                    logger.debug("等待 rotator 防抖落盘失败: %s", e)
            await asyncio.to_thread(pending_rotator.save_state)
    except Exception as e:
        logger.debug("关闭时刷新统计/调度状态失败: %s", e)
    from aistudio_api.infrastructure.request_history import close_all_histories

    await asyncio.to_thread(close_all_histories)
    from aistudio_api.infrastructure.utils.log_files import stop_file_logging

    await asyncio.to_thread(stop_file_logging)
    runtime_state.client = None
    runtime_state.account_service = None
    runtime_state.rotator = None


app = FastAPI(title="AI Studio API", lifespan=lifespan)
app.include_router(system_public_router)
app.include_router(system_protected_router, dependencies=[Depends(require_web_auth)])
app.include_router(config_public_router)
app.include_router(config_protected_router, dependencies=[Depends(require_web_auth)])
app.include_router(signer_public_router)
app.include_router(signer_protected_router, dependencies=[Depends(require_web_auth)])
app.include_router(logs_public_router)
app.include_router(logs_protected_router, dependencies=[Depends(require_web_auth)])
app.include_router(
    accounts_router, prefix="/api", dependencies=[Depends(require_web_auth)]
)
app.include_router(accounts_router, dependencies=[Depends(require_web_auth)])
app.include_router(
    account_imports_router,
    prefix="/api",
    dependencies=[Depends(require_web_auth)],
)
app.include_router(account_imports_router, dependencies=[Depends(require_web_auth)])
app.include_router(gemini_router, dependencies=[Depends(require_api_key)])
app.include_router(models_router, dependencies=[Depends(require_api_key)])
app.include_router(compat_router, dependencies=[Depends(require_api_key)])
app.include_router(operations_router, dependencies=[Depends(require_web_auth)])


def _log_http_exception(request: Request, code: int, msg: str) -> None:
    """按状态码分级记录 HTTP 异常（兼容与非兼容分支共用）。"""
    if code >= 500:
        logger.error("HTTP %d 异常: path=%s, message=%s", code, request.url.path, msg)
    elif code in (401, 403, 429):
        logger.warning("HTTP %d: path=%s, message=%s", code, request.url.path, msg)
    else:
        logger.info("HTTP %d: path=%s, message=%s", code, request.url.path, msg)


@app.exception_handler(HTTPException)
async def http_exception_handler(
    _request: Request, exc: HTTPException, *, gemini_status: str | None = None
) -> JSONResponse:
    code, msg, status_str = classify_gemini_error_payload(exc)
    from aistudio_api.infrastructure.request_context import record_result

    record_result("rate_limited" if code == 429 else "error", error=msg)
    _log_http_exception(_request, code, msg)
    # OpenAI / Claude 兼容路径按各自协议格式下发错误体
    compat_response = build_compat_error_response(_request, exc)
    if compat_response is not None:
        return compat_response
    return JSONResponse(
        status_code=code,
        content={
            "error": {
                "code": code,
                "message": msg,
                "status": gemini_status or status_str,
            }
        },
        headers=getattr(exc, "headers", None),
    )


@app.exception_handler(StarletteHTTPException)
async def framework_http_exception_handler(
    request: Request, exc: StarletteHTTPException
) -> Response:
    memory_error = getattr(request.state, "request_memory_exhausted", None)
    if exc.status_code == 400 and isinstance(memory_error, str):
        return await http_exception_handler(request, HTTPException(503, memory_error))
    # FastAPI can turn the wrapped receive exception into a body-parse 400.
    # Only the receive-side byte limit on model and local count routes sets this.
    detail = getattr(request.state, "request_body_limit_detail", None)
    if exc.status_code == 400 and isinstance(detail, str):
        # Match the native fixed-length rejection, not a generic HTTP 413.
        return await http_exception_handler(
            request, HTTPException(413, detail), gemini_status="INVALID_ARGUMENT"
        )
    return await default_http_exception_handler(request, exc)


@app.exception_handler(RequestValidationError)
async def validation_exception_handler(
    _request: Request, exc: RequestValidationError
) -> JSONResponse:
    from aistudio_api.infrastructure.request_context import record_result

    record_result("error", error="Invalid request parameters")
    # OpenAI / Claude 兼容路径按各自协议格式下发校验错误体
    compat_response = build_compat_error_response(_request, exc)
    if compat_response is not None:
        logger.warning("请求参数校验失败: path=%s, error=%s", _request.url.path, exc)
        return compat_response
    code, msg, status_str = 400, str(exc), "INVALID_ARGUMENT"
    logger.warning("请求参数校验失败: path=%s, error=%s", _request.url.path, exc)
    return JSONResponse(
        status_code=code,
        content={
            "error": {
                "code": code,
                "message": msg,
                "status": status_str,
            }
        },
    )


# 挂载前端静态资源与 SPA 路由支持
static_dir = Path(__file__).resolve().parents[1] / "static"
index_html_path = static_dir / "index.html"

if static_dir.is_dir():
    app.mount("/static", StaticFiles(directory=str(static_dir)), name="static")
    assets_dir = static_dir / "assets"
    if assets_dir.is_dir():
        app.mount("/assets", StaticFiles(directory=str(assets_dir)), name="assets")


@app.get("/auth/check")
async def auth_check():
    """检查认证状态，用于前端判断是否需要登录。"""
    from aistudio_api.api.dependencies import web_auth_required

    return {"auth_enabled": web_auth_required()}


@app.get("/auth/verify", status_code=204, dependencies=[Depends(require_web_auth)])
async def verify_console_session() -> Response:
    return Response(status_code=204, headers={"Cache-Control": "no-store"})


class CreateWebSessionRequest(BaseModel):
    password: str


@app.post("/auth/session")
async def create_web_session(req: CreateWebSessionRequest, request: Request):
    """管理密码换取持久会话令牌（浏览器重开免密登录）。

    前端把返回的会话令牌（而非管理密码本身）持久化在 localStorage：
    令牌为随机会话凭据，30 天过期、换密码即全部失效。仅配置 API Key
    的部署回退为核验后直接持久化该 Key（本就是长期凭据）。
    """
    from aistudio_api.api.dependencies import verify_web_login_or_401
    from aistudio_api.infrastructure.web_sessions import (
        SESSION_TTL_SECONDS,
        issue_web_session,
    )

    credential = req.password.strip()
    client_ip = request.client.host if request.client else "unknown"
    kind = verify_web_login_or_401(credential, client_ip)
    if kind == "password":
        token, expires_at = issue_web_session(credential)
        return {"ok": True, "token": token, "expires_at": expires_at}
    return {
        "ok": True,
        "token": credential,
        "expires_at": time.time() + SESSION_TTL_SECONDS,
    }


@app.middleware("http")
async def spa_navigation_middleware(request: Request, call_next):
    """统一处理前端 SPA 单页应用导航：浏览器页面直达/刷新响应 index.html，API 请求直通 JSON。"""
    accept = request.headers.get("accept", "")
    is_html_nav = (
        request.method == "GET"
        and "text/html" in accept
        and "application/json" not in accept
    )
    is_api = request.url.path.startswith(
        (
            "/api",
            "/v1beta",
            "/v1",
            "/auth",
            "/assets",
            "/static",
            "/health",
            "/stats",
            "/rotation",
            "/config",
            "/api-keys",
            # FastAPI 自带端点：浏览器访问 /docs、/redoc 时 Accept 含
            # text/html，若不在白名单内会被 SPA 中间件劫持为 index.html，
            # API 文档页与 openapi.json 直接失效。
            "/docs",
            "/redoc",
            "/openapi.json",
        )
    )
    is_accounts_spa = request.url.path in ("/accounts", "/accounts/")
    if is_html_nav and (is_accounts_spa or not is_api) and index_html_path.is_file():
        response = FileResponse(index_html_path)
        response.headers["Vary"] = "Accept"
        response.headers["Cache-Control"] = (
            "no-store, no-cache, must-revalidate, max-age=0"
        )
        return response

    response = await call_next(request)

    if request.url.path.startswith(("/accounts", "/api/accounts")) or is_html_nav:
        existing_vary = response.headers.get("Vary")
        if existing_vary:
            if "Accept" not in [v.strip() for v in existing_vary.split(",")]:
                response.headers["Vary"] = f"{existing_vary}, Accept"
        else:
            response.headers["Vary"] = "Accept"
        response.headers["Cache-Control"] = (
            "no-store, no-cache, must-revalidate, max-age=0"
        )

    return response


@app.get("/")
async def root_index():
    """根路径兜底响应。"""
    if index_html_path.is_file():
        response = FileResponse(index_html_path)
        response.headers["Vary"] = "Accept"
        response.headers["Cache-Control"] = (
            "no-store, no-cache, must-revalidate, max-age=0"
        )
        return response
    return JSONResponse({"message": "AI Studio API Web UI"})


_cors_allowlist_cache: tuple[str, frozenset[str]] | None = None


def _allowed_cors_origins() -> frozenset[str]:
    """解析 CORS 白名单；按原始环境变量字符串缓存，配置变更时自动失效。"""
    global _cors_allowlist_cache
    raw = os.getenv("AISTUDIO_CORS_ALLOWED_ORIGINS", "")
    cached = _cors_allowlist_cache
    if cached is not None and cached[0] == raw:
        return cached[1]
    parsed = frozenset(origin.strip() for origin in raw.split(",") if origin.strip())
    _cors_allowlist_cache = (raw, parsed)
    return parsed


@app.middleware("http")
async def compat_cors_middleware(request: Request, call_next):
    """OpenAI / Claude 兼容路径的 CORS 支持（浏览器直连客户端）。

    仅作用于 ``/v1/`` 前缀：OPTIONS 预检直接短路返回 204，
    其余带 Origin 的响应回显跨域头。注册于最后使其成为最外层中间件，
    保证错误响应同样携带 CORS 头。
    """
    if not request.url.path.startswith("/v1/"):
        return await call_next(request)

    # 安全：默认不反射任意 Origin，也不无条件附带 Credentials。
    # 需要浏览器跨域的部署可通过 AISTUDIO_CORS_ALLOWED_ORIGINS
    # （逗号分隔的精确 Origin 列表）显式放行；留空时 /v1/ 仅允许同源。
    allowed_origins = _allowed_cors_origins()

    origin = request.headers.get("origin")
    allowed_origin = origin if (origin and origin in allowed_origins) else None

    if request.method == "OPTIONS":
        # 未被允许的跨域预检不给任何 Allow-* 头，直接短路，
        # 避免把任意站点的预检请求当作可信来源。
        preflight = Response(status_code=204)
        if allowed_origin:
            preflight.headers["Access-Control-Allow-Origin"] = allowed_origin
            preflight.headers["Access-Control-Allow-Credentials"] = "true"
            preflight.headers["Access-Control-Allow-Methods"] = (
                "GET, DELETE, OPTIONS"
                if request.url.path == ATTACH_PATH
                else "GET, POST, OPTIONS"
            )
            preflight.headers["Access-Control-Allow-Headers"] = (
                request.headers.get("access-control-request-headers")
                or "Authorization, Content-Type, x-api-key, anthropic-version, "
                "x-goog-api-key, x-anti-truncation"
            )
            preflight.headers["Access-Control-Max-Age"] = "86400"
        return preflight

    response = await call_next(request)
    if allowed_origin:
        response.headers["Access-Control-Allow-Origin"] = allowed_origin
        response.headers["Access-Control-Allow-Credentials"] = "true"
        # 合并而非覆盖：保留上游已写入的 Vary（如 Accept），
        # 避免命中同一 URL 的不同 Accept/Origin 变体被中间层缓存串包
        existing_vary = response.headers.get("Vary")
        vary_values = (
            [v.strip() for v in existing_vary.split(",") if v.strip()]
            if existing_vary
            else []
        )
        if "Origin" not in vary_values:
            vary_values.append("Origin")
        response.headers["Vary"] = ", ".join(vary_values)
    return response


_resume_registry = ResumeRegistry()
app.add_middleware(
    RequestMiddleware,
    memory_budget=runtime_state.request_memory,
    resume_registry=_resume_registry,
)


def ensure_auth_configured() -> None:
    import secrets as _secrets

    from aistudio_api.api.dependencies import _all_configured_api_keys

    web_password_set = bool((settings.web_password or "").strip())
    configured_keys = settings.api_keys or _all_configured_api_keys()
    allow_no_auth = settings.allow_no_auth

    if not web_password_set and not configured_keys:
        if allow_no_auth:
            logger.warning(
                "未配置任何鉴权（AISTUDIO_API_KEYS / AISTUDIO_WEB_PASSWORD / "
                "config.yaml api_keys）且已显式设置 AISTUDIO_ALLOW_NO_AUTH=1："
                "服务将以完全开放模式运行，请仅在可信内网使用"
            )
        else:
            # 安全默认（2.8）：首次启动到运维手动配置之间的窗口期内，
            # 管理面板不再裸奔——自动生成一次性随机管理密码并打印到日志。
            generated = _secrets.token_urlsafe(12)
            settings.web_password = generated
            logger.warning("=" * 64)
            logger.warning(
                "未检测到任何凭据，已自动生成随机管理密码保护管理面板（每次重启都会重新生成）："
            )
            logger.warning("  管理密码: %s", generated)
            logger.warning(
                "  如需固定密码请设置环境变量 AISTUDIO_WEB_PASSWORD；"
                "如需在可信内网完全开放请设置 AISTUDIO_ALLOW_NO_AUTH=1"
            )
            logger.warning("=" * 64)
    elif configured_keys and not web_password_set:
        # 扩展告警（2.1）：覆盖“配置了 API Key 但未配置管理密码”的常见场景
        logger.warning(
            "已配置 API Key 但未设置管理密码（AISTUDIO_WEB_PASSWORD）："
            "管理控制台将允许任意有效 API Key 登录，且 Key 明文在 /api-keys、"
            "/config 中脱敏展示。建议设置独立管理密码以隔离面板与 API 权限。"
        )


def main(argv: list[str] | None = None) -> None:
    parser = argparse.ArgumentParser(description="AI Studio API Server")
    parser.add_argument("--port", type=int, default=settings.port)
    args = parser.parse_args(argv)
    ensure_auth_configured()
    import uvicorn

    logger.info("启动服务: 监听端口=%d", args.port)
    uvicorn.run(
        app,
        host="0.0.0.0",
        port=args.port,
        log_config=None,
        # 优雅关停：SIGTERM 后先停止收新请求，给在途请求（尤其 SSE 流）
        # timeout_graceful_shutdown 秒排空；超时才强断连接，避免容器
        # 编排（Docker/K8s 默认 30s 后 SIGKILL）前在途流挂住整个关停。
        timeout_graceful_shutdown=25,
    )
