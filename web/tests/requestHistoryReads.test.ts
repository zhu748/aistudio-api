import { afterEach, expect, mock, spyOn, test } from 'bun:test'
import { plugin } from 'bun'
import { createPinia } from 'pinia'
import { createRenderer, nextTick, reactive } from 'vue'
import { compileScript, parse } from 'vue/compiler-sfc'
import { routeLocationKey, routerKey } from 'vue-router'
import type { Page, RequestSummary } from '../src/api/operations.ts'
import { refreshCurrentPage, refreshSuperseded } from '../src/composables/usePageRefresh.ts'

plugin({ name: 'request-history-fixture', setup(build) {
  build.onLoad({ filter: /.*/, namespace: 'requests-fixture' }, async () => {
    const file = `${import.meta.dir}/../src/views/RequestsView.vue`
    const { descriptor } = parse(await Bun.file(file).text(), { filename: file })
    return { contents: compileScript(descriptor, { id: 'requests-fixture' }).content.replace('./useRequestListPager.ts', '@/views/useRequestListPager.ts'), loader: 'ts' }
  })
  build.onResolve({ filter: /\.vue$/ }, (_args) =>
    _args.importer.startsWith('requests-fixture:') ? { path: _args.path, namespace: 'requests-fixture-child' } : undefined)
  build.onLoad({ filter: /.*/, namespace: 'requests-fixture-child' }, () => ({
    contents: 'export default { render() { return null } }', loader: 'js',
  }))
} })
const { default: View } = await import('requests-fixture:View')
const renderer = createRenderer<object, object>({
  createElement: () => ({}), createText: () => ({}), createComment: () => ({}), insert() {},
  remove() {}, patchProp() {}, setText() {}, setElementText() {}, parentNode: () => null, nextSibling: () => null,
})
let stop: (() => void) | undefined
afterEach(() => { stop?.(); stop = undefined; mock.restore() })

function staged<T>() {
  const calls: { signal?: AbortSignal; reply: (value: T) => void }[] = []
  return {
    calls,
    read: (signal?: AbortSignal) => new Promise<Response>((resolve, fail) => {
      calls.push({ signal, reply: value => resolve(Response.json(value)) })
      signal?.addEventListener('abort', () => fail(signal.reason), { once: true })
    }),
  }
}
const opts = { models: [], keys: [], key_names: {}, accounts: [], history_days: 3, enabled: true }
const empty = { items: [], total: 0 }
const page = (number: number, total: number) => ({ ...empty, total, page: number, page_size: 50 })
const flush = async () => { await new Promise(resolve => setTimeout(resolve, 0)) }

function setup(query: Record<string, string> = {}) {
  const history = staged<Page<RequestSummary>>()
  const active = staged<{ items: RequestSummary[]; total: number }>()
  const options = staged<typeof opts>()
  spyOn(globalThis, 'fetch').mockImplementation((input, init) => {
    const url = new URL(String(input), 'http://localhost')
    const signal = init?.signal ?? undefined
    switch (url.pathname) {
      case '/api/requests': return history.read(signal)
      case '/api/requests/active': return active.read(signal)
      case '/api/requests/options': return options.read(signal)
      default: throw new Error(`unexpected fetch ${url}`)
    }
  })
  const route = reactive({ query })
  const router = { replace: async ({ query }: { query: typeof route.query }) => { route.query = query } }
  let state!: ReturnType<typeof View.setup>
  const app = renderer.createApp({ setup() {
    state = View.setup({}, { expose() {} })
    return () => null
  } }).use(createPinia())
  app.provide(routeLocationKey, route as never)
  app.provide(routerKey, router as never)
  app.mount({})
  stop = () => app.unmount()
  return { history: history.calls, active: active.calls, options: options.calls, queries: () => route.query,
    state, navigate: async (query: typeof route.query) => { await router.replace({ query }); await nextTick() } }
}

test('rapid filters abort prior list reads and share pending unfiltered active requests', async () => {
  const ui = setup()
  for (const model of ['a', 'b', 'a', 'c']) await ui.navigate({ model })
  expect(ui.history.map(call => call.signal?.aborted)).toEqual([true, true, true, true, false])
  expect(ui.active).toHaveLength(1)
  ui.history[4].reply(page(1, 9))
  ui.active[0].reply(empty)
  await flush()
  expect(ui.state.total.value).toBe(9)
  expect(ui.state.error.value).toBe('')
  expect(ui.state.activeError.value).toBe('')
  await ui.navigate({ model: 'other' })
  expect(ui.active).toHaveLength(2)
  stop?.(); stop = undefined
  expect([ui.history[5], ui.active[1], ui.options[0]].map(call => call.signal?.aborted)).toEqual([true, true, true])
})

test('superseded manual refresh cancels its history read but last-page correction shares the active read', async () => {
  const ui = setup({ page: '3' })
  const old = refreshCurrentPage()
  await ui.navigate({ page: '3', model: 'new' })
  expect(await old).toBe(refreshSuperseded)
  expect(ui.history.slice(0, 2).map(call => call.signal?.aborted)).toEqual([true, true])
  expect(ui.options[0].signal?.aborted).toBe(true)
  const refresh = refreshCurrentPage()
  expect(ui.options[1].signal?.aborted).toBe(true)
  ui.history[3].reply(page(3, 64))
  await flush()
  expect(ui.queries()).toEqual({ page: '2', model: 'new' })
  expect(ui.active).toHaveLength(1)
  ui.history[4].reply(page(2, 64))
  ui.active[0].reply(empty)
  ui.options[2].reply(opts)
  expect(await refresh).toBe(true)
  expect(ui.state.total.value).toBe(64)
  expect(ui.state.error.value).toBe('')
})

test('reset clears unsubmitted filter controls even on the unfiltered route', async () => {
  const ui = setup()
  ui.state.filters.value.search = 'unsubmitted'
  ui.state.filters.value.protocol = 'openai'
  const reset = ui.state.reset()
  await nextTick()
  expect(ui.state.filters.value.search).toBe('')
  expect(ui.state.filters.value.protocol).toBe('')
  expect(ui.queries()).toEqual({})
  ui.history.at(-1)?.reply(page(1, 0))
  ui.active[0].reply(empty)
  await reset
})

test('a slow active read does not block paging a completed history response', async () => {
  const ui = setup()
  ui.history[0].reply(page(1, 64))
  await flush()
  expect(ui.state.displayed.value.page).toBe(1)
  expect(ui.state.loading.value).toBe(false)
  await ui.state.turn(1)
  await nextTick()
  expect(ui.history).toHaveLength(2)
  expect(ui.active).toHaveLength(1)
  ui.history[1].reply(page(2, 64))
  ui.active[0].reply(empty)
  await flush()
  expect(ui.state.displayed.value.page).toBe(2)
})

test('a page turn and automatic correction preserve the filter draft until filters change', async () => {
  const ui = setup({ model: 'saved' })
  ui.history[0].reply(page(1, 64))
  ui.active[0].reply(empty)
  await flush()
  expect(ui.state.filters.value.model).toBe('saved')
  ui.state.filters.value.model = 'draft'
  ui.state.filters.value.search = 'unsubmitted'
  await ui.state.turn(1)
  await nextTick()
  expect(ui.state.filters.value).toMatchObject({ model: 'draft', search: 'unsubmitted' })
  ui.history[1].reply(page(2, 30))
  await flush()
  expect(ui.queries()).toEqual({ page: '1', model: 'saved' })
  expect(ui.state.filters.value).toMatchObject({ model: 'draft', search: 'unsubmitted' })
  await ui.navigate({ model: 'linked' })
  expect(ui.state.filters.value).toMatchObject({ model: 'linked', search: '' })
})
