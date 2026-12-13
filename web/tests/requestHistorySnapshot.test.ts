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

test('replacement and successful empty results discard the previous snapshot', () => {
  snapshot.remember(page, 2, 5, now)
  const second = { ...page, page: 2 }
  snapshot.remember(second, 2, 5, now)
  expect(snapshot.restore(page, 2, 5, now)).toBeUndefined()
  expect(snapshot.restore(second, 2, 5, now)).toBeDefined()
  snapshot.remember({ ...page, items: [], total: 0 }, 2, 5, now)
  expect(snapshot.restore(second, 2, 5, now)).toBeUndefined()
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

test('the console purges the snapshot and a reader from an earlier session cannot repopulate it', () => {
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
