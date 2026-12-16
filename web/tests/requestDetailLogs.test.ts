import { expect, test } from 'bun:test'
import { effectScope, nextTick, ref } from 'vue'
import type { LogPage } from '../src/api/operations.ts'
import { getToken, setToken } from '../src/api/client.ts'
import { useRequestDetailLogs } from '../src/components/useRequestDetailLogs.ts'

const A = ' request A+%/中文 '
function fixture() {
  const id = ref(A)
  const active = ref(true)
  const finished = ref(false)
  const scope = effectScope()
  const calls: {
    params: URLSearchParams; signal: AbortSignal
    reply: (value: unknown) => void; ok: (total?: number, running?: boolean) => void; fail: () => void
  }[] = []
  const logs = scope.run(() => useRequestDetailLogs(() => id.value, () => active.value, (params, signal) =>
    new Promise<LogPage>((resolve, reject) => {
      const page = Number(params.get('page'))
      calls.push({
        params, signal, reply: value => resolve(value as LogPage), fail: () => reject(new Error('temporary error')),
        ok(total = 251, running = false) {
          const start = (page - 1) * 100
          const items = Array.from({ length: Math.max(0, Math.min(100, total - start)) }, (_, i) =>
            ({
              request_id: params.get('request_id')!, category: 'model' as const, ts: '', ts_ms: start + i + 1,
              level: 'INFO', name: 'fixture', message: params.get('request_id')!,
            }))
          resolve({ page, items, total, page_size: 100, ...(running && { sampled_running: true }) })
        },
      })
    }), () => finished.value,
  ))!
  function take(page: number) {
    const call = calls.shift()
    expect(call).toBeDefined()
    const filters = new URLSearchParams(call!.params)
    filters.delete('with_running') // Detail integration tests the sampling flag independently.
    expect(Object.fromEntries(filters)).toEqual({
      request_id: id.value, with_positions: '1', category: 'model', level: 'DEBUG', order: 'asc', page: String(page), page_size: '100',
    })
    return call!
  }
  async function show(page: number) {
    const read = logs.load(page)
    take(page).ok()
    await read
  }
  return { id, active, finished, logs, scope, calls, take, show }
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

test.each(['before', 'after'])('page sampled while running arrives %s completion: recheck that page once, including a rotated archive', async order => {
  const { logs, finished, scope, calls, take, show } = fixture()
  try {
    await show(3)
    const refresh = logs.load()
    const sampled = take(3)
    if (order === 'after') finished.value = true
    sampled.ok(252, true)
    await nextTick()
    if (order === 'before') {
      expect(logs.displayed.value.total).toBe(252)
      expect(calls).toHaveLength(0)
      finished.value = true
    }
    await nextTick()
    expect(logs.loading.value).toBe(true)
    expect(logs.displayed.value.items.at(-1)?.ts_ms).toBe(252)
    const recheck = take(3)
    expect(recheck.params.toString()).toBe(sampled.params.toString())
    // The recheck itself lost its last page to rotation.
    // Keep the visible page until the corrected one succeeds.
    recheck.ok(126)
    await nextTick()
    expect(logs.displayed.value.total).toBe(252)
    take(2).ok(126)
    await refresh
    await nextTick()
    expect([logs.displayed.value.page, logs.displayed.value.total, logs.loading.value, calls.length])
      .toEqual([2, 126, false, 0])
  } finally { scope.stop() }
})

test.each(['failure', 'still running'])('a recheck with %s preserves rows and never retries itself', async outcome => {
  const { logs, finished, scope, calls, take, show } = fixture()
  try {
    const first = logs.load()
    take(1).ok(2, true)
    await first
    finished.value = true
    await nextTick()
    if (outcome === 'failure') take(1).fail()
    else take(1).ok(1, true)
    await nextTick()
    expect(logs.error.value).toContain(outcome === 'failure' ? 'temporary error' : '刷新')
    expect(logs.displayed.value.total).toBe(2)
    expect(logs.loading.value).toBe(false)
    expect(calls).toHaveLength(0)
    await show(1)
    expect(logs.error.value).toBe('')
  } finally { scope.stop() }
})

test.each(['leave', 'switch', 'failed turn', 'token', 'newer page'])('a sampled page is invalidated on %s before the detail finishes', async change => {
  const { logs, id, active, finished, scope, calls, take } = fixture()
  try {
    const first = logs.load()
    take(1).ok(200, true)
    await first
    if (change === 'leave') { active.value = false; active.value = true }
    if (change === 'switch') { id.value = 'B'; id.value = A }
    if (change === 'token') setToken(getToken())
    if (change === 'failed turn' || change === 'newer page') {
      const turn = logs.turn(1)
      if (change === 'failed turn') take(2).fail()
      else take(2).ok()
      await turn
    }
    finished.value = true
    await nextTick()
    expect(calls).toHaveLength(0)
  } finally { scope.stop() }
})

test.each(['initial', 'recheck'])('session replacement fences a late %s log page, even for the same token', async phase => {
  const { logs, finished, scope, calls, take } = fixture()
  try {
    const first = logs.load()
    if (phase === 'recheck') {
      take(1).ok(2, true)
      await first
      finished.value = true
      await nextTick()
    }
    const late = take(1)
    const previous = logs.displayed.value
    setToken(getToken())
    late.ok(3, phase === 'initial')
    await first
    await nextTick()
    expect(logs.displayed.value).toBe(previous)
    expect(logs.error.value).toBe('')
    await logs.load()
    expect(calls).toHaveLength(0)
  } finally { scope.stop() }
})

test.each(['turn', 'failed', 'hidden', 'loading'])(
  'capture just the visible page and offset, even while %s', async mode => {
    const { logs, scope, take, active, show, id } = fixture()
    try {
      const target = { page: 2, top: 680 }
      expect(logs.position()).toBeUndefined()
      if (mode === 'loading') logs.enter(target)
      else {
        await show(2)
        logs.region.value = { scrollTop: 680 } as HTMLElement
        await nextTick()
      }
      if (mode === 'hidden') {
        active.value = false
        logs.region.value = undefined
      } else {
        const read = mode === 'loading' ? logs.load() : logs.turn(1)
        const pending = take(mode === 'loading' ? 2 : 3)
        if (mode === 'failed') pending.fail()
        else {
          expect(logs.position()).toEqual(target)
          active.value = false
          pending.ok()
        }
        await read
      }
      expect(logs.position()).toEqual(target)
      id.value = ''
      expect(logs.position()).toBeUndefined()
    } finally { scope.stop() }
  })

test('a session replacement also fences an unconsumed return position', () => {
  const { logs, scope } = fixture()
  try {
    logs.enter({ page: 2, top: 650 })
    expect(logs.position()).toEqual({ page: 2, top: 650 })
    setToken(getToken())
    expect(logs.position()).toBeUndefined()
  } finally { scope.stop() }
})

const row = { ts: '', ts_ms: 0, name: 'log', request_id: A, category: 'model', level: 'INFO', message: '' }
const tail = { page: 2, page_size: 100, items: [row, row], total: 102 }

test('reject incomplete or unrelated pages before rotation or running-sample rechecks; retry the submitted page', async () => {
  const { logs, scope, calls, show, take, finished } = fixture()
  try {
    await show(1)
    const visible = logs.displayed.value
    for (const data of [
      {}, null, { ...tail, page: 1 }, { ...tail, page_size: 10 }, { ...tail, total: -1 }, { ...tail, total: '102' },
      { ...tail, total: 102.5 }, { ...tail, items: [] }, { ...tail, items: [row], partial: true },
      { ...tail, items: {} }, { ...tail, items: [row, null] }, { ...tail, total: 101 }, { ...tail, count: 1 },
      { ...tail, ok: false }, { ...tail, total_truncated: true }, { ...tail, partial: 'true' },
      { ...tail, source: 'unknown' }, { ...tail, dropped: {} }, { ...tail, sampled_running: 1 },
      { ...tail, source: 'memory', partial: true }, { ...tail, sampled_running: true, items: [] },
      { ...tail, total: 9 }, // Out of range with rows must not start another read.
      ...[{ request_id: A.trim() }, { category: 'system' }, { level: {} }, { ts: 0 }, { message: null }]
        .map(fields => ({ ...tail, items: [row, { ...row, ...fields }] })),
    ]) {
      const read = logs.turn(1)
      take(2).reply(data)
      await nextTick()
      expect(calls).toHaveLength(0)
      await read
      expect(logs.displayed.value).toBe(visible)
      expect(logs.error.value).toContain('关联日志数据不完整')
      expect(logs.loading.value).toBe(false)
    }
    finished.value = true
    await nextTick()
    expect(calls).toHaveLength(0)
    const retry = logs.load()
    take(2).reply(tail)
    await retry
    expect(logs.displayed.value).toBe(tail)
    expect(logs.error.value).toBe('')
  } finally { scope.stop() }
})

test('a partial scan and memory can return short final pages with repeated rows, or zero matches', async () => {
  const { logs, scope, take, calls } = fixture()
  try {
    for (const meta of [{ source: 'archive', partial: true, dropped: 3 }, { source: 'memory', dropped: 0 }]) {
      const read = logs.load(3)
      take(3).reply({ ...tail, page: 3, items: [], ...meta })
      await nextTick()
      const data = { ...tail, ...meta, ok: true, count: 2, total_truncated: false, extra: 7 }
      take(2).reply(data)
      await read
      expect(logs.displayed.value).toBe(data)
      const refresh = logs.load()
      take(2).reply({ ...tail, ...meta, items: [], total: 0 })
      await refresh
      expect(logs.displayed.value).toMatchObject({ ...meta, items: [], total: 0, page: 1 })
      expect(calls).toHaveLength(0)
    }
  } finally { scope.stop() }
})

test('a failed rotation correction keeps the visible page and retries just the corrected target', async () => {
  const { logs, scope, take, show, calls } = fixture()
  try {
    await show(3)
    const page = logs.displayed.value
    const read = logs.load()
    take(3).ok(102)
    await nextTick()
    take(2).reply({ ...tail, items: [] })
    await read
    expect(logs.displayed.value).toBe(page)
    expect(logs.position()?.page).toBe(3)
    const retry = logs.load()
    take(2).reply(tail)
    await retry
    expect(logs.displayed.value).toBe(tail)
    expect(calls).toHaveLength(0)
  } finally { scope.stop() }
})

const mark = (i: number) => String(i).padStart(22, '0')
function numbered() {
  // A matching ID, message and timestamp do not distinguish these rows.
  return { ...tail, total: 104, source: 'archive', items: [row, row, row, row], positions: [1, 2, 3, 4].map(mark) }
}
function scaledPane(height: number, scrollTop: number, scale: number) {
  const pane = {
    scrollTop,
    offsetHeight: 100,
    getBoundingClientRect: () => ({ top: 35, height: 100 * scale }),
    children: Array.from({ length: 4 }, (_, i) => ({
      getBoundingClientRect() {
        const top = 35 + (height * i - pane.scrollTop) * scale
        return { top, height: height * scale, bottom: top + height * scale }
      },
    })),
  }
  return pane as unknown as HTMLElement
}

test.each(['tab', 'detail first', 'logs first', 'moved', 'missing', 'duplicate', 'blank',
  'partial', 'dropped', 'malformed', 'old server', 'shorter row', 'unmarked source', 'ambiguous source'])(
  'related logs use a unique archive position once, not the old row index: %s', async mode => {
    const { logs, take, scope, active } = fixture()
    try {
      const before = numbered()
      if (mode === 'unmarked source') before.positions[1] = ''
      if (mode === 'ambiguous source') before.positions[0] = mark(2)
      const first = logs.load(2)
      take(2).reply(before)
      await first
      logs.region.value = scaledPane(140, 160, .95)
      await nextTick()
      const saved = logs.position()!
      const unmarked = mode.endsWith('source')
      expect(saved).toEqual(unmarked ? { page: 2, top: 160 }
        : { page: 2, top: 160, reading: { mark: mark(2), offset: -20 } })
      active.value = false
      logs.region.value = undefined
      await nextTick()
      expect(logs.position()).toEqual(saved)
      if (mode !== 'tab') logs.enter(saved)
      active.value = true
      const pane = scaledPane(mode === 'shorter row' ? 18 : 230, 0, .975)
      if (mode !== 'logs first') logs.region.value = pane
      const read = logs.load()
      const next = numbered()
      if (mode === 'moved') next.positions = [4, 1, 2, 3].map(mark)
      if (mode === 'missing') next.positions[1] = mark(5)
      if (mode === 'duplicate') next.positions[2] = mark(2)
      if (mode === 'blank') next.positions[1] = ''
      if (mode === 'partial') Object.assign(next, { partial: true })
      if (mode === 'dropped') Object.assign(next, { dropped: 1 })
      if (mode === 'malformed') next.positions[3] = 'bad'
      if (mode === 'old server') Reflect.deleteProperty(next, 'positions')
      await nextTick()
      if (mode === 'tab') {
        expect(pane.scrollTop).toBeCloseTo(250)
        pane.scrollTop = 75
      }
      take(2).reply(next)
      await read
      if (mode === 'logs first') logs.region.value = pane
      await nextTick()
      if (mode === 'shorter row') expect(pane.scrollTop).toBeCloseTo(18.5)
      else expect(pane.scrollTop).toBeCloseTo(mode === 'tab' ? 75 : mode === 'moved' ? 480
        : mode === 'detail first' || mode === 'logs first' ? 250 : 160)
      pane.scrollTop = 91
      const refresh = logs.load()
      take(2).reply(numbered())
      await refresh
      await nextTick()
      expect(pane.scrollTop).toBe(91)
    } finally { scope.stop() }
  })
