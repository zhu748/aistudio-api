import { defineStore } from 'pinia'
import { ref, reactive, shallowReactive, shallowRef, computed, type Ref } from 'vue'
import { systemApi } from '@/api/system.ts'
import type { AccountRotationStats, RotationStatusResponse, RotationSummaryResponse, ClearCooldownRequest } from '@/types'
import type { RequestMetricsResponse } from '@/types/stats.ts'
import { operationsApi } from '@/api/operations.ts'
import { getTokenGeneration } from '@/api/client.ts'
import { useToastStore } from './toast.ts'
import { watchStore } from './watchStore.ts'
import { hasDashboardStats } from '@/utils/dashboardStats.ts'
import { errorMessage } from '@/utils/errors.ts'
import { historyTimeBound, invalidLocalTime } from '@/utils/requestTimeBounds.ts'
import { useLatest } from '@/composables/useLatest.ts'
import { useReadOwner } from '@/composables/useReadOwner.ts'

type RotationUpdate = 'full' | 'details' | 'summary' | false
type StatsPreset = 'today' | '24h' | '7d' | '14d'
type AppliedStatsRange = StatsPreset | { since: string; until: string }

const optionalFlag = (value?: boolean) => value == null || typeof value === 'boolean'
const optionalCount = (value?: number) => value == null || Number.isFinite(value)

// 名单与报告并行读取，账号可增删；旧版也可能省略字段。只检查映射、行和展示用的标量，
// 不比对名单，不读取模型表。完整报告在原有的浅代理循环中一起检查。
function prepareRotationRows(rows: Record<string, Partial<AccountRotationStats>>, full: boolean) {
  if (!rows || typeof rows !== 'object' || Array.isArray(rows)) return false
  for (const id of Object.keys(rows)) {
    const row = rows[id]
    if (!row || typeof row !== 'object' || Array.isArray(row) ||
      !optionalFlag(row.enabled) || !optionalFlag(row.verification_required) ||
      !optionalFlag(row.is_available) || !optionalFlag(row.session_expired) ||
      (row.availability != null && typeof row.availability !== 'string')) return false
    if (full) {
      if (!optionalCount(row.requests) || !optionalCount(row.success) || !optionalCount(row.rate_limited) ||
        !optionalCount(row.today_total_requests) || !optionalCount(row.today_total_tokens)) return false
      rows[id] = shallowReactive(row)
    }
  }
  return true
}

export const emptyModelTable = () => ({ search: '', sort: 'requests', expanded: '' })

export const useSystemStore = defineStore('system', () => {
  // Statistics are replaced as a complete response, never edited in place.
  const stats = shallowRef<RequestMetricsResponse | null>(null)
  // Keep the model drill-down in memory across navigation, just like the selected time range.
  const modelTable = reactive(emptyModelTable())
  const clearingHistory = ref(false)
  const historyGeneration = ref(0)
  const statsRange = ref<StatsPreset | 'custom'>('24h')
  const customSince = ref('')
  const customUntil = ref('')
  const statsRangeError = ref<string | null>(null)
  watchStore([customSince, customUntil], () => { statsRangeError.value = null })
  // 轮询只读已提交的范围；预设保留为预设，以便跨过本地午夜时重新计算。
  const appliedStatsRange = ref<AppliedStatsRange>('24h')
  const rotationError = ref<string | null>(null)
  // 摘要可以恢复账号调度展示，不能确认上次完整读取失败的模型用量。
  const rotationDetailsFailed = ref(false)
  // Keep the identity of the latest check even after it settles. The account
  // read for the same dashboard refresh may still be in flight.
  let latestStats: {
    key: string
    result: Promise<boolean>
    isCurrent: () => boolean
    mayDefer: boolean
  } | undefined
  let pendingStats: AbortController | undefined
  const statsUpdatedAt = ref<number>()
  let statsReadTick = 0
  // 两类读取共享健康展示的代次；完整详情只与另一次完整读取竞争。
  const healthLatest = useLatest()
  const detailsReads = useReadOwner()
  const summaryReads = useReadOwner()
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

  function resetMetrics() {
    pendingStats?.abort()
    pendingStats = undefined
    latestStats = undefined
    statsUpdatedAt.value = undefined
    stats.value = null
    statsError.value = null
    loading.value = false
    Object.assign(modelTable, emptyModelTable())
  }

  // DELETE may finish after navigation. Invalidate shared metrics, then let
  // the currently mounted history or dashboard view reload its own data.
  async function clearRequestHistory() {
    if (clearingHistory.value) return false
    // A failed DELETE may just be a lost receipt. Keep the last display, but
    // do not defer the next check based on a read made before or during it.
    if (latestStats) latestStats.mayDefer = false
    clearingHistory.value = true
    try {
      await operationsApi.clearRequests()
      resetMetrics()
      historyGeneration.value++
      return true
    } finally {
      clearingHistory.value = false
    }
  }

  function applyStatsRange() {
    if (statsRange.value === 'custom') {
      const since = historyTimeBound(customSince.value)
      const until = historyTimeBound(customUntil.value)
      if (!since || !until || Number(since) > Number(until)) {
        const msg = since === null || until === null
          ? invalidLocalTime(since === null)
          : '请选择有效的开始和结束时间'
        if (!statsRangeError.value) useToastStore().error(msg)
        statsRangeError.value = msg
        return false
      }
      appliedStatsRange.value = { since, until }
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

  function statsKey(params: URLSearchParams, session: number) {
    return `${session}:${params}`
  }

  // A short revisit keeps the original deadline, never a new full interval.
  // Recompute the applied window here: “today” may now start at a different midnight.
  function initialStatsDelay(intervalMs: number) {
    if (pendingStats || !stats.value || !latestStats?.mayDefer || statsUpdatedAt.value === undefined ||
      latestStats.key !== statsKey(statsParams(), getTokenGeneration())) return 0
    // Wall time may move backwards; monotonic time may pause during sleep.
    const age = Date.now() - statsUpdatedAt.value
    if (age < 0) return 0
    return Math.max(0, intervalMs - Math.max(age, performance.now() - statsReadTick))
  }

  function beginStatsRead() {
    const params = statsParams()
    const session = getTokenGeneration()
    const key = statsKey(params, session)
    if (pendingStats && latestStats?.key === key) return latestStats

    pendingStats?.abort()
    const controller = new AbortController()
    pendingStats = controller
    const result = readStats(params, controller.signal, session)
    const isCurrent = () => latestStats?.result === result && getTokenGeneration() === session
    latestStats = { key, result, isCurrent, mayDefer: !clearingHistory.value }
    void result.then(ok => {
      if (pendingStats !== controller) return
      pendingStats = undefined
      if (!ok && latestStats) latestStats.mayDefer = false
    })
    return latestStats
  }

  function fetchStats() {
    return beginStatsRead().result
  }

  async function readStats(params: URLSearchParams, signal: AbortSignal, session: number) {
    const isCurrent = () => !signal.aborted && getTokenGeneration() === session
    loading.value = true
    try {
      const response = await operationsApi.metrics(params, signal)
      if (!isCurrent()) return false
      if (!hasDashboardStats(response)) throw new Error('调用统计数据不完整或格式异常')
      stats.value = response
      statsUpdatedAt.value = Date.now()
      statsReadTick = performance.now()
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

  // 账号池的三个 GET 并行，但在同一次更新中发布。避免先到的新报告暂时挂在旧名单上。
  // 单读直接提交；组合读等待期间，其他读取、换实例或退出仍可撤销提交权。
  async function prepareRotation(scope: 'full' | 'summary'): Promise<() => RotationUpdate> {
    const session = getTokenGeneration()
    const owner = scope === 'full' ? detailsReads : summaryReads
    const signal = owner.begin()
    if (!signal) return () => false
    if (scope === 'full') summaryReads.cancel()
    const latestHealth = healthLatest.begin()
    const commit = (apply: () => RotationUpdate) => (): RotationUpdate => {
      if (!owner.owns(signal)) return false
      owner.finish(signal)
      return session === getTokenGeneration() && apply()
    }
    const fail = (err: unknown): false => {
      if (scope === 'full') rotationDetailsFailed.value = true
      if (latestHealth()) {
        const msg = errorMessage(err, '获取轮换状态失败')
        if (rotationError.value === null) useToastStore().error(msg)
        rotationError.value = msg
      }
      return false
    }
    try {
      const full = scope === 'full' ? await systemApi.getRotation(signal) : null
      const response = scope === 'summary' ? await systemApi.getRotationSummary(signal) : full
      return commit(() => {
        if (!response || !prepareRotationRows(response.accounts, scope === 'full')) {
          return fail('调度报告不完整或格式异常')
        }
        if (full) {
          rotationDetailsFailed.value = false
          rotation.value = full
          // 新摘要只接管健康展示，不取消仍有效的详情读取。
          if (!latestHealth()) return 'details'
        }
        rotationHealth.value = response.accounts
        rotationError.value = null
        return scope
      })
    } catch (err: unknown) {
      return commit(() => fail(err))
    }
  }

  // 只淘汰未被同轮报告覆盖的旧实例数据。其他账号继续复用缓存。
  function discardRotation(ids: string[], update: RotationUpdate) {
    if (update === 'summary' || !update) {
      detailsReads.cancel()
      const details = rotation.value?.accounts
      if (details) {
        for (const id of ids) delete details[id]
      }
    }
    if (update === 'details' || !update) {
      summaryReads.cancel()
      for (const id of ids) delete rotationHealth.value[id]
    }
  }

  // The list succeeded but the rotation read failed. Keep the last runtime
  // state, not its stale copies of the enabled and verification flags.
  function useListedAccountFlags() {
    if (rotationError.value === null) return
    rotationHealth.value = Object.fromEntries(Object.entries(rotationHealth.value).map(([id, status]) => [
      id, {
        availability: status?.availability,
        is_available: status?.is_available,
        session_expired: status?.session_expired,
      },
    ]))
  }

  function resetSessionSnapshots() {
    resetMetrics()
    healthLatest.invalidate()
    detailsReads.cancel()
    summaryReads.cancel()
    rotationDetailsFailed.value = false
    rotation.value = null
    rotationHealth.value = {}
    rotationError.value = null
  }

  async function fetchRotation() {
    const commit = await prepareRotation('full')
    return Boolean(commit())
  }

  async function fetchRotationSummary() {
    const commit = await prepareRotation('summary')
    return Boolean(commit())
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
    modelTable,
    clearingHistory,
    historyGeneration,
    clearRequestHistory,
    statsRange,
    customSince,
    customUntil,
    statsRangeError,
    appliedStatsRange,
    rotationError,
    rotationDetailsFailed,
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
    statsUpdatedAt,
    initialStatsDelay,
    beginStatsRead,
    applyStatsRange,
    fetchStats,
    prepareRotation,
    discardRotation,
    fetchRotation,
    resetSessionSnapshots,
    useListedAccountFlags,
    fetchRotationSummary,
    clearCooldown,
    forceNextAccount,
  }
})
