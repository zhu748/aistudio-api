import { afterEach, expect, test } from 'bun:test'
import { createRenderer, h, reactive } from 'vue'
import { setToken } from '../src/api/client.ts'
import {
  createRequestHistorySnapshot, provideRequestHistorySnapshot, useRequestHistorySnapshot,
} from '../src/composables/requestHistorySnapshot.ts'

const now = 5000
const page = {
  scope: '{"model":"sample"}', page: 1, page_size: 50, total: 60,
  items: [{
    request_id: 'req_fixture', started_at: 1, model: 'sample', account_id: 'fixture', account_name: 'Local',
    protocol: 'openai', is_stream: false, result: 'success', status_code: 200, delivery_state: 'delivered',
    first_byte_ms: 100, elapsed_ms: 120, attempt_count: 1, total_tokens: 10,
    key_id: 'not-used-in-list', payload: { text: 'not part of a summary snapshot' },
  }],
}
const snapshot = createRequestHistorySnapshot()
afterEach(snapshot.clear)

test('a completed snapshot is one page and contains only its specified display fields', () => {
  snapshot.remember({ ...page, detail: 'not a display field' } as typeof page, 2, 5, now)
  const result = snapshot.restore(page, 2, 5, now)
  expect(result?.page).not.toHaveProperty('detail')
  expect(result?.page.items[0]).not.toHaveProperty('key_id')
  expect(result?.page.items[0]).not.toHaveProperty('payload')
  expect(result?.page.items[0]).toHaveProperty('request_id', page.items[0].request_id)
  expect(snapshot.restore({ ...page, scope: '{"model":"different"}' }, 2, 5, now)).toBeUndefined()
  expect(snapshot.restore({ ...page, page: 2 }, 2, 5, now)).toBeUndefined()
  expect(snapshot.restore(page, 2, 5, now + 119_999)).toBeDefined()
  expect(snapshot.restore(page, 2, 5, now + 120_000)).toBeUndefined()
})

test('a confirmed zero first page replaces old rows only for that exact position', () => {
  snapshot.remember(page, 2, 5, now)
  const second = { ...page, page: 2 }
  snapshot.remember(second, 2, 5, now)
  expect(snapshot.restore(page, 2, 5, now)).toBeUndefined()
  expect(snapshot.restore(second, 2, 5, now)).toBeDefined()
  const zero = { ...page, items: [], total: 0 }
  snapshot.remember(zero, 2, 5, now)
  expect(snapshot.restore(second, 2, 5, now)).toBeUndefined()
  expect(snapshot.restore({ ...zero, scope: '{}' }, 2, 5, now)).toBeUndefined()
  expect(snapshot.restore(page, 2, 5, now + 119_999)?.page).toEqual(zero)
  expect(snapshot.restore(page, 2, 5, now + 120_000)).toBeUndefined()
})

test.each([
  { ...page, items: [] },
  { ...page, items: [], total: 0, page: 2 },
  { ...page, items: [], total: 0, page_size: 0 },
  { ...page, items: [], total: 0, scope: 'x'.repeat(65_537) },
])('does not cache a partial, out-of-range or oversized empty page', invalid => {
  snapshot.remember(invalid, 2, 5, now)
  expect(snapshot.restore(invalid, 2, 5, now)).toBeUndefined()
})

test('clock rollback invalidates rather than extends the previous read', () => {
  snapshot.remember(page, 2, 5, now)
  expect(snapshot.restore(page, 2, 5, now - 1)).toBeUndefined()
  expect(snapshot.restore(page, 2, 5, now)).toBeUndefined()
})

test.each([
  { ...page, items: Array.from({ length: 51 }, () => page.items[0]) },
  { ...page, items: [{ ...page.items[0], model: 'a'.repeat(65_537) }] },
  { ...page, scope: 'a'.repeat(65_537) },
])('does not retain a snapshot beyond its row or text budget', oversized => {
  snapshot.remember(oversized, 2, 5, now)
  expect(snapshot.restore(oversized, 2, 5, now)).toBeUndefined()
})

test.each([[3, 5], [2, 6]])('clears saved data when session or history generation changes', (session, generation) => {
  snapshot.remember(page, 2, 5, now)
  expect(snapshot.restore(page, session, generation, now)).toBeUndefined()
  expect(snapshot.restore(page, 2, 5, now)).toBeUndefined()
})

function provideReader() {
  const renderer = createRenderer<object, object>({
    createElement: () => ({}), createText: () => ({}), createComment: () => ({}), insert() {},
    remove() {}, patchProp() {}, setText() {}, setElementText() {}, parentNode: () => null, nextSibling: () => null,
  })
  const state = reactive({ token: 'fixture', access: true, generation: 0 })
  let reader!: ReturnType<typeof useRequestHistorySnapshot>
  const app = renderer.createApp({
    setup() {
      provideRequestHistorySnapshot(() => state.token, () => state.access, () => state.generation)
      const Child = { setup() { reader = useRequestHistorySnapshot(); return () => null } }
      return () => h(Child)
    },
  })
  app.mount({})
  return { app, reader, state }
}

test('the console purges the snapshot and a reader from an earlier session cannot repopulate it', () => {
  const { app, reader, state } = provideReader()
  try {
    reader.remember(page, 0, Date.now())
    expect(reader.restore(page, 0)).toBeDefined()
    state.generation = 1
    expect(reader.restore(page, 0)).toBeUndefined()
    reader.remember(page, 0, Date.now())
    expect(reader.restore(page, 1)).toBeUndefined()
    reader.remember(page, 1, Date.now())
    expect(reader.restore(page, 1)).toBeDefined()
    state.access = false
    expect(reader.restore(page, 1)).toBeUndefined()
    setToken('')
    reader.remember(page, 1, Date.now())
    expect(reader.restore(page, 1)).toBeUndefined()
  } finally {
    app.unmount()
  }
})

test.each(['login', 'logout', 'clear', 'access'])('empty history cannot cross a %s change', mode => {
  const { app, reader, state } = provideReader()
  try {
    const zero = { ...page, items: [], total: 0, scope: '{"account_id":"fixture","model":"sample"}' }
    const readAt = Date.now()
    reader.remember(zero, 0, readAt)
    expect(reader.restore(zero, 0)?.readAt).toBe(readAt)
    expect(reader.recent('fixture', 0, readAt)).toBeUndefined()
    if (mode === 'login') state.token = 'other'
    if (mode === 'logout') setToken('')
    if (mode === 'clear') state.generation++
    if (mode === 'access') { state.access = false; state.access = true }
    expect(reader.restore(zero, 0)).toBeUndefined()
    expect(reader.restore(zero, state.generation)).toBeUndefined()
  } finally { app.unmount() }
})

test.each(['matching', 'empty', 'too old', 'expired', 'wrong ID', 'other filter', 'other page', 'short page',
  'oversized', 'cleared', 'logged out'])('recent calls use only the matching first page: %s', mode => {
  const { app, reader, state } = provideReader()
  const leftAt = Date.now()
  const empty = mode === 'empty'
  const scope = mode === 'other filter' ? '{"account_id":"fixture","model":"sample"}' : '{"account_id":"fixture"}'
  const id = mode === 'wrong ID' ? 'other' : 'fixture'
  const items = Array.from({ length: empty ? 0 : mode === 'short page' ? 3 : 7 }, (_, i) =>
    ({ ...page.items[0], account_id: id, request_id: 'row' + i }))
  if (mode === 'oversized') items[0].model = 'm'.repeat(65537)
  const list = { ...page, items, total: empty ? 0 : 7, scope, page: mode === 'other page' ? 2 : 1 }
  const readAt = mode === 'too old' ? leftAt - 1 : mode === 'expired' ? leftAt - 120001 : leftAt
  try {
    reader.remember(list, 0, readAt)
    if (mode === 'cleared') state.generation++
    if (mode === 'logged out') state.access = false
    const recent = reader.recent('fixture', 0, mode === 'expired' ? readAt : leftAt)
    if (mode === 'matching') {
      expect(recent?.map(row => row.request_id)).toEqual(items.slice(0, 5).map(row => row.request_id))
      expect(recent?.[0]).toBe(reader.restore(list, 0)?.page.items[0])
      expect(recent?.[0]).not.toHaveProperty('payload')
    } else if (empty) {
      expect(recent).toEqual([])
      expect(reader.restore(list, 0)?.page.items).toEqual([])
    } else expect(recent).toBeUndefined()
  } finally { app.unmount() }
})

test.each(['first', 'fifth', 'ties', 'replaced', 'mixed case', 'missing', 'few matches', 'short complete',
  'short response', 'other filter', 'page two', 'reserved', 'delivery', 'legacy pending', 'no confirmation',
  'moved off top five', 'late failure', 'old', 'expired', 'one interval', 'slow', 'rollback',
  'other request', 'unknown receipt', 'broken', 'legacy', 'same tick', 'oversized', 'clear', 'logout'])(
  'recent calls on return from a request opened over the global first page: %s', mode => {
    const { app, reader, state } = provideReader()
    const readAt = Date.now() - (mode === 'expired' ? 120001 : mode === 'one interval' ? 10000 : 1)
    const startedAt = readAt + (mode === 'slow' ? -10000 : mode === 'rollback' ? 1 : 0)
    const leftAt = readAt + (mode === 'old' ? 1 : mode === 'same tick' ? 0 : mode === 'slow' ? -11000 : -1)
    const id = mode === 'reserved' ? '__unassigned__' : 'fixture'
    const items = Array.from({ length: 50 }, (_, i) => ({
      ...page.items[0], started_at: mode === 'ties' ? 1 : 123 - i, request_id: 'r' + (99 - i),
      account_id: i % 8 === 1 ? id : 'Fixture',
    }))
    if (mode === 'mixed case' || mode === 'few matches') {
      for (let i = 33; i < items.length; i++) items[i].account_id = mode === 'mixed case' ? 'Fixture' : 'other'
    }
    if (mode === 'short complete') items.length = 32
    if (mode === 'short response') items.length = 48
    if (mode === 'oversized') items[0].model = 'x'.repeat(65537)
    if (mode === 'legacy') {
      items[9].delivery_state = 'expired'
      Reflect.deleteProperty(items[25], 'delivery_state')
    }
    if (mode === 'broken') items[17].delivery_state = 'broken'
    if (mode === 'unknown receipt') items[9].delivery_state = 'unknown'
    if (mode === 'delivery') items[33].delivery_state = 'awaiting_delivery'
    if (mode === 'legacy pending') items[17].result = 'awaiting_delivery'
    const list = { ...page, scope: mode === 'other filter' ? '{"model":"sample"}' : '{}',
      items, page: mode === 'page two' ? 2 : 1, total: mode === 'short complete' ? items.length : 140 }
    const index = mode === 'moved off top five' ? 41 : mode === 'fifth' ? 33 : mode === 'missing' ? 0 : 1
    const checked = (row: { request_id: string }) => row.request_id === items[index].request_id
    try {
      reader.remember(list, 0, readAt, startedAt)
      if (mode !== 'no confirmation') reader.confirmRecent(0, checked)
      if (mode === 'late failure') reader.confirmRecent(0)
      if (mode === 'replaced') reader.remember(list, 0, readAt)
      if (mode === 'clear') state.generation++
      if (mode === 'logout') state.access = false
      const requestId = mode === 'other request' ? 'other' : items[index].request_id
      const recent = reader.recent(id, 0, leftAt, requestId)
      if (['first', 'fifth', 'ties', 'legacy'].includes(mode)) {
        expect(recent?.map(row => row.request_id)).toEqual([1, 9, 17, 25, 33].map(i => items[i].request_id))
        expect(recent?.[0]).not.toHaveProperty('payload')
        expect(recent?.[0]).toBe(reader.restore(list, 0)?.page.items[1])
        expect(reader.restore({ scope: '{"account_id":"fixture"}', page: 1 }, 0)).toBeUndefined()
        expect(reader.restore(list, 0)?.page.total).toBe(140)
        expect(reader.restore(list, 0)?.page.items).toHaveLength(50)
        expect(reader.recent(id, 0, leftAt, requestId)).toBeUndefined()
      } else expect(recent).toBeUndefined()
    } finally { app.unmount() }
  })
