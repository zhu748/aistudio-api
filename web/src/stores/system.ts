import { defineStore } from 'pinia'
import { ref, computed, watch, type Ref } from 'vue'
import { systemApi } from '@/api/system.ts'
import type { RotationStatusResponse, RotationSummaryResponse, ClearCooldownRequest } from '@/types'
import type { RequestMetricsResponse } from '@/types/stats.ts'
import { operationsApi } from '@/api/operations.ts'
import { getTokenGeneration } from '@/api/client.ts'
import { useToastStore } from './toast.ts'
import { errorMessage } from '@/utils/errors.ts'
import { useLatest } from '@/composables/useLatest.ts'

type StatsPreset = 'today' | '24h' | '7d' | '14d'
type AppliedStatsRange = StatsPreset | { since: string; until: string }

export const useSystemStore = defineStore('system', () => {
  const stats = ref<RequestMetricsResponse | null>(null)
  const statsRange = ref<StatsPreset | 'custom'>('24h')
  const customSince = ref('')
  const customUntil = ref('')
  const statsRangeError = ref<string | null>(null)
  watch([customSince, customUntil], () => { statsRangeError.value = null }, { flush: 'sync' })
  // 轮询只读已提交的范围；预设保留为预设，以便跨过本地午夜时重新计算。
  const appliedStatsRange = ref<AppliedStatsRange>('24h')
  const rotationError = ref<string | null>(null)
  let pendingStats: { key: string; controller: AbortController; result: Promise<boolean> } | undefined
  // 两类读取共享健康展示的代次；完整详情只与另一次完整读取竞争。
  const healthLatest = useLatest()
  const detailsLatest = useLatest()
  const rotation = ref<RotationStatusResponse | null>(null)
  const rotationHealth = ref<RotationSummaryResponse['accounts']>({})
  const loading = ref(false)
  // 最近一次统计请求的错误；持续失败时只提示一次，避免轮询刷屏
  const statsError = ref<string | null>(null)
  const resettingCooldown = ref(false)
  const switchingNext = ref(false)

  const totalRequests = computed(() => stats.value?.totals?.requests ?? 0)
  const totalRateLimited = computed(() => stats.value?.totals?.rate_limited ?? 0)
  const totalSuccess = computed(() => stats.value?.totals?.success ?? 0)
  const totalErrors = computed(() => stats.value?.totals?.errors ?? 0)
  const totalTokens = computed(() => stats.value?.totals?.total_tokens ?? 0)
  const promptTokens = computed(() => stats.value?.totals?.prompt_tokens ?? 0)
  const completionTokens = computed(() => stats.value?.totals?.completion_tokens ?? 0)

  function applyStatsRange() {
    if (statsRange.value === 'custom') {
      const since = new Date(customSince.value).getTime() / 1000
      const until = new Date(customUntil.value).getTime() / 1000
      if (!Number.isFinite(since) || !Number.isFinite(until) || since > until) {
        const msg = '请选择有效的开始和结束时间'
        if (!statsRangeError.value) useToastStore().error(msg)
        statsRangeError.value = msg
        return false
      }
      appliedStatsRange.value = { since: String(since), until: String(until) }
    } else {
      appliedStatsRange.value = statsRange.value
    }
    statsRangeError.value = null
    return fetchStats()
  }

  function statsParams() {
    const range = appliedStatsRange.value
    if (typeof range !== 'string') return new URLSearchParams(range)
    if (range === 'today') {
      const midnight = new Date().setHours(0, 0, 0, 0)
      return new URLSearchParams({ since: String(midnight / 1000) })
    }
    const hours = range === '7d' ? 168 : range === '14d' ? 336 : 24
    return new URLSearchParams({ lookback_hours: String(hours) })
  }

  function fetchStats() {
    const params = statsParams()
    const session = getTokenGeneration()
    const key = `${session}:${params}`
    if (pendingStats?.key === key) return pendingStats.result

    pendingStats?.controller.abort()
    const controller = new AbortController()
    const result = readStats(params, controller.signal, session)
    pendingStats = { key, controller, result }
    void result.then(() => {
      if (pendingStats?.result === result) pendingStats = undefined
    })
    return result
  }

  async function readStats(params: URLSearchParams, signal: AbortSignal, session: number) {
    const isCurrent = () => !signal.aborted && getTokenGeneration() === session
    loading.value = true
    try {
      const response = await operationsApi.metrics(params, signal)
      if (!isCurrent()) return false
      stats.value = response
      statsError.value = null
      return true
    } catch (err: unknown) {
      const msg = errorMessage(err, '获取统计数据失败')
      if (isCurrent()) {
        if (statsError.value === null) useToastStore().error(msg)
        statsError.value = msg
      }
      return false
    } finally {
      if (!signal.aborted) loading.value = false
    }
  }

  async function readRotation(scope: 'full' | 'summary') {
    const isLatest = healthLatest.begin()
    const ownsDetails = scope === 'full' ? detailsLatest.begin() : undefined
    try {
      let response: RotationSummaryResponse
      if (ownsDetails) {
        const full = await systemApi.getRotation()
        if (!ownsDetails()) return false
        rotation.value = full
        response = full
      } else {
        response = await systemApi.getRotationSummary()
      }
      // 新摘要不会令仍有效的完整读取失败，但它的健康展示不能被旧完整响应覆盖。
      if (!isLatest()) return ownsDetails !== undefined
      rotationHealth.value = response?.accounts || {}
      rotationError.value = null
      return true
    } catch (err: unknown) {
      const msg = errorMessage(err, '获取轮换状态失败')
      if (isLatest()) {
        if (rotationError.value === null) useToastStore().error(msg)
        rotationError.value = msg
      }
      return false
    }
  }

  function fetchRotation() {
    return readRotation('full')
  }

  function fetchRotationSummary() {
    return readRotation('summary')
  }

  async function rotationAction(
    busy: Ref<boolean>,
    mutate: () => Promise<void>,
    refresh: (() => Promise<unknown>) | undefined,
    failure: string,
  ) {
    busy.value = true
    try {
      await mutate().catch((err: unknown) => useToastStore().error(errorMessage(err, failure)))
      // Each caller selects the report it needs. Reconcile even if the POST failed:
      // the server may have applied it before a connection error.
      await refresh?.()
    } finally {
      busy.value = false
    }
  }

  function clearCooldown(req: ClearCooldownRequest, refresh?: () => Promise<unknown>) {
    return rotationAction(resettingCooldown, async () => {
      await systemApi.clearCooldown(req)
      useToastStore().success(req.account_id ? '账号配额锁定已清除' : '所有账号配额锁定已重置')
      if (!refresh) await fetchRotation()
    }, refresh, '重置失败')
  }

  function forceNextAccount(refresh: () => Promise<unknown>) {
    return rotationAction(switchingNext, async () => {
      const { account } = await systemApi.forceNextAccount()
      useToastStore().success(`已切换至账号: ${account.name || account.email || account.id}`)
    }, refresh, '切换失败')
  }

  return {
    stats,
    statsRange,
    customSince,
    customUntil,
    statsRangeError,
    appliedStatsRange,
    rotationError,
    rotation,
    rotationHealth,
    loading,
    resettingCooldown,
    switchingNext,
    totalRequests,
    totalRateLimited,
    totalSuccess,
    totalErrors,
    totalTokens,
    promptTokens,
    completionTokens,
    statsError,
    applyStatsRange,
    fetchStats,
    fetchRotation,
    fetchRotationSummary,
    clearCooldown,
    forceNextAccount,
  }
})
