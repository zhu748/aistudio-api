import { afterEach, expect, mock, setSystemTime, spyOn, test } from 'bun:test'
import { inTimeZone } from './inTimeZone.ts'
import { createPinia } from 'pinia'
import { operationsApi } from '../src/api/operations.ts'
import { useSystemStore } from '../src/stores/system.ts'
import { useToastStore } from '../src/stores/toast.ts'
import type { RequestMetricsResponse } from '../src/types/stats.ts'

const result: RequestMetricsResponse = {
  since: 1600000000.125, until: 1600000001.875, interval_seconds: 1,
  history_enabled: true, history_days: 14, active: 0, accounts: {}, models: {}, keys: {}, series: [],
  totals: { requests: 1, success: 1, errors: 0, rate_limited: 0, prompt_tokens: 0, completion_tokens: 0, total_tokens: 0 },
}
const start = '2026-03-08T01:15'
const end = '2026-03-08T07:15'
const seconds = (value: string) => String(new Date(value).getTime() / 1000)

function setup() {
  const store = useSystemStore(createPinia())
  const metrics = spyOn(operationsApi, 'metrics').mockResolvedValue(result)
  const queries = () => metrics.mock.calls.map(([params]) => Object.fromEntries(params))
  store.statsRange = 'custom'
  store.customSince = start
  store.customUntil = end
  return { store, metrics, queries, custom: { since: seconds(start), until: seconds(end) } }
}

afterEach(() => {
  mock.restore()
  setSystemTime()
})

test('refresh never submits typed dates; retry uses the last submitted, not the last successful range', async () => {
  const { store, metrics, queries, custom } = setup()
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
  const { store, metrics, queries, custom } = setup()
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

test('a custom range cannot turn the epoch into a rolling lookback or install a rejected negative bound', () =>
  inTimeZone('UTC', async () => {
    const { store, queries, custom } = setup()
    await store.applyStatsRange()
    for (const time of ['1970-01-01T00:00', '1969-12-31T23:59']) {
      store.customSince = time
      expect(await store.applyStatsRange()).toBe(false)
      expect(store.statsRangeError).toContain('有效')
    }
    await store.fetchStats()
    expect(queries()).toEqual([custom, custom])
  }))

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
  const { store, queries, custom } = setup()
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
  const { store, metrics, queries, custom } = setup()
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
  expect(store.stats?.totals.requests).toBe(0)
})

test('short dashboard revisits honor the completed read deadline, not the navigation or draft time', async () => {
  const { store, metrics, queries } = setup()
  spyOn(performance, 'now').mockReturnValue(0)
  const now = spyOn(Date, 'now').mockReturnValue(1000)
  const delay = () => store.initialStatsDelay(30000)
  const pending = Promise.withResolvers<RequestMetricsResponse>()
  metrics.mockReturnValueOnce(pending.promise)
  expect(delay()).toBe(0)
  const first = store.fetchStats()
  now.mockReturnValue(5000)
  expect(delay()).toBe(0)
  pending.resolve(result)
  expect(await first).toBe(true)
  expect([store.statsUpdatedAt, delay()]).toEqual([5000, 30000])
  now.mockReturnValue(9000)
  store.customSince = ''
  expect(await store.applyStatsRange()).toBe(false)
  expect(delay()).toBe(26000)
  now.mockReturnValue(34999)
  expect(delay()).toBe(1)
  now.mockReturnValue(35000)
  expect(delay()).toBe(0)
  now.mockReturnValue(4999)
  expect(delay()).toBe(0)
  expect(queries()).toEqual([{ lookback_hours: '24' }])
})

test('an explicit refresh never waits, revisits join pending reads and retry failures immediately', async () => {
  const { store, metrics, queries, custom } = setup()
  spyOn(performance, 'now').mockReturnValue(0)
  const now = spyOn(Date, 'now').mockReturnValue(1000)
  const delay = () => store.initialStatsDelay(30000)
  await store.applyStatsRange()
  now.mockReturnValue(2000)
  expect(delay()).toBe(29000)
  const failed = Promise.withResolvers<RequestMetricsResponse>()
  metrics.mockReturnValueOnce(failed.promise)
  const refresh = store.beginStatsRead()
  expect(delay()).toBe(0)
  const joined = store.fetchStats()
  expect(queries()).toEqual([custom, custom])
  failed.reject(new Error('unavailable'))
  expect(await Promise.all([refresh.result, joined])).toEqual([false, false])
  expect(refresh.isCurrent()).toBe(true)
  expect([store.statsUpdatedAt, delay()]).toEqual([1000, 0])
  expect(store.stats).toEqual(result)
  expect(await store.fetchStats()).toBe(true)
  expect(refresh.isCurrent()).toBe(false)
  expect([store.statsUpdatedAt, delay()]).toEqual([2000, 30000])
  expect(queries()).toEqual([custom, custom, custom])
})

test('a quick revisit across local midnight rechecks today, even if the custom form is open', () =>
  inTimeZone('America/New_York', async () => {
    const { store, queries } = setup()
    setSystemTime(new Date(2026, 2, 8, 23, 59, 59))
    store.statsRange = 'today'
    await store.applyStatsRange()
    store.statsRange = 'custom'
    expect(store.initialStatsDelay(30000)).toBeGreaterThan(28000)
    setSystemTime(new Date(2026, 2, 9, 0, 0, 1))
    expect(store.initialStatsDelay(30000)).toBe(0)
    await store.fetchStats()
    expect(queries()).toEqual([{ since: seconds('2026-03-08T00:00') }, { since: seconds('2026-03-09T00:00') }])
  }))

test('old success cannot re-arm a deadline after supersession, clearing history or session reset', async () => {
  const { store, metrics } = setup()
  const old = Promise.withResolvers<RequestMetricsResponse>()
  metrics.mockReturnValueOnce(old.promise)
  const check = store.beginStatsRead()
  spyOn(performance, 'now').mockReturnValue(0)
  const now = spyOn(Date, 'now').mockReturnValue(1000)
  expect(await store.applyStatsRange()).toBe(true)
  now.mockReturnValue(3000)
  old.resolve(result)
  expect(await check.result).toBe(false)
  expect(check.isCurrent()).toBe(false)
  expect(store.initialStatsDelay(30000)).toBe(28000)
  spyOn(operationsApi, 'clearRequests').mockResolvedValue({ removed: 1 })
  await store.clearRequestHistory()
  expect(store.statsUpdatedAt).toBeUndefined()
  expect(store.initialStatsDelay(30000)).toBe(0)
  const next = store.beginStatsRead()
  expect(await next.result).toBe(true)
  store.resetSessionSnapshots()
  expect(next.isCurrent()).toBe(false)
  expect(store.statsUpdatedAt).toBeUndefined()
  expect(store.initialStatsDelay(30000)).toBe(0)
})

test('ambiguous history deletion keeps the display but requires a new check on return', async () => {
  const { store } = setup()
  const deletion = Promise.withResolvers<{ removed: number }>()
  spyOn(operationsApi, 'clearRequests').mockReturnValueOnce(deletion.promise)
  await store.fetchStats()
  const cleared = store.clearRequestHistory()
  expect(store.initialStatsDelay(30000)).toBe(0)
  await store.fetchStats()
  deletion.reject(new Error('lost receipt'))
  await expect(cleared).rejects.toThrow('lost receipt')
  expect(store.stats).toEqual(result)
  expect(store.initialStatsDelay(30000)).toBe(0)
  await store.fetchStats()
  expect(store.initialStatsDelay(30000)).toBeGreaterThan(0)
})

test('a partial wall-clock rollback cannot extend the original polling deadline', async () => {
  const { store } = setup()
  const wall = spyOn(Date, 'now').mockReturnValue(10_000)
  const ticks = spyOn(performance, 'now').mockReturnValue(2000)
  await store.fetchStats()
  wall.mockReturnValue(15_000)
  ticks.mockReturnValue(31_000)
  expect(store.initialStatsDelay(30_000)).toBe(1000)
  ticks.mockReturnValue(32_000)
  expect(store.initialStatsDelay(30_000)).toBe(0)
})

test('the dashboard reads request metrics and keeps its snapshot if given a legacy totals report', async () => {
  const store = useSystemStore(createPinia())
  const pair = { ...result.totals, account_id: 'a', name: 'A', latency_p95_ms: null }
  const models = { demo: { ...result.totals, accounts: [pair] } }
  const legacy = { totals: result.totals, models: { demo: { ...result.totals, account_breakdown: [] } } }
  const read = spyOn(globalThis, 'fetch').mockImplementation(async () => Response.json(legacy))
    .mockResolvedValueOnce(Response.json({ ...result, models }))
  expect(await store.fetchStats()).toBe(true)
  expect(await store.fetchStats()).toBe(false)
  expect(store.stats?.models.demo.accounts).toEqual([pair])
  expect(read.mock.calls.map(([url]) => url)).toEqual(Array(2).fill('/api/requests/stats?lookback_hours=24'))
})

test.each(['', '  ', 'null', '{}', '{"totals":{"requests":0}}'])('first unusable 200 response (%j) never becomes a snapshot', async body => {
  const store = useSystemStore(createPinia())
  const read = spyOn(globalThis, 'fetch').mockImplementation(async () => new Response(body))
  expect(await store.fetchStats()).toBe(false)
  expect(store.statsError).toContain('统计')
  expect([store.stats, store.statsUpdatedAt, store.loading]).toEqual([null, undefined, false])
  expect(read).toHaveBeenCalledTimes(1)
})

test('a partial dashboard cannot replace a good read, extend its deadline or trigger repeated toasts', async () => {
  const { store, metrics } = setup()
  const toast = useToastStore()
  const now = spyOn(Date, 'now').mockReturnValue(1000)
  const row = result.totals
  expect(await store.fetchStats()).toBe(true)
  now.mockReturnValue(2000)
  for (const changes of [
    ...Object.keys(row).map(key => ({ totals: { ...row, [key]: null } })),
    { totals: { ...row, retry_rate: '0' } }, { active: undefined }, { since: undefined }, { until: 9e12 },
    { series: {} }, { series: [row] }, { series: [null] }, { keys: [] }, { accounts: null },
    { models: { alpha: null } }, { models: { alpha: { ...row, accounts: [null] } } },
    { keys: { key: {} } }, { accounts: { a: { ...row, name: 'A', success_rate: '0' } } },
  ]) {
    metrics.mockResolvedValueOnce({ ...result, ...changes } as RequestMetricsResponse)
    expect(await store.fetchStats()).toBe(false)
    expect(store.stats).toBe(result)
    expect([store.statsUpdatedAt, store.initialStatsDelay(30000)]).toEqual([1000, 0])
  }
  expect(toast.toasts).toHaveLength(1)
  toast.clear()
  metrics.mockResolvedValueOnce({ ...result, history_enabled: false, history_days: 0,
    totals: { ...row, requests: 0, success: 0, retry_rate: null, latency_p95_ms: null, attempts: 0 } })
  expect(await store.fetchStats()).toBe(true)
  expect([store.statsError, store.statsUpdatedAt, store.stats?.totals.requests]).toEqual([null, 2000, 0])
  expect(store.initialStatsDelay(30000)).toBeGreaterThan(0)
})
