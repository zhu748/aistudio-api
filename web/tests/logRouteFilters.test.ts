import { afterEach, expect, jest, mock, spyOn, test } from 'bun:test'
import { plugin } from 'bun'
import { createPinia } from 'pinia'
import { createRenderer, nextTick, reactive } from 'vue'
import { compileScript, parse } from 'vue/compiler-sfc'
import { routeLocationKey } from 'vue-router'
import * as client from '../src/api/client.ts'
import { operationsApi } from '../src/api/operations.ts'

// Exercise the actual SFC setup; full router and rendered controls are integration concerns.
plugin({ name: 'log-route-fixture', setup(build) {
  build.onLoad({ filter: /.*/, namespace: 'log-scope' }, async ({ path }) => {
    const file = `${import.meta.dir}/../src/${path}.vue`
    const { descriptor } = parse(await Bun.file(file).text(), { filename: file })
    return { contents: compileScript(descriptor, { id: 'log-scope' }).content, loader: 'ts' }
  })
  build.onResolve({ filter: /\.vue$/ }, ({ path, importer }) =>
    importer.startsWith('log-scope:') ? { path, namespace: 'log-route-child' } : undefined)
  build.onLoad({ filter: /.*/, namespace: 'log-route-child' }, () => ({ contents: 'export default {}', loader: 'js' }))
} })
const { default: View } = await import('log-scope:views/LogsView')
const { default: Archive } = await import('log-scope:components/HistoricalLogsPanel')
const renderer = createRenderer<object, object>({
  createElement: () => ({}), createText: () => ({}), createComment: () => ({}), insert() {},
  remove() {}, patchProp() {}, setText() {}, setElementText() {}, parentNode: () => null, nextSibling: () => null,
})
let stop: (() => void) | undefined
const doc = Object.getOwnPropertyDescriptor(globalThis, 'document')
afterEach(() => {
  stop?.(); stop = undefined
  if (doc) Object.defineProperty(globalThis, 'document', doc)
  else Reflect.deleteProperty(globalThis, 'document')
  jest.useRealTimers(); mock.restore()
})
const initial = { category: 'system', request_id: 'req-A', model: 'model-A', account_id: 'acct-A', search: 'term-A' }
const defaults = { category: 'model', request_id: '', model: '', account_id: '', search: '' }
function filters(query: Record<string, unknown> = {}) {
  jest.useFakeTimers()
  spyOn(client, 'getToken').mockReturnValue('')
  Object.defineProperty(globalThis, 'document', { configurable: true, value: Object.assign(new EventTarget(), { hidden: true }) })
  const route = reactive({ query }), app = renderer.createApp({ setup() {
    d = View.setup({}, { expose() {} }); return () => null
  } }).use(createPinia())
  let d!: ReturnType<typeof View.setup>
  app.provide(routeLocationKey, route as never); app.mount({}); stop = () => app.unmount()
  const state = () => ({ category: d.category.value, request_id: d.requestFilter.value, model: d.modelFilter.value,
    account_id: d.accountFilter.value, search: d.searchInput.value })
  return { d, state, async navigate(q: Record<string, unknown>) { route.query = q; await nextTick() } }
}
for (const key of Object.keys(initial) as (keyof typeof initial)[]) {
  test(`same-view URL adds, replaces and removes ${key} without changing other fields`, async () => {
    const ui = filters()
    await ui.navigate({ [key]: initial[key] }); expect(ui.state()).toEqual({ ...defaults, [key]: initial[key] })
    await ui.navigate({ [key]: 'other' }); expect(ui.state()).toEqual({ ...defaults, [key]: 'other' })
    await ui.navigate({}); expect(ui.state()).toEqual(defaults)
  })
}
test('unchanged query values do not overwrite manual filters, including equivalent array query values', async () => {
  const ui = filters({ ...initial, model: ['a', 'b'] })
  ui.d.requestFilter.value = 'local'; ui.d.modelFilter.value = 'typed'; ui.d.searchInput.value = 'draft'
  await ui.navigate({ ...initial, model: ['a', 'b'], account_id: 'B', other: 'x' })
  expect(ui.state()).toEqual({ ...initial, request_id: 'local', model: 'typed', account_id: 'B', search: 'draft' })
  await ui.navigate({ ...initial, model: ['a,b'], account_id: 'B' })
  expect(ui.d.modelFilter.value).toBe('a,b')
})
function panel() {
  jest.useFakeTimers()
  const props = reactive({ category: 'model', requestId: '', model: '', accountId: '', initialSearch: '', linkedSearchRevision: 0 })
  const read = spyOn(operationsApi, 'logs').mockResolvedValue({ page: 1, total: 0, page_size: 100, items: [] })
  let d!: ReturnType<typeof Archive.setup>
  const app = renderer.createApp({ setup() { d = Archive.setup(props, { expose() {} }); return () => null } })
  app.mount({}); stop = () => app.unmount()
  return { props, d, read }
}
test('archive coalesces compound route edits, with no trailing read after a new keyword replaces a pending scope', async () => {
  const { props, read } = panel(); jest.advanceTimersByTime(300); await nextTick(); read.mockClear()
  Object.assign(props, { model: 'B', accountId: 'acct', initialSearch: 'B', linkedSearchRevision: 1 }); await nextTick()
  jest.advanceTimersByTime(100); props.initialSearch = 'C'; props.linkedSearchRevision++; await nextTick()
  jest.advanceTimersByTime(299); expect(read).not.toHaveBeenCalled(); jest.advanceTimersByTime(1)
  expect(read).toHaveBeenCalledTimes(1); expect(read.mock.calls[0]![0].get('search')).toBe('C'); expect(read.mock.calls[0]![0].get('model')).toBe('B')
  jest.advanceTimersByTime(300); expect(read).toHaveBeenCalledTimes(1)
})
test('archive preserves a manual search on unrelated scope but an explicitly added URL search wins even with an unchanged initial value', async () => {
  const { props, d, read } = panel(); jest.advanceTimersByTime(300); await nextTick(); read.mockClear()
  d.search.value = 'local'; props.model = 'B'; await nextTick(); jest.advanceTimersByTime(300); await nextTick()
  expect(read.mock.calls[0]![0].get('search')).toBe('local'); props.linkedSearchRevision++; await nextTick()
  expect(d.search.value).toBe(''); expect(read.mock.calls[1]![0].get('search')).toBe('')
})

test('only paging and retries reuse sent filters; delayed scope queries and row filters still sample the form', async () => {
  const { props, d, read } = panel(); jest.advanceTimersByTime(300); await nextTick(); read.mockClear()
  const sent = () => Object.fromEntries(read.mock.calls.at(-1)![0])
  props.model = ' B '; await nextTick()
  d.search.value = 'first'; d.level.value = 'WARNING'
  jest.advanceTimersByTime(300); await nextTick()
  expect(sent()).toEqual({ page: '1', search: 'first', level: 'WARNING', model: 'B', category: 'model', request_id: '', account_id: '' })
  d.search.value = 'draft'; d.level.value = 'ERROR'
  await d.turn(1)
  expect(sent()).toMatchObject({ page: '2', search: 'first', level: 'WARNING' })
  await d.load()
  expect(sent()).toMatchObject({ page: '2', search: 'first', level: 'WARNING' })
  expect([d.search.value, d.level.value]).toEqual(['draft', 'ERROR'])
  d.filterByFp('abc01234'); await nextTick()
  expect(sent()).toMatchObject({ page: '1', search: 'abc01234', level: 'ERROR' })
  d.level.value = 'DEBUG'; props.initialSearch = 'linked'; props.linkedSearchRevision++; await nextTick()
  expect(sent()).toMatchObject({ page: '1', search: 'linked', level: 'DEBUG' })
})
