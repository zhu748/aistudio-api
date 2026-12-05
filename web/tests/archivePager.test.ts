import { expect, test } from 'bun:test'
import type { Page } from '../src/api/operations.ts'
import type { LogEntry } from '../src/types'
import { useArchivePager } from '../src/components/logs/useArchivePager.ts'

const initial = { search: '', level: 'INFO', model: 'model-A' }
function fixture() {
  const calls: { page: number; filters: typeof initial; ok: (total?: number) => void; fail: () => void }[] = []
  const pager = useArchivePager(initial, (page, filters) => new Promise<Page<LogEntry>>((resolve, reject) => {
    calls.push({
      page, filters,
      ok(total = 237) {
        const offset = (page - 1) * 100
        const items = Array.from({ length: Math.max(0, Math.min(100, total - offset)) }, (_, i) => {
          const id = offset + i + 1
          return { ts: '', ts_ms: id, level: 'INFO', name: 'fixture', message: String(id) }
        })
        resolve({ page, items, total, page_size: 100 })
      },
      fail: () => reject(new Error('archive unavailable')),
    })
  }))
  function request(page: number, filters = initial) {
    const next = calls.shift()
    expect([next?.page, next?.filters]).toEqual([page, filters])
    return next!
  }
  async function show(page: number) {
    const pending = pager.load(page)
    request(page).ok()
    expect(await pending).toBe(true)
  }
  return { pager, request, show }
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
  expect(pager.displayed.value).toEqual({ page: 1, total: 0, items: [] })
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
