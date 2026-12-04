"""System and metadata routes.

拆分说明：原文件中的配置/签名服务器/日志/API Key 端点已分别迁至
``routes_config.py``、``routes_signer.py``、``routes_logs.py``（均在本包
无 prefix 的 public/protected router 上，由 app.py 以相同方式挂载）。
本文件仅保留健康探活、统计聚合与调度配额管理端点。
"""

from __future__ import annotations

import asyncio
import time
from functools import cache
from typing import TYPE_CHECKING

import anyio
from fastapi import APIRouter, Depends, HTTPException
from pydantic import BaseModel

from aistudio_api.api.dependencies import get_runtime_state
from aistudio_api.api.response_models import (
    HealthResponse,
    ModelStatsResponse,
    StatsResponse,
    StatsTotalsResponse,
)
from aistudio_api.api.responses import ReportResponse
from aistudio_api.infrastructure.gateway.transport import get_upstream_keepalive_status
from aistudio_api.infrastructure.utils.logger import get_logger

if TYPE_CHECKING:
    from aistudio_api.api.state import RuntimeState
    from aistudio_api.application.account_rotator import AccountModelDailyStats

logger = get_logger("routes.system")

public_router = APIRouter()
protected_router = APIRouter()
_rotation_report_worker = anyio.CapacityLimiter(2)


def health_response() -> HealthResponse:
    return HealthResponse(status="ok")


def stats_response() -> StatsResponse:
    from aistudio_api.api.response_models import AccountBreakdownItem
    from aistudio_api.api.state import runtime_state
    from aistudio_api.infrastructure.gateway.model_defaults import resolve_tier_quota

    stats = runtime_state.snapshot_model_stats()
    rotator = runtime_state.rotator
    account_svc = runtime_state.account_service
    accounts_list = account_svc.list_accounts() if account_svc else []

    totals = StatsTotalsResponse(
        requests=sum(s.requests for s in stats.values()),
        success=sum(s.success for s in stats.values()),
        rate_limited=sum(s.rate_limited for s in stats.values()),
        errors=sum(s.errors for s in stats.values()),
        prompt_tokens=sum(s.prompt_tokens for s in stats.values()),
        completion_tokens=sum(s.completion_tokens for s in stats.values()),
        reasoning_tokens=sum(s.reasoning_tokens for s in stats.values()),
        cached_tokens=sum(s.cached_tokens for s in stats.values()),
        total_tokens=sum(s.total_tokens for s in stats.values()),
    )

    normalized_models = {name: name.removeprefix("models/").lower() for name in stats}
    breakdowns: dict[str, list[AccountBreakdownItem]] = {
        name: [] for name in normalized_models.values()
    }
    if rotator is not None and breakdowns:
        from aistudio_api.application.account_rotator import (
            get_pacific_date_key,
        )

        current_la = get_pacific_date_key()
        daily_snapshots: (
            dict[str, tuple[bool, dict[str, AccountModelDailyStats]]] | None
        ) = None
        snapshot_fn = rotator.snapshot_daily_models
        if callable(snapshot_fn):
            snapshots = snapshot_fn([acc.id for acc in accounts_list], current_la)
            if isinstance(snapshots, dict):
                daily_snapshots = snapshots
        now = time.time()
        quota_for = cache(resolve_tier_quota)
        # Daily entries are sparse. Visit each account once and append its
        # reported counters to the relevant models in registry order.
        for acc in accounts_list:
            if daily_snapshots is not None:
                snap = daily_snapshots.get(acc.id)
                if snap is None:
                    continue
                session_expired, daily_models = snap
            else:
                st = rotator.get_account_stats(acc.id)
                if st is None:
                    continue
                session_expired, daily_models = st.session_expired, st.daily_models
            for name, m_daily in daily_models.items():
                breakdown = breakdowns.get(name)
                if breakdown is None:
                    continue
                quota = quota_for(acc.tier, name)
                used_pct = round((m_daily.requests / max(1, quota)) * 100, 1)
                cd_rem = (
                    max(0, int(m_daily.cooldown_until - now))
                    if m_daily.cooldown_until > now
                    else 0
                )
                breakdown.append(
                    AccountBreakdownItem(
                        account_id=acc.id,
                        name=acc.name,
                        auth_user=acc.auth_user,
                        email=acc.email,
                        tier=acc.tier,
                        group=acc.group,
                        enabled=acc.enabled,
                        today_requests=m_daily.requests,
                        today_success=m_daily.success,
                        today_rate_limited=m_daily.rate_limited_total,
                        today_tokens=m_daily.total_tokens,
                        today_reasoning_tokens=m_daily.reasoning_tokens,
                        configured_quota=quota,
                        quota_used_percent=used_pct,
                        is_available=acc.enabled
                        and cd_rem == 0
                        and not session_expired,
                        cooldown_remaining=cd_rem,
                    )
                )

    models = {}
    for name, s in stats.items():
        models[name] = ModelStatsResponse(
            requests=s.requests,
            success=s.success,
            rate_limited=s.rate_limited,
            errors=s.errors,
            prompt_tokens=s.prompt_tokens,
            completion_tokens=s.completion_tokens,
            reasoning_tokens=s.reasoning_tokens,
            cached_tokens=s.cached_tokens,
            total_tokens=s.total_tokens,
            finish_reasons=dict(s.finish_reasons),
            last_used=s.last_used,
            account_breakdown=breakdowns[normalized_models[name]],
        )
    return StatsResponse(models=models, totals=totals)


@public_router.get("/health", response_model=HealthResponse)
async def health():
    return health_response()


# /healthz：与 /health 等价的别名端点，遵循 Kubernetes / PaaS 探活命名惯例
# （Render / Fly.io / k8s 用户习惯性配置 /healthz）。无鉴权、不触上游、
# 不依赖账号，任何启动状态下都应返回 200。
@public_router.get("/healthz", response_model=HealthResponse, include_in_schema=False)
async def healthz():
    return health_response()


@protected_router.get("/stats", response_model=StatsResponse)
async def stats():
    return await asyncio.to_thread(stats_response)


@protected_router.get("/memory")
async def memory() -> dict[str, object]:
    """进程内存快照（RSS/峰值、cgroup 用量、子进程），小容器 OOM 排查用。

    Render Free 512MB 档上长代理会话被 OOMKiller 杀掉前没有任何征兆：
    本端点给出 Python 主进程与 waa-signer 子进程各自的 RSS 以及整个
    cgroup 的用量，长会话中轮询即可看到水位曲线与是哪一个进程在涨。
    """
    from aistudio_api.api.state import runtime_state
    from aistudio_api.config import memory_snapshot

    snapshot = await asyncio.to_thread(memory_snapshot)
    budget = runtime_state.request_memory
    snapshot.update(
        inflight_memory_bytes=budget.limit,
        inflight_memory_used_bytes=budget.used,
        inflight_memory_rejections=budget.rejections,
    )
    return snapshot


# ========== 调度与配额管理 API ==========


class ClearCooldownRequest(BaseModel):
    account_id: str | None = None
    model: str | None = None


@protected_router.get("/rotation", response_model=dict[str, object])
async def get_rotation_status(
    runtime_state: RuntimeState = Depends(get_runtime_state),
) -> ReportResponse:
    """获取账号黏性调度与配额状态。"""
    return await _rotation_report(runtime_state, summary=False)


@protected_router.get("/rotation/summary", response_model=dict[str, object])
async def get_rotation_summary(
    runtime_state: RuntimeState = Depends(get_runtime_state),
) -> ReportResponse:
    """获取账号池健康摘要；不包含逐模型配额与用量。"""
    return await _rotation_report(runtime_state, summary=True)


async def _rotation_report(
    runtime_state: RuntimeState, *, summary: bool
) -> ReportResponse:
    rotator = runtime_state.rotator
    if rotator is None:
        return ReportResponse(
            {
                "enabled": False,
                "mode": "sticky",
                "message": "调度器未初始化",
                "accounts": {},
                "upstream_keepalive": get_upstream_keepalive_status(),
            }
        )

    def _render() -> ReportResponse:
        return ReportResponse(
            {
                "enabled": True,
                "mode": "sticky",
                "accounts": rotator.get_health_summary()
                if summary
                else rotator.get_all_stats(),
                "upstream_keepalive": get_upstream_keepalive_status(),
            }
        )

    return await anyio.to_thread.run_sync(_render, limiter=_rotation_report_worker)


@protected_router.post("/rotation/clear-cooldown")
async def clear_cooldown(
    req: ClearCooldownRequest,
    runtime_state: RuntimeState = Depends(get_runtime_state),
) -> dict[str, object]:
    """清除指定账号或全局的 429 锁定状态。"""
    rotator = runtime_state.rotator
    if rotator is None:
        raise HTTPException(503, detail="调度器未初始化")

    def _clear_and_read() -> dict[str, dict[str, object]]:
        if req.account_id:
            rotator.clear_cooldown(req.account_id, model=req.model)
        else:
            rotator.clear_all_cooldowns()
        return rotator.get_all_stats()

    accounts = await asyncio.to_thread(_clear_and_read)
    logger.info(
        "已清除冷却状态: 账号=%s, 模型=%s",
        req.account_id or "全部",
        req.model or "全部",
    )

    return {"ok": True, "accounts": accounts}


@protected_router.post("/rotation/cleanup-ghosts")
async def cleanup_ghosts(
    runtime_state: RuntimeState = Depends(get_runtime_state),
) -> dict[str, object]:
    """主动对齐并彻底清除已删除账号在调度器中残留的幽灵状态。"""
    rotator = runtime_state.rotator
    if rotator is None:
        raise HTTPException(503, detail="调度器未初始化")

    def _cleanup_and_read() -> tuple[list[str], dict[str, dict[str, object]]]:
        cleaned = rotator.cleanup_ghost_accounts()
        return cleaned, rotator.get_all_stats()

    cleaned_ids, accounts = await asyncio.to_thread(_cleanup_and_read)
    return {
        "ok": True,
        "cleaned_count": len(cleaned_ids),
        "cleaned_ids": cleaned_ids,
        "accounts": accounts,
    }


@protected_router.get("/rotation/accounts", response_model=dict[str, dict[str, object]])
async def get_rotation_accounts(
    runtime_state: RuntimeState = Depends(get_runtime_state),
) -> ReportResponse:
    """获取所有账号的调度与配额统计。"""
    rotator = runtime_state.rotator
    if rotator is None:
        raise HTTPException(503, detail="调度器未初始化")

    return await anyio.to_thread.run_sync(
        lambda: ReportResponse(rotator.get_all_stats()), limiter=_rotation_report_worker
    )


@protected_router.post("/rotation/next")
async def force_next_account(
    runtime_state: RuntimeState = Depends(get_runtime_state),
) -> dict[str, object]:
    """强制切换到下一个可用账号。"""
    rotator = runtime_state.rotator
    if rotator is None:
        raise HTTPException(503, detail="调度器未初始化")

    next_account = await rotator.get_next_account()
    if next_account is None:
        raise HTTPException(404, detail="没有可用的账号")

    account_service = runtime_state.account_service
    client = runtime_state.client

    if account_service is None or client is None or client.session is None:
        raise HTTPException(503, detail="服务未就绪")

    result = await account_service.activate_account(
        next_account.id,
        client.session,
    )

    if result is None:
        raise HTTPException(500, detail="切换失败")

    logger.info("手动切换至下一账号: id=%s, name=%s", result.id, result.name)
    return {
        "ok": True,
        "account": {
            "id": result.id,
            "name": result.name,
            "email": result.email,
        },
    }
