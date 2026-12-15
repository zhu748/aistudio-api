import { expect, test } from 'bun:test'
import type { Page } from '../src/api/operations.ts'
import type { LogEntry } from '../src/types'
import { refreshSuperseded } from '../src/composables/usePageRefresh.ts'
import { useArchivePager } from '../src/components/logs/useArchivePager.ts'

const initial = { search: '', level: 'INFO', model: 'model-A' }
function fixture() {
  const calls: { page: number; filters: typeof initial; signal: AbortSignal; reply: (value: unknown) => void; ok: (total?: number, size?: number) => void; fail: () => void }[] = []
  const pager = useArchivePager(initial, (page, filters, signal) => new Promise<Page<LogEntry>>((resolve, reject) => {
    calls.push({
      page, filters, signal, reply: value => resolve(value as Page<LogEntry>),
      ok(total = 237, size = 100) {
        const offset = (page - 1) * size
        const items = Array.from({ length: Math.max(0, Math.min(size, total - offset)) }, (_, i) => {
          const id = offset + i + 1
          return { ts: '', ts_ms: id, level: 'INFO', name: 'fixture', message: String(id) }
        })
        resolve({ page, items, total, page_size: size })
      },
      fail: () => reject(new Error('archive unavailable')),
    })
  }))
  function request(page: number, filters = initial) {
    const next = calls.shift()
    expect([next?.page, next?.filters]).toEqual([page, filters])
    return next!
  }
  async function show(page: number, total = 237) {
    const pending = pager.load(page)
    request(page).ok(total)
    expect(await pending).toBe(true)
  }
  return { pager, request, show, calls }
}

test.each([[1, 1, 2], [3, -1, 2]] as const)(
  'failed turn from %i by %i keeps the displayed result; the next click requests %i',
  async (from, delta, to) => {
    const { pager, request, show } = fixture()
    await show(from)
    const previous = pager.displayed.value
    const turn = pager.turn(delta)
    expect(pager.displayed.value).toBe(previous)
    request(to).fail()
    expect(await turn).toBe(false)
    expect(pager.error.value).toBe('archive unavailable')
    expect(pager.displayed.value).toBe(previous)
    const retry = pager.turn(delta)
    request(to).ok(101)
    expect(await retry).toBe(true)
    const { page, items, total } = pager.displayed.value
    expect([page, items.map(i => i.ts_ms), total]).toEqual([2, [101], 101])
    expect(pager.error.value).toBe('')
  },
)

test('Refresh retries a pending turn or failed Query without relabeling the displayed rows', async () => {
  const { pager, request, show } = fixture()
  await show(3)
  const previous = pager.displayed.value
  const turn = pager.turn(-1)
  const old = request(2)
  const refresh = pager.load()
  const current = request(2)
  expect(old.signal.aborted).toBe(true)
  expect(current.signal.aborted).toBe(false)
  old.ok()
  expect(await turn).toBe(false)
  expect(pager.loading.value).toBe(true)
  expect(pager.displayed.value).toBe(previous)
  current.fail()
  expect(await refresh).toBe(false)
  const query = pager.load(1)
  request(1).fail()
  expect(await query).toBe(false)
  expect(pager.displayed.value).toBe(previous)
  const retry = pager.load()
  request(1).ok(0)
  expect(await retry).toBe(true)
  expect(pager.displayed.value.items).toHaveLength(0)
  expect([pager.displayed.value.page, pager.displayed.value.total, pager.loading.value, pager.error.value])
    .toEqual([1, 0, false, ''])
})

test('replacing a filter clears its page metadata and prevents late rows or errors crossing scopes', async () => {
  const { pager, request, show } = fixture()
  await show(2)
  const failed = pager.load(2)
  request(2).fail()
  expect(await failed).toBe(false)
  const old = pager.turn(1)
  const stale = request(3)
  const nextScope = { ...initial, model: 'model-B' }
  pager.clear(nextScope)
  expect(stale.signal.aborted).toBe(true)
  expect(pager.displayed.value).toEqual({ page: 1, total: 0, page_size: 100, items: [] })
  expect([pager.error.value, pager.loading.value]).toEqual(['', false])
  const retry = pager.load()
  request(1, nextScope).ok(1)
  expect(await retry).toBe(true)
  stale.fail()
  expect(await old).toBe(false)
  expect(pager.error.value).toBe('')
  const current = pager.displayed.value
  const abandoned = pager.load()
  const late = request(1, nextScope)
  pager.invalidate()
  expect(late.signal.aborted).toBe(true)
  late.ok(237)
  expect(await abandoned).toBe(false)
  expect(pager.displayed.value).toBe(current)
})

test('failed new query: refresh retries its filters, arrows still belong to the displayed rows', async () => {
  const { pager, request, show } = fixture()
  await show(2)
  const previous = pager.displayed.value
  const filters = { ...initial, search: 'amber', level: 'WARNING' }
  const query = pager.load(1, filters)
  request(1, filters).fail()
  expect(await query).toBe(false)
  const refresh = pager.load()
  request(1, filters).fail()
  expect(await refresh).toBe(false)
  expect(pager.displayed.value).toBe(previous)
  const turn = pager.turn(1)
  request(3).ok()
  expect(await turn).toBe(true)
  const retry = pager.load()
  request(3).ok()
  expect(await retry).toBe(true)
})

test.each([11, 0, 237])('a lost page is replaced by page 1 even if the total changes again to %i', async total => {
  const { pager, request, show, calls } = fixture()
  await show(3, 209)
  const previous = pager.displayed.value
  const refresh = pager.refresh()
  request(3).ok(101)
  await Promise.resolve()
  expect(pager.displayed.value).toBe(previous)
  expect(pager.loading.value).toBe(true)
  expect(pager.error.value).toBe('')
  request(1).ok(total)
  expect(await refresh).toBe(true)
  const page = pager.displayed.value
  expect([page.page, page.total, page.items.length]).toEqual([1, total, Math.min(100, total)])
  expect(calls).toHaveLength(0)
  const repeat = pager.refresh()
  request(1).ok(total)
  expect(await repeat).toBe(true)
  expect(calls).toHaveLength(0)
})

test.each([
  [0, 1, 0], [201, 3, 1], [209, 3, 9],
])('zero or still-valid last page at %i needs only its original read', async (total, target, count) => {
  const { pager, request, show, calls } = fixture()
  await show(3, 209)
  const current = pager.refresh()
  request(3).ok(total)
  await Promise.resolve()
  expect(calls).toHaveLength(0)
  expect(await current).toBe(true)
  expect([pager.displayed.value.page, pager.displayed.value.items.length]).toEqual([target, count])
  const repeat = pager.refresh()
  request(target).ok(total)
  expect(await repeat).toBe(true)
})

test('rollover uses the returned page size, including a full final page', async () => {
  const { pager, request, calls } = fixture()
  const valid = pager.load(3)
  request(3).ok(75, 25)
  await Promise.resolve()
  expect(calls).toHaveLength(0)
  expect(await valid).toBe(true)
  const rollover = pager.refresh()
  request(3).ok(50, 25)
  await Promise.resolve()
  request(1).ok(50, 25)
  expect(await rollover).toBe(true)
  expect(pager.displayed.value.items).toHaveLength(25)
})

test('failed correction keeps rows and their arrows; refresh retries the submitted page and filters', async () => {
  const { pager, request, show } = fixture()
  await show(2)
  const previous = pager.displayed.value
  const next = { ...initial, search: 'amber', model: 'model-B' }
  const query = pager.load(3, next)
  request(3, next).ok(101)
  await Promise.resolve()
  request(1, next).fail()
  expect(await query).toBe(false)
  expect(pager.displayed.value).toBe(previous)
  expect(pager.error.value).toBe('archive unavailable')
  const retry = pager.refresh()
  request(3, next).fail()
  expect(await retry).toBe(false)
  expect(pager.displayed.value).toBe(previous)
  const back = pager.turn(-1)
  request(1, initial).ok(11)
  expect(await back).toBe(true)
  expect(pager.error.value).toBe('')
})

test.each(['success', 'failure'] as const)('superseded correction %s cannot settle the replacement or toast', async outcome => {
  const { pager, request, show, calls } = fixture()
  await show(3, 209)
  const abandoned = pager.refresh()
  request(3).ok(101)
  await Promise.resolve()
  const stale = request(1)
  const filters = { ...initial, model: 'model-B' }
  pager.clear(filters)
  const pending = pager.refresh()
  const current = request(1, filters)
  if (outcome === 'success') stale.ok(11)
  else stale.fail()
  expect(await abandoned).toBe(refreshSuperseded)
  expect(pager.displayed.value.items).toHaveLength(0)
  expect([pager.loading.value, pager.error.value]).toEqual([true, ''])
  current.ok(4)
  expect(await pending).toBe(true)
  expect(pager.displayed.value.items).toHaveLength(4)
  expect(calls).toHaveLength(0)
})

test.each(['first', 'follow-up'] as const)('unmount during the %s read suppresses a late result', async stage => {
  const { pager, request, show, calls } = fixture()
  await show(3, 209)
  const previous = pager.displayed.value
  const abandoned = pager.refresh()
  let stale = request(3)
  if (stage === 'follow-up') {
    stale.ok(101)
    await Promise.resolve()
    stale = request(1)
  }
  pager.invalidate()
  expect(stale.signal.aborted).toBe(true)
  stale.ok(11)
  expect(await abandoned).toBe(refreshSuperseded)
  expect(pager.displayed.value).toBe(previous)
  expect(calls).toHaveLength(0)
})

test('archive refresh reuses identical rows but still updates notices, link identity and nested metadata', async () => {
  const original = { ts: 'fixed', ts_ms: 100, level: 'INFO', name: 'fixture', message: 'same', request_id: 'a' }
  let row: LogEntry = original
  let dropped = 0
  const pager = useArchivePager(initial, async () => ({
    items: [{ ...row }], total: 1, page: 1, page_size: 100, dropped, partial: !!dropped,
  }))
  await pager.load()
  const first = pager.displayed.value.items
  dropped = 2
  await pager.refresh()
  expect(pager.displayed.value.items).toBe(first)
  expect(pager.displayed.value).toMatchObject({ dropped: 2, partial: true })
  for (const update of [
    { request_id: 'b' }, { name: 'aistudio.thought_signature' },
    { sig_meta: { direction: 'outbound', protocol: 'test', status: 'ok', warm_hits: 1 } },
    { sig_meta: { direction: 'outbound', protocol: 'test', status: 'ok', warm_hits: 2 } },
    { model: 'test' }, { account_id: 'test' }, {},
  ] as const) {
    row = { ...original, ...update }
    await pager.refresh()
    expect(pager.displayed.value.items).toEqual([row])
  }
})

const row = { ts: 'now', level: 'INFO', message: 'repeat', ts_ms: 1, name: 'fixture' }
const first = { page: 1, page_size: 100, items: [row], total: 1 }

test('incomplete archive queries cannot replace the page, filters, notices or retry target', async () => {
  const { pager, request, calls } = fixture()
  const current = pager.load(2)
  request(2).reply({ ...first, page: 2, total: 101, source: 'archive', partial: true, dropped: 7 })
  expect(await current).toBe(true)
  const previous = pager.displayed.value
  const filters = { ...initial, search: 'new' }
  for (const data of [
    null, {}, { ...first, items: null }, { ...first, page: 2, total: 101 },
    { ...first, total: 0 }, { ...first, total: 2 }, { ...first, total: -1, items: [] },
    { ...first, page_size: 0 }, { ...first, page_size: 501 }, { ...first, page_size: 1.5 },
    { ...first, count: 2 }, { ...first, total_truncated: true }, { ...first, ok: false },
    { ...first, source: 'memory', partial: true }, { ...first, dropped: -1 },
    ...[null, {}, { ...row, request_id: 8 }, { ...row, message: {} },
      { ...row, sig_meta: { fingerprints: {} } }].map(item => ({ ...first, items: [row, item], total: 2 })),
  ]) {
    const query = pager.load(1, filters)
    request(1, filters).reply(data)
    expect(await query).toBe(false)
    expect(pager.error.value).toContain('数据不完整')
    expect(pager.displayed.value).toBe(previous)
    expect(pager.returnTarget()).toEqual({ page: 2, filters: initial })
  }
  const retry = pager.refresh()
  request(1, filters).reply({})
  expect(await retry).toBe(false)
  const turn = pager.turn(-1)
  request(1).ok()
  expect(await turn).toBe(true)
  expect(pager.error.value).toBe('')
  expect(calls).toHaveLength(0)
})

test('archive pages accept mixed categories, duplicate rows and missing request IDs', async () => {
  const { pager, request } = fixture()
  const items = [row, row, { ...row, category: 'system', request_id: 'one' },
    { ...row, category: 'model', sig_meta: { fingerprints: null } }]
  const filters = { ...initial, model: '', category: 'all' }
  const target = pager.load(1, filters)
  request(1, filters).reply({ ...first, items, total: 4, source: 'memory', dropped: 0 })
  expect(await target).toBe(true)
  expect(pager.displayed.value.items).toEqual(items)
  const retry = pager.refresh()
  request(1, filters).reply({ ...first, items, total: 4, partial: true })
  expect(await retry).toBe(true)
  expect(pager.displayed.value.items).toBe(items)
  expect(pager.displayed.value.partial).toBe(true)
})

test('a contradictory out-of-range page cannot start a correction or claim zero matches', async () => {
  const { pager, request, show, calls } = fixture()
  await show(2)
  const before = pager.displayed.value
  for (const total of [0, 50]) {
    const pending = pager.refresh()
    request(2).reply({ ...first, page: 2, total })
    await Promise.resolve()
    expect(calls).toHaveLength(0)
    expect(await pending).toBe(false)
    expect(pager.displayed.value).toBe(before)
  }
})

test('a malformed correction cannot consume the submitted page or publish a partial result', async () => {
  const { pager, request, show, calls } = fixture()
  await show(2)
  const before = pager.displayed.value
  const filters = { ...initial, search: 'other' }
  const pending = pager.load(3, filters)
  request(3, filters).ok(50)
  await Promise.resolve()
  const joined = pager.refresh()
  request(1, filters).reply({ ...first, page: 2, total: 101 })
  expect(await Promise.all([pending, joined])).toEqual([false, false])
  expect(pager.displayed.value).toBe(before)
  expect(pager.displayedFilters.value).toEqual(initial)
  const retry = pager.refresh()
  request(3, filters).ok(50)
  await Promise.resolve()
  request(1, filters).ok(11)
  expect(await retry).toBe(true)
  expect(pager.returnTarget()).toEqual({ page: 1, filters })
  expect(calls).toHaveLength(0)
})
