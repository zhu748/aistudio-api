import { expect, test } from 'bun:test'
import { effectScope, nextTick, ref } from 'vue'
import type { Page } from '../src/api/operations.ts'
import type { LogEntry } from '../src/types'
import { useRequestDetailLogs } from '../src/components/useRequestDetailLogs.ts'

const A = ' request A+%/中文 '
function fixture() {
  const id = ref(A)
  const active = ref(true)
  const scope = effectScope()
  const calls: { params: URLSearchParams; signal: AbortSignal; ok: (total?: number) => void; fail: () => void }[] = []
  const logs = scope.run(() => useRequestDetailLogs(() => id.value, () => active.value, (params, signal) =>
    new Promise<Page<LogEntry>>((resolve, reject) => {
      const page = Number(params.get('page'))
      calls.push({
        params, signal, fail: () => reject(new Error('temporary error')),
        ok(total = 251) {
          const start = (page - 1) * 100
          const items = Array.from({ length: Math.max(0, Math.min(100, total - start)) }, (_, i) =>
            ({ ts: '', ts_ms: start + i + 1, level: 'INFO', name: 'fixture', message: params.get('request_id')! }))
          resolve({ page, items, total, page_size: 100 })
        },
      })
    }),
  ))!
  function take(page: number) {
    const call = calls.shift()
    expect(Object.fromEntries(call!.params)).toEqual({
      request_id: id.value, category: 'model', level: 'DEBUG', order: 'asc', page: String(page), page_size: '100',
    })
    return call!
  }
  async function show(page: number) {
    const read = logs.load(page)
    take(page).ok()
    await read
  }
  return { id, active, logs, scope, calls, take, show }
}

test.each([[1, 1, 2], [2, 1, 3], [3, -1, 2], [2, -1, 1]] as const)(
  'only accept successful pages: from %i turn %i and retry page %i',
  async (from, delta, to) => {
    const { logs, take, scope, show } = fixture()
    try {
      await show(from)
      const displayed = logs.displayed.value
      const first = logs.turn(delta)
      expect(logs.loading.value).toBe(true)
      take(to).fail()
      await first
      expect(logs.displayed.value).toBe(displayed)
      expect([displayed.page, logs.pages.value, logs.loading.value, logs.error.value])
        .toEqual([from, 3, false, 'temporary error'])
      const explicit = logs.load()
      take(to).fail()
      await explicit
      expect(logs.displayed.value).toBe(displayed)
      const retry = logs.turn(delta)
      take(to).ok()
      await retry
      expect([logs.displayed.value.page, logs.displayed.value.items[0]?.ts_ms, logs.error.value])
        .toEqual([to, (to - 1) * 100 + 1, ''])
    } finally { scope.stop() }
  },
)

test('same id/page: old success, failure and finally cannot replace newer rows, error or loading', async () => {
  const { logs, take, scope, show } = fixture()
  try {
    await show(3)
    const previous = logs.displayed.value
    const a = logs.load(), oldSuccess = take(3)
    const b = logs.load(), oldError = take(3)
    const c = logs.load(), current = take(3)
    expect([oldSuccess.signal.aborted, oldError.signal.aborted, current.signal.aborted]).toEqual([true, true, false])
    oldError.fail()
    await b
    expect([logs.loading.value, logs.error.value]).toEqual([true, ''])
    expect(logs.displayed.value).toBe(previous)
    current.ok(252)
    await c
    const accepted = logs.displayed.value
    expect(accepted.items.at(-1)?.ts_ms).toBe(252)
    oldSuccess.ok()
    await a
    expect(logs.displayed.value).toBe(accepted)
    const lateRead = logs.load(), late = take(3)
    const failure = logs.load()
    take(3).fail()
    await failure
    late.ok(1)
    await lateRead
    expect([logs.displayed.value, logs.loading.value, logs.error.value])
      .toEqual([accepted, false, 'temporary error'])
  } finally { scope.stop() }
})

test.each(['switch record', 'close detail', 'leave logs tab'])(
  '%s: invalidate old A immediately, including a return to the identical id and tab',
  async (transition) => {
    const { id, active, logs, scope, take, calls, show } = fixture()
    try {
      await show(2)
      const read = logs.load(), old = take(2)
      const error = logs.load(), staleError = take(2)
      if (transition === 'leave logs tab') active.value = false
      else id.value = transition === 'close detail' ? '' : 'B'
      expect(staleError.signal.aborted).toBe(true)
      expect(logs.loading.value).toBe(false)
      if (transition !== 'switch record') {
        await logs.load()
        expect(calls).toHaveLength(0)
      }
      const page = transition === 'leave logs tab' ? 2 : 1
      expect(logs.displayed.value.page).toBe(page)
      if (page === 1) expect(logs.displayed.value.items).toHaveLength(0)
      id.value = A
      active.value = true
      const next = logs.load(), current = take(page)
      old.ok(67)
      await read
      expect(calls).toHaveLength(0)
      expect(logs.loading.value).toBe(true)
      current.ok()
      await next
      const accepted = logs.displayed.value
      staleError.fail()
      await error
      expect(logs.displayed.value).toBe(accepted)
      expect(logs.error.value).toBe('')
    } finally { scope.stop() }
  },
)

test('a rotated archive reads successively smaller nonempty last pages before replacing rows; failure retries the corrected target', async () => {
  const { logs, scope, take, show } = fixture()
  try {
    await show(3)
    const previous = logs.displayed.value
    const refresh = logs.load()
    take(3).ok(150)
    await nextTick()
    expect(logs.displayed.value).toBe(previous)
    take(2).ok(67)
    await nextTick()
    expect(logs.loading.value).toBe(true)
    take(1).fail()
    await refresh
    expect(logs.displayed.value).toBe(previous)
    const retry = logs.load()
    take(1).ok(67)
    await retry
    expect([logs.displayed.value.page, logs.pages.value, logs.displayed.value.items.length, logs.error.value])
      .toEqual([1, 1, 67, ''])
  } finally { scope.stop() }
})

test('an empty rotated archive yields an empty first page and no previous/next requests', async () => {
  const { logs, scope, take, calls, show } = fixture()
  try {
    await show(3)
    const refresh = logs.load()
    take(3).ok(0)
    await refresh
    expect([logs.displayed.value, logs.pages.value]).toEqual([{ items: [], total: 0, page: 1, page_size: 100 }, 1])
    await logs.turn(-1)
    await logs.turn(1)
    expect(calls).toHaveLength(0)
    const retry = logs.load()
    take(1).ok(1)
    await retry
    expect(logs.displayed.value.items.length).toBe(1)
  } finally { scope.stop() }
})

test('unmount fences pending rows/errors/finally, corrected-page rereads and detached handlers', async () => {
  const { logs, scope, take, calls, show } = fixture()
  await show(3)
  const previous = logs.displayed.value
  const a = logs.load(), stale = take(3)
  const b = logs.load(), current = take(3)
  scope.stop()
  current.ok(50)
  stale.fail()
  await Promise.all([a, b, logs.load(), logs.turn(-1)])
  expect(calls).toHaveLength(0)
  expect(logs.displayed.value).toBe(previous)
  expect([logs.loading.value, logs.error.value]).toEqual([true, ''])
})

test('an empty detail page keeps its log source, but switching records clears it', async () => {
  const id = ref(A)
  const scope = effectScope()
  const logs = scope.run(() => useRequestDetailLogs(() => id.value, () => true, async () => ({
    page: 3, page_size: 100, items: [], total: 0, source: 'memory' as const, dropped: 0,
  })))!
  try {
    await logs.load(3)
    expect(logs.displayed.value).toMatchObject({ page: 1, source: 'memory', dropped: 0 })
    id.value = 'B'
    expect(logs.displayed.value.source).toBeUndefined()
    expect(logs.displayed.value.dropped).toBeUndefined()
  } finally { scope.stop() }
})
