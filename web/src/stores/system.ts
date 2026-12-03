import { defineStore } from 'pinia'
import { ref, computed, watch } from 'vue'
import { systemApi } from '@/api/system.ts'
import type { RotationStatusResponse, ClearCooldownRequest } from '@/types'
import type { RequestMetricsResponse } from '@/types/stats.ts'
import { operationsApi } from '@/api/operations.ts'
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
  const statsLatest = useLatest()
  // 与 statsLatest 同款：轮换状态会被布局/视图轮询与操作后刷新并发触发，
  // 乱序返回时旧响应不得覆盖新状态。
  const rotationLatest = useLatest()
  const rotation = ref<RotationStatusResponse | null>(null)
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

  async function fetchStats() {
    const isLatest = statsLatest.begin()
    loading.value = true
    try {
      const response = await operationsApi.metrics(statsParams())
      if (!isLatest()) return false
      stats.value = response
      statsError.value = null
      return true
    } catch (err: unknown) {
      const msg = errorMessage(err, '获取统计数据失败')
      if (isLatest()) {
        if (statsError.value === null) useToastStore().error(msg)
        statsError.value = msg
      }
      return false
    } finally {
      if (isLatest()) loading.value = false
    }
  }

  async function fetchRotation() {
    const isLatest = rotationLatest.begin()
    try {
      const response = await systemApi.getRotation()
      if (!isLatest()) return false
      rotation.value = response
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
  async function clearCooldown(req: ClearCooldownRequest = {}) {
    const toast = useToastStore()
    resettingCooldown.value = true
    try {
      await systemApi.clearCooldown(req)
      toast.success(req.account_id ? '账号配额锁定已清除' : '所有账号配额锁定已重置')
      await fetchRotation()
    } catch (err: unknown) {
      const msg = errorMessage(err, '重置失败')
      toast.error(msg)
    } finally {
      resettingCooldown.value = false
    }
  }

  async function forceNextAccount() {
    const toast = useToastStore()
    switchingNext.value = true
    try {
      const res = await systemApi.forceNextAccount()
      toast.success(`已切换至账号: ${res.account.name || res.account.email || res.account.id}`)
      await fetchRotation()
      return true
    } catch (err: unknown) {
      const msg = errorMessage(err, '切换失败')
      toast.error(msg)
      return false
    } finally {
      switchingNext.value = false
    }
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
    clearCooldown,
    forceNextAccount,
  }
})
