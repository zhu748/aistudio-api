import { afterEach, expect, mock, setSystemTime, spyOn, test } from 'bun:test'
import { inTimeZone } from './inTimeZone.ts'
import { createPinia } from 'pinia'
import { operationsApi } from '../src/api/operations.ts'
import { useSystemStore } from '../src/stores/system.ts'
import type { RequestMetricsResponse } from '../src/types/stats.ts'

const result: RequestMetricsResponse = {
  since: 1600000000.125, until: 1600000001.875, interval_seconds: 1,
  history_enabled: true, history_days: 14, active: 0, accounts: {}, models: {}, keys: {}, series: [],
  totals: { requests: 1, success: 1, errors: 0, rate_limited: 0, prompt_tokens: 0, completion_tokens: 0, total_tokens: 0 },
}
const start = '2026-03-08T01:15'
const end = '2026-03-08T07:15'
const seconds = (value: string) => String(new Date(value).getTime() / 1000)
const custom = { since: seconds(start), until: seconds(end) }

function setup() {
  const store = useSystemStore(createPinia())
  const metrics = spyOn(operationsApi, 'metrics').mockResolvedValue(result)
  const queries = () => metrics.mock.calls.map(([params]) => Object.fromEntries(params))
  store.statsRange = 'custom'
  store.customSince = start
  store.customUntil = end
  return { store, metrics, queries }
}

afterEach(() => {
  mock.restore()
  setSystemTime()
})

test('refresh never submits typed dates; retry uses the last submitted, not the last successful range', async () => {
  const { store, metrics, queries } = setup()
  await store.fetchStats()
  expect(queries()).toEqual([{ lookback_hours: '24' }])

  metrics.mockRejectedValueOnce(new Error('stats unavailable'))
  expect(await store.applyStatsRange()).toBe(false)
  expect(store.statsError).toBe('stats unavailable')
  store.customUntil = '2026-03-08T08:15'
  expect(await store.fetchStats()).toBe(true)
  expect(queries()).toEqual([{ lookback_hours: '24' }, custom, custom])
  expect(store.statsError).toBeNull()
  expect([store.stats?.since, store.stats?.until]).toEqual([result.since, result.until])

  store.customUntil = ''
  expect(await store.fetchStats()).toBe(true)
  expect(queries().slice(-1)).toEqual([custom])
  expect(store.statsRangeError).toBeNull()
})

test('invalid explicit Query neither dispatches nor invalidates an already submitted request', async () => {
  const { store, metrics, queries } = setup()
  let finish!: (response: RequestMetricsResponse) => void
  metrics.mockImplementationOnce(() => new Promise(resolve => { finish = resolve }))
  const pending = store.applyStatsRange()
  for (const invalid of ['', '2026-03-08T00:15']) {
    store.customUntil = invalid
    expect(await store.applyStatsRange()).toBe(false)
    expect(store.statsRangeError).toContain('有效')
    expect(store.loading).toBe(true)
  }
  expect(queries()).toEqual([custom])
  finish(result)
  expect(await pending).toBe(true)
  expect(store.stats).toEqual(result)
  expect(store.loading).toBe(false)
  expect(store.statsRangeError).toContain('有效')
  store.customUntil = '2026-03-08T08:15'
  expect(store.statsRangeError).toBeNull()
  expect(await store.fetchStats()).toBe(true)
  expect(queries()).toEqual([custom, custom])
})

test('a skipped local minute cannot replace the last applied range or enter polling', () =>
  inTimeZone('America/New_York', async () => {
    const { store, queries } = setup()
    const applied = { since: seconds(start), until: seconds(end) }
    expect(await store.applyStatsRange()).toBe(true)
    for (const field of ['customSince', 'customUntil'] as const) {
      const saved = store[field]
      store[field] = '2026-03-08T02:15'
      expect(await store.applyStatsRange()).toBe(false)
      expect(store.statsRangeError).toContain(field === 'customSince' ? '开始时间' : '结束时间')
      expect(await store.fetchStats()).toBe(true)
      expect(store[field]).toBe('2026-03-08T02:15')
      store[field] = saved
      expect(store.statsRangeError).toBeNull()
    }
    expect(queries()).toEqual([applied, applied, applied])
    store.customSince = '2026-03-08T01:59'
    store.customUntil = '2026-03-08T03:00'
    expect(await store.applyStatsRange()).toBe(true)
    expect(queries().at(-1)).toEqual({ since: seconds('2026-03-08T01:59-05:00'), until: seconds('2026-03-08T03:00-04:00') })
  }))

test('returning to the custom form keeps refreshing the preset, including a new local midnight', async () => {
  const { store, queries } = setup()
  await store.applyStatsRange()
  store.statsRange = '14d'
  await store.applyStatsRange()
  store.statsRange = 'custom'
  await store.fetchStats()
  setSystemTime(new Date(2026, 2, 8, 23, 59))
  store.statsRange = 'today'
  await store.applyStatsRange()
  store.statsRange = 'custom'
  setSystemTime(new Date(2026, 2, 9, 0, 1))
  await store.fetchStats()
  expect(queries()).toEqual([custom, { lookback_hours: '336' }, { lookback_hours: '336' },
    { since: seconds('2026-03-08T00:00') }, { since: seconds('2026-03-09T00:00') }])
})

test('shares concurrent reads for the same range and aborts a superseded range', async () => {
  const { store, metrics, queries } = setup()
  let finishOld!: (response: RequestMetricsResponse) => void
  metrics.mockImplementationOnce(() => new Promise(resolve => { finishOld = resolve }))

  const old = store.fetchStats()
  const shared = store.fetchStats()
  expect(metrics.mock.calls).toHaveLength(1)
  const [, oldSignal] = metrics.mock.calls[0]
  expect(oldSignal?.aborted).toBe(false)

  expect(await store.applyStatsRange()).toBe(true)
  expect(oldSignal?.aborted).toBe(true)
  expect(queries()).toEqual([{ lookback_hours: '24' }, custom])
  finishOld({ ...result, since: 0 })
  expect(await Promise.all([old, shared])).toEqual([false, false])
  expect(store.stats?.since).toBe(result.since)
  expect(store.loading).toBe(false)
})

test('only a successful clear drops cached metrics and supersedes an in-flight read of the same range', async () => {
  const { store, metrics } = setup()
  await store.applyStatsRange()
  const clear = spyOn(operationsApi, 'clearRequests').mockRejectedValueOnce(new Error('not cleared'))
  await expect(store.clearRequestHistory()).rejects.toThrow('not cleared')
  expect(store.stats).toEqual(result)
  expect(store.historyGeneration).toBe(0)
  const pending = Promise.withResolvers<RequestMetricsResponse>()
  metrics.mockReturnValueOnce(pending.promise)
  const old = store.fetchStats()
  clear.mockResolvedValue({ removed: 1 })
  const cleared = store.clearRequestHistory()
  expect(store.clearingHistory).toBe(true)
  expect(await store.clearRequestHistory()).toBe(false)
  expect(await cleared).toBe(true)
  expect(clear).toHaveBeenCalledTimes(2)
  expect(store.clearingHistory).toBe(false)
  expect(store.historyGeneration).toBe(1)
  expect(store.stats).toBeNull()
  expect(store.loading).toBe(false)
  expect(metrics.mock.calls[1][1]?.aborted).toBe(true)
  metrics.mockResolvedValueOnce({ ...result, totals: { ...result.totals, requests: 0, success: 0 } })
  expect(await store.fetchStats()).toBe(true)
  pending.resolve(result)
  expect(await old).toBe(false)
  expect(store.totalRequests).toBe(0)
})
