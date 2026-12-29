import { headlessRenderer as renderer } from './headlessRenderer.ts'
import { afterEach, expect, jest, mock, spyOn, test } from 'bun:test'
import { plugin } from 'bun'
import { createPinia } from 'pinia'
import { createRenderer, createSSRApp, h, nextTick, reactive } from 'vue'
import { renderToString } from 'vue/server-renderer'
import { compileScript, parse } from 'vue/compiler-sfc'
import { createMemoryHistory, createRouter, routeLocationKey } from 'vue-router'
import * as client from '../src/api/client.ts'
import { systemApi } from '../src/api/system.ts'
import { refreshCurrentPage, refreshSuperseded } from '../src/composables/usePageRefresh.ts'
import { createLogReturn, logReturnKey, type ArchivePosition } from '../src/components/logs/logReturn.ts'
import { operationsApi } from '../src/api/operations.ts'
import { useAuthStore } from '../src/stores/auth.ts'

// Exercise the actual SFC setup; full router and rendered controls are integration concerns.
plugin({ name: 'log-route-fixture', setup(build) {
  build.onLoad({ filter: /.*/, namespace: 'log-scope' }, async ({ path }) => {
    const file = `${import.meta.dir}/../src/${path.replace('?render', '')}.vue`
    const { descriptor } = parse(await Bun.file(file).text(), { filename: file })
    return { contents: compileScript(descriptor, { id: 'log-scope', inlineTemplate: path.endsWith('?render') }).content, loader: 'ts' }
  })
  build.onResolve({ filter: /\.vue$/ }, ({ path, importer }) => {
    if (!importer.startsWith('log-scope:')) return
    if (path.endsWith('/ArchiveNotice.vue')) return { path: 'components/logs/ArchiveNotice?render', namespace: 'log-scope' }
    return { path, namespace: 'log-route-child' }
  })
  build.onLoad({ filter: /.*/, namespace: 'log-route-child' }, ({ path }) => ({
    contents: path.endsWith('/LogRow.vue')
      ? "import { h } from 'vue'; export default { props: ['entry'], render() { return h('row', { id: this.entry.request_id }) } }"
      : "export default { render() { return null } }",
    loader: 'js',
  }))
} })
const { default: View } = await import('log-scope:views/LogsView')
const { default: Archive } = await import('log-scope:components/HistoricalLogsPanel')
const { default: RenderedArchive } = await import('log-scope:components/HistoricalLogsPanel?render')

const { default: LogRow } = await import('log-scope:components/logs/LogRow?render')

test('log rows link only eligible requests, with a short live label but the full destination', async () => {
  const router = createRouter({ history: createMemoryHistory(), routes: [{ path: '/requests', component: {} }] })
  const id = '0123456789abcdef+雪'
  const render = (category: string, options = {}, request_id = id) => renderToString(createSSRApp(LogRow, {
    entry: { ts: 'now', message: 'hello', level: 'WARNING', category, request_id }, ...options,
  }).use(router))
  const href = 'href="/requests?request_id=0123456789abcdef%2B%E9%9B%AA"'
  const live = await render('model')
  expect(live).toContain(href)
  expect(live).toContain(`aria-label="查看请求 ${id}"`)
  expect(live).toContain('0123456789abcdef… ↗')
  expect(await render('model', {}, id.slice(0, 16))).toContain('0123456789abcdef ↗')
  const archive = await render('system', { variant: 'archive' })
  expect(archive).toContain(href)
  expect(archive).toContain(id + ' ↗')
  const compact = await render('model', { compact: true })
  expect(compact).toContain('hello')
  expect(compact).not.toContain(id)
  for (const row of [live, archive, compact]) expect(row).toContain('text-amber-300')
  expect(live).toContain('border-l-amber-400')
  const noLinks = [compact, await render('system'), await render('model', {}, ''), await render('model', { variant: 'archive' }, '')]
  for (const row of noLinks) expect(row).not.toContain('<a ')
})

let stop: (() => void) | undefined
const doc = Object.getOwnPropertyDescriptor(globalThis, 'document')
const view = Object.getOwnPropertyDescriptor(globalThis, 'window')
afterEach(() => {
  stop?.(); stop = undefined
  if (doc) Object.defineProperty(globalThis, 'document', doc)
  else Reflect.deleteProperty(globalThis, 'document')
  if (view) Object.defineProperty(globalThis, 'window', view)
  else Reflect.deleteProperty(globalThis, 'window')
  jest.useRealTimers(); mock.restore()
})
const initial = { category: 'system', request_id: 'req-A', model: 'model-A', account_id: 'acct-A', search: 'term-A' }
const defaults = { category: 'model', request_id: '', model: '', account_id: '', search: '' }
type ReturnSlot = ReturnType<typeof createLogReturn>
function filters(query: Record<string, unknown> = {}, protectedLogs = false, slot?: ReturnSlot) {
  jest.useFakeTimers()
  spyOn(client, 'getToken').mockReturnValue('')
  Object.defineProperty(globalThis, 'document', { configurable: true, value: Object.assign(new EventTarget(), { hidden: true }) })
  const pinia = createPinia()
  const route = reactive({ name: 'logs', query, fullPath: '/logs' }), app = renderer.createApp({ setup() {
    d = View.setup({}, { expose() {} }); return () => null
  } }).use(pinia)
  if (protectedLogs) useAuthStore(pinia).state = 'required'
  let d!: ReturnType<typeof View.setup>
  if (slot) app.provide(logReturnKey, slot)
  app.provide(routeLocationKey, route as never); app.mount({}); stop = () => app.unmount()
  const state = () => ({ category: d.category.value, request_id: d.requestFilter.value, model: d.modelFilter.value,
    account_id: d.accountFilter.value, search: d.searchInput.value })
  const leave = (id: string) => {
    Object.assign(route, { name: 'requests', query: { request_id: id } })
    stop?.()
    stop = undefined
  }
  return { d, state, leave, async navigate(q: Record<string, unknown>) { route.query = q; await nextTick() } }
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
test('CLOSED reconnect probes the current session without delaying the next stream', () => {
  const sources: Source[] = []
  class Source extends EventTarget {
    static CLOSED = 2
    readyState = Source.CLOSED
    onerror?: () => void
    close() {}
    constructor() { super(); sources.push(this) }
  }
  const previous = Object.getOwnPropertyDescriptor(globalThis, 'EventSource')
  Object.defineProperty(globalThis, 'EventSource', { configurable: true, value: Source })
  try {
    filters()
    const read = spyOn(client, 'request').mockImplementation(() => new Promise<never>(() => {}))
    Object.assign(document, { hidden: false }); document.dispatchEvent(new Event('visibilitychange'))
    expect(sources).toHaveLength(1)
    sources[0]!.onerror!()
    jest.advanceTimersByTime(4999)
    expect(read).not.toHaveBeenCalled(); expect(sources).toHaveLength(1)
    jest.advanceTimersByTime(1)
    expect(read.mock.calls).toEqual([['/auth/verify']])
    expect(sources).toHaveLength(2)
  } finally {
    if (previous) Object.defineProperty(globalThis, 'EventSource', previous)
    else Reflect.deleteProperty(globalThis, 'EventSource')
  }
})

function panel(previous?: ArchivePosition, first?: ReturnType<typeof operationsApi.logs>, takeHandoff?: () => unknown) {
  jest.useFakeTimers()
  const props = reactive({ previous, takeHandoff, category: 'model', requestId: '', model: '', accountId: '', initialSearch: '', linkedSearchRevision: 0 })
  const read = spyOn(operationsApi, 'logs').mockResolvedValue({ page: 1, total: 0, page_size: 100, items: [] })
  if (first) read.mockReturnValueOnce(first)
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
  expect(sent()).toEqual({ page: '1', with_positions: '1', search: 'first', level: 'WARNING', model: ' B ', category: 'model', request_id: '', account_id: '' })
  d.search.value = 'draft'; d.level.value = 'ERROR'
  read.mockResolvedValueOnce(archiveResult(2)).mockResolvedValueOnce(archiveResult(2))
  expect(await d.turn(1)).toBe(true)
  expect(sent()).toMatchObject({ page: '2', search: 'first', level: 'WARNING' })
  await d.load()
  expect(sent()).toMatchObject({ page: '2', search: 'first', level: 'WARNING' })
  expect([d.search.value, d.level.value]).toEqual(['draft', 'ERROR'])
  d.filterByFp('abc01234'); await nextTick()
  expect(sent()).toMatchObject({ page: '1', search: 'abc01234', level: 'ERROR' })
  d.level.value = 'DEBUG'; props.initialSearch = 'linked'; props.linkedSearchRevision++; await nextTick()
  expect(sent()).toMatchObject({ page: '1', search: 'linked', level: 'DEBUG' })
})

const archiveResult = (page: number) => ({
  page, page_size: 1, total: 3, items: [{ ts: 'fixed', ts_ms: 100, level: 'INFO', name: 'fixture', message: 'repeat', request_id: 'r' + page }],
})

async function archiveFocus() {
  const { d, read } = panel()
  await flushRefreshFeedback()
  const browser = Object.assign(new EventTarget(), { scrollY: 400 })
  const doc = { hidden: false, activeElement: {} }
  Object.defineProperty(globalThis, 'window', { configurable: true, value: browser })
  Object.defineProperty(globalThis, 'document', { configurable: true, value: doc })
  const pane = { scrollTop: 600, focus: mock(), scrollIntoView: mock(), querySelector: () => null }
  d.pane.value = pane
  let controlsFocused = false
  d.controls.value = { focus: () => { controlsFocused = true }, matches: () => controlsFocused, scrollIntoView: mock() }
  return { d, read, pane, browser, doc, blur: () => { controlsFocused = false } }
}

test('archive turns reset only a newly displayed page, never a failure or same-page refresh', async () => {
  const { d, read, pane, blur } = await archiveFocus()
  read.mockRejectedValueOnce(new Error('unavailable')).mockResolvedValue(archiveResult(2))
  await d.turnPage(1)
  expect([d.error.value, pane.scrollTop, d.displayed.value.page]).toEqual(['unavailable', 600, 1])
  expect(pane.focus).not.toHaveBeenCalled()
  await d.turnPage(1)
  expect([d.error.value, pane.scrollTop, d.displayed.value.page]).toEqual(['', 0, 2])
  expect(pane.scrollIntoView).toHaveBeenCalledTimes(1)
  expect(pane.focus).toHaveBeenCalledTimes(1)
  pane.scrollTop = 300
  await refreshCurrentPage()
  expect(pane.scrollTop).toBe(300)
  read.mockResolvedValueOnce(archiveResult(1))
  const back = d.turnPage(-1)
  blur()
  await back
  expect(pane.scrollTop).toBe(0)
  expect(pane.focus).toHaveBeenCalledTimes(1)
  expect(pane.scrollIntoView).toHaveBeenCalledTimes(1)
})

test('a failed query alert stays in place until its replacement turn finishes', async () => {
  const { d, read, pane } = await archiveFocus()
  read.mockRejectedValueOnce(new Error('offline')).mockRejectedValueOnce(new Error('turn failed'))
  expect(await d.submitDraft()).toBe(false)
  const pending = d.turnPage(1)
  expect(d.turnError.value).toBe(false)
  await pending
  expect(d.turnError.value).toBe(true)
  expect(d.controls.value.scrollIntoView).toHaveBeenCalledWith({ block: 'nearest' })
  expect(pane.scrollTop).toBe(600)
})

test.each(['untouched', 'wheel', 'blur'])('a failed turn keeps only an unclaimed archive pager in view: %s', async mode => {
  const { d, read, pane, browser, blur } = await archiveFocus()
  read.mockRejectedValueOnce(new Error('archive unavailable'))
  const pending = d.turnPage(1)
  if (mode === 'wheel') browser.dispatchEvent(new Event('wheel'))
  if (mode === 'blur') blur()
  await pending
  expect(d.controls.value.scrollIntoView.mock.calls).toEqual(mode === 'untouched' ? [[{ block: 'nearest' }]] : [])
  expect(pane.scrollIntoView).not.toHaveBeenCalled()
  expect(pane.scrollTop).toBe(600)
})

test.each(['wheel', 'touchmove', 'pointerdown', 'keydown', 'click', 'focusin', 'blur', 'hidden', 'session', 'offset', 'inner', 'round trip'])(
  'archive turn after %s: update the rows without reclaiming focus or the viewport', async reason => {
    const { d, read, browser, doc, pane } = await archiveFocus()
    read.mockResolvedValueOnce(archiveResult(2)).mockResolvedValueOnce(archiveResult(1))
    d.search.value = 'draft'
    const turn = d.turnPage(1)
    if (reason === 'session') spyOn(client, 'getTokenGeneration').mockReturnValue(client.getTokenGeneration() + 1)
    else if (reason === 'hidden') doc.hidden = true
    else if (reason === 'offset') browser.scrollY = 0 // no scroll event yet
    else if (reason === 'inner') pane.scrollTop = 390
    else if (reason === 'round trip') {
      browser.scrollY = 180
      browser.dispatchEvent(new Event('scroll'))
      browser.scrollY = 400
    } else browser.dispatchEvent(new Event(reason))
    await turn
    expect([d.displayed.value.page, pane.scrollTop, d.search.value]).toEqual([2, 0, 'draft'])
    expect(read.mock.calls.at(-1)![0].get('search')).toBe('')
    expect(pane.focus).not.toHaveBeenCalled()
    expect(pane.scrollIntoView).not.toHaveBeenCalled()
    doc.hidden = false
    const retry = d.turnPage(-1)
    browser.dispatchEvent(new Event('scroll')) // queued scroll with no new movement
    await retry
    expect(pane.focus).toHaveBeenCalledTimes(1)
    expect(pane.scrollIntoView).toHaveBeenCalledTimes(1)
  },
)

test.each(['input', 'keydown', 'wheel', 'unchanged'])('archive search still owns the same input after %s', async reason => {
  const { d, read, browser, pane } = await archiveFocus()
  read.mockResolvedValueOnce(archiveResult(1))
  d.search.value = 'query'
  const query = d.submitForm({ currentTarget: { contains: () => true } })
  if (reason !== 'unchanged') browser.dispatchEvent(new Event(reason))
  await query
  expect(d.displayedFilters.value.search).toBe('query')
  expect(pane.focus).toHaveBeenCalledTimes(reason === 'unchanged' ? 1 : 0)
  expect(pane.scrollIntoView).toHaveBeenCalledTimes(reason === 'unchanged' ? 1 : 0)
})

test('late superseded archive turn cannot cancel the new reveal', async () => {
  const { d, read, pane } = await archiveFocus()
  const old = Promise.withResolvers<ReturnType<typeof archiveResult>>()
  const current = Promise.withResolvers<ReturnType<typeof archiveResult>>()
  read.mockReturnValueOnce(old.promise).mockReturnValueOnce(current.promise)
  const stale = d.turnPage(1)
  const next = d.turnPage(1)
  old.resolve(archiveResult(2))
  await stale
  expect(pane.focus).not.toHaveBeenCalled()
  current.resolve(archiveResult(2))
  await next
  expect(pane.focus).toHaveBeenCalledTimes(1)
})

test.each(['offline', 'incomplete'])('archive draft and return position stay separate from a failed submission: %s', async mode => {
  const { d, read } = panel()
  await flushRefreshFeedback()
  read.mockResolvedValueOnce(archiveResult(2))
  if (mode === 'offline') read.mockRejectedValueOnce(new Error('offline'))
  else read.mockResolvedValueOnce({ ...archiveResult(1), items: [] })
  await d.load(2)
  d.panel.value = { offsetHeight: 800 }
  d.pane.value = { scrollTop: 121, querySelector: () => null }
  d.search.value = 'draft'
  d.level.value = 'WARNING'
  expect(await d.submitDraft()).toBe(false)
  expect(d.draft.value).toBe(true)
  expect(d.position()).toEqual({
    search: '', level: 'INFO', draftSearch: 'draft', draftLevel: 'WARNING', page: 2, top: 121, height: 800,
  })
  read.mockResolvedValueOnce(archiveResult(1))
  await refreshCurrentPage()
  expect(d.draft.value).toBe(false)
  expect(d.position()).toMatchObject({ search: 'draft', level: 'WARNING', page: 1, top: 0 })
})

test('archive return reads the displayed page once, not the separate unsubmitted input', async () => {
  const { d, read } = panel({
    search: 'applied', level: 'WARNING', draftSearch: 'edited', draftLevel: 'ERROR', page: 2, top: 250, height: 800,
  }, Promise.resolve(archiveResult(2)))
  await flushRefreshFeedback()
  expect(read).toHaveBeenCalledTimes(1)
  expect(Object.fromEntries(read.mock.calls[0]![0])).toMatchObject({ search: 'applied', level: 'WARNING', page: '2' })
  expect([d.search.value, d.level.value, d.draft.value]).toEqual(['edited', 'ERROR', true])
  expect(d.restoringHeight.value).toBeUndefined()
})

function returningArchive(page = 2) {
  const reply = Promise.withResolvers<ReturnType<typeof archiveResult>>()
  const saved = { page, top: 675, height: 820, search: 'sent', level: 'INFO', draftSearch: 'draft', draftLevel: 'ERROR' }
  const ui = panel(saved, reply.promise)
  const pane = { scrollTop: 0, querySelector: () => null }
  ui.d.panel.value = { offsetHeight: 450 }
  ui.d.pane.value = pane
  return { ...ui, saved, pane, reply }
}

test.each([1, 2])('leaving while archive page %i is restoring keeps its offset and the latest draft', async page => {
  const { read, d, pane, saved, reply } = returningArchive(page)
  d.search.value = 'edited again'
  d.level.value = 'DEBUG'
  expect(d.position()).toEqual({ ...saved, draftSearch: 'edited again', draftLevel: 'DEBUG' })
  stop?.()
  stop = undefined
  expect(read.mock.calls[0]![1]?.aborted).toBe(true)
  reply.resolve(archiveResult(page))
  await flushRefreshFeedback()
  expect(pane.scrollTop).toBe(0)
  expect(read).toHaveBeenCalledTimes(1)
})

test.each([1, 2])('refresh retries a failed archive return to page %i and consumes the offset just once', async page => {
  const { read, d, pane, reply, saved } = returningArchive(page)
  reply.reject(new Error('offline'))
  await flushRefreshFeedback()
  expect(d.error.value).toBe('offline')
  expect(d.restoringHeight.value).toBeUndefined()
  expect(d.position()).toEqual(saved)
  read.mockResolvedValue(archiveResult(page))
  expect(await refreshCurrentPage()).toBe(true)
  expect(pane.scrollTop).toBe(saved.top)
  pane.scrollTop = 212
  await refreshCurrentPage()
  expect(d.position()).toEqual({ ...saved, top: 212, height: 450 })
  expect(read.mock.calls.map(([query]) => [query.get('page'), query.get('search')]))
    .toEqual(Array(3).fill([String(page), 'sent']))
})

test('an archive return shares an in-flight read with refresh and avoids a second scroll write', async () => {
  const { d, read, reply, saved } = returningArchive()
  const write = mock()
  d.pane.value = { set scrollTop(y: number) { write(y) }, querySelector: () => null }
  const joined = refreshCurrentPage()
  reply.resolve(archiveResult(2))
  expect(await joined).toBe(true)
  expect(read).toHaveBeenCalledTimes(1)
  expect(write.mock.calls).toEqual([[saved.top]])
})

test.each(['submit', 'scope', 'linked'])('an archive %s change abandons a pending offset even on page one', async mode => {
  const { read, props, d, pane, reply } = returningArchive(1)
  read.mockResolvedValue(archiveResult(1))
  if (mode === 'submit') {
    d.search.value = 'sent'
    d.level.value = 'INFO'
    await d.submitDraft()
  } else {
    if (mode === 'scope') props.model = 'next'
    else props.initialSearch = 'next'
    await nextTick()
    jest.advanceTimersByTime(300)
    await flushRefreshFeedback()
  }
  expect(read.mock.calls[0]![1]?.aborted).toBe(true)
  expect(d.displayed.value.items).toHaveLength(1)
  expect(pane.scrollTop).toBe(0)
  pane.scrollTop = 129
  reply.resolve(archiveResult(1))
  await flushRefreshFeedback()
  expect(d.position()).toMatchObject({ top: 129, height: 450 })
  expect(read).toHaveBeenCalledTimes(2)
})

test.each(['empty', 'out of range'])('an %s archive page consumes the old offset even when rows later reappear', async mode => {
  const page = mode === 'empty' ? 1 : 2
  const { read, d, reply, pane } = returningArchive(page)
  read.mockResolvedValue(archiveResult(1))
  reply.resolve({ ...archiveResult(page), total: mode === 'empty' ? 0 : 1, items: [] })
  await flushRefreshFeedback()
  expect(d.position()).toMatchObject({ page: 1, top: 0, height: 450 })
  expect(read).toHaveBeenCalledTimes(mode === 'empty' ? 1 : 2)
  await refreshCurrentPage()
  expect(pane.scrollTop).toBe(0)
  expect(d.displayed.value.items).toHaveLength(1)
})

test('archive refresh disarms only a link whose destination actually changed during the patch', async () => {
  const { d, read } = panel()
  await flushRefreshFeedback()
  const link = { href: '/requests?request_id=r1', matches: () => true }
  const focus = mock()
  d.pane.value = { focus, querySelector: () => link }
  read.mockResolvedValueOnce(archiveResult(1)).mockResolvedValueOnce(archiveResult(2))
  await d.load()
  expect(focus).not.toHaveBeenCalled()
  const update = d.load(2)
  await Promise.resolve(); await nextTick()
  link.href = '/requests?request_id=r2'
  await update
  expect(focus).toHaveBeenCalledTimes(1)
})

test('a log return is bounded, session-owned and consumed once for the matching history entry only', () =>
  withLogHistory((entry, move) => {
    const visit = (value: NonNullable<ReturnType<ReturnSlot['take']>>) => {
      move(2, '/logs', '/requests')
      entry.take('/logs')
      move(3, '/requests')
      entry.jump()
      entry.displace(() => value)
      expect(window.history.state).toEqual({ current: '/requests', position: 3, forward: '' })
    }
    visit(archiveReturn)
    move(2, '/logs', '/requests')
    expect(entry.take('/logs')).toEqual(archiveReturn)
    expect(entry.take('/logs')).toBeUndefined()
    visit(archiveReturn)
    move(4, '/logs')
    expect(entry.take('/logs')).toBeUndefined()
    move(2, '/logs?search=other', '/requests')
    expect(entry.take('/logs?search=other')).toBeUndefined()
    visit(archiveReturn)
    move(2, '/logs')
    expect(entry.take('/logs')).toBeUndefined()
    for (const large of [
      { ...archiveReturn, draftSearch: 'Q'.repeat(8192) },
      { ...archiveReturn, viewport: { ...backToLive.anchor, ring: 'X'.repeat(8192) } },
      { ...backToLive, search: 'X'.repeat(8192) },
      { ...backToLive, archive: { ...archiveBookmark, draftSearch: 'X'.repeat(8150) } },
      { ...backToLive, anchor: { ...backToLive.anchor, ring: 'X'.repeat(8192) } },
    ]) {
      visit(large)
      move(2, '/logs', '/requests')
      expect(entry.take('/logs')).toBeNull()
      expect(entry.take('/logs')).toBeUndefined()
    }
    // Losing an optional reading position cannot disable an existing filter.
    const full = { ...reading, search: 'x'.repeat(8174) }
    visit(full)
    move(2, '/logs', '/requests')
    expect(entry.take('/logs')).toEqual({ ...full, anchor: undefined })
    visit({ ...full, search: full.search + 'x' })
    move(2, '/logs', '/requests')
    expect(entry.take('/logs')).toBeNull()
    visit(backToLive)
    move(2, '/other', '/requests')
    expect(entry.take('/logs')).toBeUndefined()
    move(2, '/logs', '/requests')
    expect(entry.take('/logs')).toEqual(backToLive)
    visit(archiveReturn)
    move(2, '/logs', '/requests')
    spyOn(client, 'getTokenGeneration').mockReturnValue(client.getTokenGeneration() + 1)
    expect(entry.take('/logs')).toBeUndefined()
  }))

async function renderArchive() {
  type Node = { tag: string; id?: string; text?: string; children: Node[]; parent?: Node }
  const create = (tag: string): Node => ({ tag, children: [] })
  function remove(node: Node) {
    const parent = node.parent
    if (parent) {
      parent.children.splice(parent.children.indexOf(node), 1)
      node.parent = undefined
    }
  }
  const renderer = createRenderer<Node, Node>({
    createElement: tag => Object.assign(new EventTarget(), create(tag), { options: [], querySelector: () => null }), createText: text => ({ ...create('#text'), text }), createComment: () => create('#comment'),
    patchProp(node, key, _, value) { if (key === 'id') node.id = value },
    setText(node, text) { node.text = text }, setElementText(node, text) { node.text = text }, remove,
    insert(node, parent, anchor) {
      remove(node)
      node.parent = parent
      parent.children.splice(anchor ? parent.children.indexOf(anchor) : parent.children.length, 0, node)
    },
    parentNode: node => node.parent ?? null,
    nextSibling: node => node.parent?.children[node.parent.children.indexOf(node) + 1] ?? null,
  })
  const root = create('root')
  const renderedRows = (node: Node): string[] =>
    node.tag === 'row' ? [node.id!] : node.children.flatMap(renderedRows)
  const content = (node: Node): string => (node.text ?? '') + node.children.map(content).join('')
  const app = renderer.createApp({
    render: () => h(RenderedArchive, { category: 'model', requestId: '', model: '', accountId: '', linkedSearchRevision: 0 }),
  })
  app.mount(root); stop = () => app.unmount()
  jest.advanceTimersByTime(300)
  await Promise.resolve(); await nextTick()
  return { rows: () => renderedRows(root), text: () => content(root) }
}

test('refresh correctly reconciles distinct archive rows with duplicate timestamp/message keys', async () => {
  jest.useFakeTimers()
  const row = (request_id: string, message = 'repeat') => ({
    ts: 'fixed', ts_ms: 100, level: 'INFO', name: 'fixture', request_id, message,
  })
  const page = (items: ReturnType<typeof row>[]) => ({ page: 1, total: items.length, page_size: 100, items })
  spyOn(operationsApi, 'logs')
    .mockResolvedValueOnce(page([row('old-1'), row('old-2'), row('old-3', 'old tail')]))
    .mockResolvedValueOnce(page([row('new-1', 'new head'), row('new-2'), row('new-3')]))

  const { rows } = await renderArchive()
  expect(rows()).toEqual(['old-1', 'old-2', 'old-3'])
  await refreshCurrentPage(); await nextTick()
  expect(rows()).toEqual(['new-1', 'new-2', 'new-3'])
})

test('archive notice follows the displayed rows through failed reads, empty pages and old servers', async () => {
  jest.useFakeTimers()
  const empty = { page: 1, total: 0, page_size: 100, items: [] }
  const read = spyOn(operationsApi, 'logs').mockResolvedValueOnce({ ...empty, source: 'memory', dropped: 0 })
    .mockRejectedValueOnce(new Error('read failed'))
    .mockResolvedValueOnce({ ...empty, source: 'archive', dropped: 2 })
    .mockResolvedValueOnce({ ...empty, source: 'archive', dropped: 0 })
    .mockResolvedValueOnce(empty)
  const { text } = await renderArchive()
  const refresh = async () => { await refreshCurrentPage(); await nextTick() }
  expect(text()).toMatch(/内存.*清空.*重启/)
  await refresh()
  expect(text()).toContain('read failed')
  expect(text()).toMatch(/内存.*清空.*重启/)
  await refresh()
  expect(text()).not.toContain('内存')
  expect(text()).toMatch(/2 条日志写入失败.*筛选/)
  await refresh()
  expect(text()).toContain('文件归档')
  expect(text()).not.toContain('写入失败')
  await refresh()
  expect(text()).not.toMatch(/重启|内存|文件归档|写入失败/)
  expect(read).toHaveBeenCalledTimes(5)
})

test('an incomplete first archive page is not a confirmed empty page', async () => {
  jest.useFakeTimers()
  const page = { page: 1, total: 1, page_size: 100, items: [] }
  spyOn(operationsApi, 'logs').mockResolvedValueOnce(page)
    .mockResolvedValueOnce({ ...page, total: 0 }).mockResolvedValueOnce(page)
  const { text } = await renderArchive()
  await flushRefreshFeedback()
  expect(text()).toContain('暂时无法读取归档')
  expect(text()).not.toMatch(/第 1|暂无历史日志|上次/)
  expect(await refreshCurrentPage()).toBe(true)
  expect(text()).toContain('暂无历史日志')
  expect(await refreshCurrentPage()).toBe(false)
  expect(text()).toContain('上次')
})

test('partial archive reads warn independently of write failures until the displayed page recovers', async () => {
  jest.useFakeTimers()
  const page = { page: 1, total: 0, page_size: 100, items: [], source: 'archive' as const, dropped: 0 }
  spyOn(operationsApi, 'logs')
    .mockResolvedValueOnce({ ...page, partial: true })
    .mockRejectedValueOnce(new Error('read failed'))
    .mockResolvedValueOnce({ ...page, partial: true, dropped: 3 })
    .mockResolvedValueOnce(page)
  const { text } = await renderArchive()
  const refresh = async () => { await refreshCurrentPage(); await nextTick() }
  expect(text()).toContain('结果可能不完整')
  expect(text()).toContain('可读的归档中没有匹配日志')
  expect(text()).not.toMatch(/内存|写入失败|轮转清理|暂无历史日志|更换关键词/)
  await refresh()
  expect(text()).toContain('read failed')
  expect(text()).toContain('结果可能不完整')
  await refresh()
  expect(text()).toContain('结果可能不完整')
  expect(text()).toContain('3 条日志写入失败')
  await refresh()
  expect(text()).toContain('轮转清理')
  expect(text()).toContain('暂无历史日志')
  expect(text()).not.toMatch(/结果可能不完整|写入失败/)
})

async function flushRefreshFeedback() {
  for (let i = 0; i < 12; i++) await Promise.resolve()
}

const eventSourceDescriptor = Object.getOwnPropertyDescriptor(globalThis, 'EventSource')
afterEach(() => {
  if (eventSourceDescriptor) Object.defineProperty(globalThis, 'EventSource', eventSourceDescriptor)
  else Reflect.deleteProperty(globalThis, 'EventSource')
})
function logWindow() {
  return Object.assign(new EventTarget(), { scrollY: 310, history: { state: { position: 1 } } })
}
function liveRows(protectedLogs = false, query: Record<string, unknown> = {}, slot?: ReturnSlot, browser = logWindow()) {
  Object.defineProperty(globalThis, 'window', { configurable: true, value: browser })
  const sources: Source[] = []
  class Source extends EventTarget {
    static CLOSED = 2
    readyState = 0
    onopen?: () => void
    onerror?: () => void
    constructor(public url: string) { super(); sources.push(this) }
    closed = false
    close() { this.closed = true }
    frame(type: string, value: unknown) {
      this.dispatchEvent(new MessageEvent(type, { data: JSON.stringify(value) }))
    }
  }
  Object.defineProperty(globalThis, 'EventSource', { value: Source, configurable: true })
  const ui = filters(query, protectedLogs, slot)
  Object.assign(document, { hidden: false })
  document.dispatchEvent(new Event('visibilitychange'))
  const source = () => sources.at(-1)!
  const ready = (ring_id = 'A', ring_seq = 0) => {
    source().frame('ready', { ring_id, ring_seq, total: ring_seq, capacity: 100 })
  }
  const row = (ring_seq: number, message: string) => {
    source().frame('log', { ts: 'fixed', ts_ms: 1000, level: 'INFO', name: 'test', message, ring_seq })
  }
  const snapshot = (ring_seq: number, messages: string[]) => source().frame('snapshot', {
    ring_seq, logs: messages.map(message => ({ ts: 'fixed', ts_ms: 1000, level: 'INFO', message })),
  })
  const shown = () => ui.d.entries.value.map((x: { message: string }) => x.message)
  return { ...ui, source, ready, row, snapshot, shown, flush: () => jest.advanceTimersByTime(100) }
}

const backToLive = {
  category: 'all', request: ' req-A ', model: ' model-A ', account: ' account-A ',
  level: 'WARNING', search: ' match ', order: 'asc' as const, live: true, autoScroll: false,
  height: 710, anchor: { ring: 'A', seq: 72, offset: 55, top: 310 },
}
const linkedRow = (ring_seq: number) => ({
  ts: 'fixed', level: 'WARNING', request_id: 'req-A', ring_seq, message: 'match',
})
function slot(saved?: ReturnType<ReturnSlot['take']>) {
  return { commit: mock(), take: () => saved, displace: mock((read: () => unknown) => read()), jump: mock() }
}

test.each(['row', 'auto-scroll', 'no link'])('save controls and height but no log contents on departure: %s', async mode => {
  const saved = slot()
  const ui = liveRows(false, {}, saved)
  const { d } = ui
  d.category.value = 'all'
  d.requestFilter.value = backToLive.request
  d.modelFilter.value = backToLive.model
  d.accountFilter.value = backToLive.account
  d.level.value = 'WARNING'
  d.order.value = 'asc'
  await nextTick(); jest.advanceTimersByTime(300)
  ui.ready('A', 72)
  ui.source().frame('snapshot', { logs: [linkedRow(71), linkedRow(72)] })
  d.liveSection.value = { offsetHeight: 710 }
  d.logContainer.value = { getBoundingClientRect: () => ({ top: 30 }) }
  const link = { getBoundingClientRect: () => ({ top: 85 }) }
  d.logRows.value = { querySelector: () => link, children: [{ contains: () => false }, { contains: () => true }] }
  // Leave inside the search debounce window. Save what is currently in the box.
  d.searchInput.value = ' match '
  d.autoScroll.value = mode === 'auto-scroll'
  expect(saved.displace).not.toHaveBeenCalled()
  ui.leave(mode === 'no link' ? '' : 'req-A')
  expect(saved.displace).toHaveBeenCalledTimes(1)
  expect(saved.displace.mock.results[0].value).toEqual({
    ...backToLive, autoScroll: mode === 'auto-scroll', anchor: mode === 'row' ? backToLive.anchor : undefined,
  })
})

test('back applies the manual scope before the first connection; a later explicit URL wins', async () => {
  const ui = liveRows(false, initial, slot(backToLive))
  const first = ui.source()
  expect(ui.state()).toEqual({ category: 'all', model: ' model-A ', request_id: ' req-A ', account_id: ' account-A ', search: ' match ' })
  expect(Object.fromEntries(new URL(first.url, 'http://local').searchParams)).toEqual({
    level: 'WARNING', category: 'all', request_id: 'req-A', account_id: 'account-A', model: 'model-A',
    limit: '500', snapshot_positions: '1', with_cursor: '1',
  })
  ui.ready()
  first.frame('snapshot', { logs: [linkedRow(71), { ...linkedRow(72), message: 'else' }, linkedRow(73)] })
  await nextTick(); jest.advanceTimersByTime(300)
  expect(ui.source()).toBe(first)
  expect(ui.d.visibleLogs.value.map((row: { ring_seq: number }) => row.ring_seq)).toEqual([71, 73])
  await ui.navigate({ ...initial, search: 'latest', account_id: 'new' })
  jest.advanceTimersByTime(300)
  expect(ui.d.search.value).toBe('latest')
  expect(first.closed).toBe(true)
  expect(new URL(ui.source().url, 'http://local').searchParams.get('account_id')).toBe('new')
})

test.each(['paused', 'oversized'])('%s live return does not request a ticket or stream until resumed', async cause => {
  const ticket = spyOn(systemApi, 'createLogStreamTicket').mockResolvedValue({ ticket: 'fresh' })
  const ui = liveRows(true, {}, slot(cause === 'paused' ? { ...backToLive, live: false, anchor: undefined } : null))
  await nextTick(); jest.advanceTimersByTime(1000)
  expect(ticket).not.toHaveBeenCalled()
  expect(ui.source()).toBeUndefined()
  expect(ui.d.live.value).toBe(false)
  expect(ui.d.searchInput.value).toBe(cause === 'paused' ? ' match ' : '')
  ui.d.live.value = true
  await flushRefreshFeedback()
  expect(ticket).toHaveBeenCalledTimes(1)
  expect(new URL(ui.source().url, 'http://local').searchParams.get('ticket')).toBe('fresh')
})

test.each(['ticket', 'snapshot', 'jump', 'fresh'])('an interrupted live return keeps the old entry’s anchor: %s', async mode => {
  const pending = Promise.withResolvers<{ ok: boolean; ticket: string }>()
  const tickets = spyOn(systemApi, 'createLogStreamTicket').mockReturnValue(pending.promise)
  const saved = slot({ ...backToLive })
  const take = spyOn(saved, 'take')
  const ui = liveRows(mode === 'ticket', {}, saved)
  const measure = mock(() => 360)
  ui.d.liveSection.value = { get offsetHeight() { return measure() } }
  ui.d.logContainer.value = {}
  if (mode !== 'ticket') ui.ready('A', 73)
  if (mode === 'fresh') {
    // A push to another log URL may reuse this component and its open stream.
    const source = ui.source()
    expect(take.mock.calls[0]![1]!(undefined)).toEqual(backToLive)
    expect(ui.d.restoring.value).toBeUndefined()
    await ui.navigate({ extra: 'other' })
    jest.advanceTimersByTime(500)
    expect(ui.source()).toBe(source)
    expect(source.closed).toBe(false)
  } else {
    ui.leave(mode === 'jump' ? '' : 'req-A')
    expect(saved.displace.mock.results[0].value).toEqual(backToLive)
    if (mode === 'ticket') {
      expect(tickets.mock.calls[0]![0]?.aborted).toBe(true)
      pending.resolve({ ok: true, ticket: 'late' })
      await flushRefreshFeedback()
      expect(ui.source()).toBeUndefined()
    } else {
      expect(ui.source().closed).toBe(true)
      ui.source().frame('snapshot', { logs: [linkedRow(72)] })
      expect(ui.shown()).toEqual([])
    }
  }
  expect(measure).not.toHaveBeenCalled()
})

test.each(['gesture', 'focused', 'pause', 'edit', 'failed', 'missing'])(
  'a later traversal cannot revive an abandoned live anchor: %s', async mode => {
    const saved = slot({ ...backToLive })
    const ui = liveRows(false, {}, saved)
    const { d } = ui
    d.liveSection.value = { offsetHeight: 360 }
    d.logContainer.value = {}
    if (mode === 'gesture') d.skipAnchor()
    if (mode === 'focused') Object.assign(document, { activeElement: {} })
    if (mode === 'pause') d.live.value = false
    if (mode === 'edit') d.searchInput.value = 'revised'
    if (mode === 'failed') ui.source().onerror!()
    if (mode === 'missing') {
      ui.ready('A', 73)
      ui.source().frame('snapshot', { logs: [linkedRow(73)] })
    }
    await nextTick()
    ui.leave('req-A')
    expect(saved.displace.mock.results[0].value).toEqual({
      ...backToLive, anchor: undefined, live: mode !== 'pause',
      height: mode === 'gesture' || mode === 'focused' ? backToLive.height : 360,
      search: mode === 'edit' ? 'revised' : backToLive.search,
    })
  },
)

test.each(['wheel', 'keydown', 'blur', 'scroll'])('input outside the view cancels even an interrupted ticket: %s', async kind => {
  const ticket = Promise.withResolvers<{ ok: boolean; ticket: string }>()
  const reads = spyOn(systemApi, 'createLogStreamTicket').mockReturnValue(ticket.promise)
  const saved = slot({ ...backToLive })
  const browser = logWindow()
  const ui = liveRows(true, {}, saved, browser)
  ui.d.logContainer.value = {}
  ui.d.liveSection.value = { offsetHeight: 360 }
  if (kind === 'scroll') browser.scrollY = 0
  browser.dispatchEvent(new Event(kind))
  browser.scrollY = 310
  expect(ui.d.restoring.value.height).toBe(710)
  ui.leave('req-A')
  expect(saved.displace.mock.results[0].value).toEqual({ ...backToLive, anchor: undefined })
  expect(reads).toHaveBeenCalledTimes(1)
  expect(reads.mock.calls[0]![0]?.aborted).toBe(true)
  ticket.resolve({ ok: true, ticket: 'late' })
  await flushRefreshFeedback()
  expect(ui.source()).toBeUndefined()
})

test.each(['same', 'new ring', 'expired', 'legacy', 'edited', 'gesture', 'other focus', 'replaced', 'closed',
  'wheel', 'keydown', 'touchmove', 'pointerdown', 'input', 'click', 'focusin', 'blur', 'moved', 'session', 'branch',
  'clamped', 'moved after resize', 'wheel after resize'])(
  'restore a live link at most once, only on the matching first snapshot: %s', async mode => {
    const browser = logWindow()
    browser.scrollY = 0
    const ui = liveRows(false, {}, slot({ ...backToLive }), browser)
    // The router applies saved scroll after mount; this is not user input.
    browser.scrollY = backToLive.anchor.top
    browser.dispatchEvent(new Event('scroll'))
    const { d } = ui
    const focus = mock()
    const pane = { scrollTop: 0, getBoundingClientRect: () => ({ top: 90 }) }
    const link = { focus, scrollIntoView: mock(), getBoundingClientRect: () => ({ top: 303 }) }
    d.logContainer.value = pane
    d.logRows.value = { children: [{ querySelector: () => link }, { querySelector: () => null }] }
    if (mode === 'edited') { d.searchInput.value = 'match'; await nextTick() }
    if (mode === 'gesture') {
      d.skipAnchor()
      expect(d.restoring.value.height).toBe(710)
    }
    if (mode === 'other focus') Object.assign(document, { activeElement: {} })
    ui.ready(mode === 'new ring' ? 'B' : 'A', 74)
    if (mode === 'clamped' || mode.endsWith('after resize')) {
      Object.assign(document, { scrollingElement: { scrollHeight: 995, clientHeight: 880 } })
      browser.scrollY = 115
      browser.dispatchEvent(new Event('scroll'))
      if (mode === 'moved after resize') browser.scrollY--
      if (mode === 'wheel after resize') browser.dispatchEvent(new Event('wheel'))
    }
    if (mode === 'branch') browser.history.state.position++
    if (mode === 'moved') browser.scrollY = 0 // scroll event not delivered yet
    if (mode === 'session') client.setToken('')
    if (['wheel', 'keydown', 'touchmove', 'pointerdown', 'input', 'click', 'focusin', 'blur'].includes(mode)) {
      browser.dispatchEvent(new Event(mode))
      expect(d.restoring.value.height).toBe(710)
    }
    const logs = mode === 'legacy' ? [{ ...linkedRow(72), ring_seq: undefined }]
      : [linkedRow(mode === 'expired' ? 73 : 72), linkedRow(74)]
    ui.source().frame('snapshot', { logs })
    if (mode === 'replaced') void d.connectStream()
    if (mode === 'closed') stop?.()
    await nextTick()
    const restore = mode === 'same' || mode === 'clamped'
    expect(pane.scrollTop).toBe(restore ? 158 : 0)
    expect(focus).toHaveBeenCalledTimes(restore ? 1 : 0)
    expect(link.scrollIntoView).toHaveBeenCalledTimes(restore ? 1 : 0)
    if (restore) expect(focus).toHaveBeenCalledWith({ preventScroll: true })
    Object.assign(document, { activeElement: undefined })
    pane.scrollTop = 19
    ui.ready('A', 74)
    ui.source().frame('snapshot', { logs: [linkedRow(72)] })
    await nextTick()
    expect(pane.scrollTop).toBe(19)
  },
)

test.each(['paused', 'switched', 'edited', 'failed', 'unmounted', 'snapshot', 'no link'])(
  'page listeners live only as long as an unclaimed link: %s', async mode => {
    const browser = logWindow()
    const added = spyOn(browser, 'addEventListener')
    const ui = liveRows(false, {}, slot({ ...backToLive, anchor: mode === 'no link' ? undefined : backToLive.anchor }), browser)
    const active = () => added.mock.calls.some(([, , opts]) => typeof opts === 'object' && opts.signal && !opts.signal.aborted)
    expect(active()).toBe(mode !== 'no link')
    if (mode === 'paused') ui.d.live.value = false
    if (mode === 'switched') ui.d.historical.value = true
    if (mode === 'edited') ui.d.searchInput.value = 'new'
    if (mode === 'failed') ui.source().onerror!()
    if (mode === 'unmounted') ui.leave('req-A')
    if (mode === 'snapshot') ui.snapshot(0, [])
    await nextTick()
    expect(active()).toBe(false)
  },
)

test('log links use each final value, not a comma join, from initial render through reconnect', async () => {
  const ui = liveRows(false, {
    category: ['model', ' SYSTEM '], model: ['old', 'new,model'], request_id: ['x', 'req+2'],
    account_id: ['a', '账户'], search: ['before', 'after'],
  })
  expect(ui.state()).toEqual({ category: 'system', request_id: 'req+2', model: 'new,model', account_id: '账户', search: 'after' })
  const params = () => new URL(ui.source().url, 'http://local').searchParams
  expect(params().getAll('model')).toEqual(['new,model'])
  expect(params().get('category')).toBe('system')
  expect(params().get('account_id')).toBe('账户')
  expect(params().get('request_id')).toBe('req+2')
  expect(params().has('search')).toBe(false)
  ui.ready(); ui.snapshot(2, ['before', 'AFTER'])
  expect(ui.d.visibleLogs.value.map((e: { message: string }) => e.message)).toEqual(['AFTER'])
  await ui.navigate({ category: ['all', '  '], model: ['new', null], request_id: ['old', ''], account_id: ['a', null], search: ['x', null] })
  expect(ui.state()).toEqual(defaults)
  jest.advanceTimersByTime(300)
  expect(params().get('category')).toBe('model')
  for (const key of ['account_id', 'model', 'request_id']) expect(params().has(key)).toBe(false)
})

test('equivalent final log values do not replace edits, reset the archive draft or reconnect', async () => {
  const ui = liveRows(false, initial)
  ui.d.requestFilter.value = 'local'
  ui.d.searchInput.value = 'draft'
  await nextTick(); jest.advanceTimersByTime(300)
  const current = ui.source(), revision = ui.d.linkedSearchRevision.value
  await ui.navigate({ ...initial, request_id: ['old', initial.request_id], search: ['before', initial.search] })
  jest.advanceTimersByTime(300)
  expect(ui.state()).toEqual({ ...initial, request_id: 'local', search: 'draft' })
  expect(ui.d.linkedSearchRevision.value).toBe(revision)
  expect(current.closed).toBe(false)
  await ui.navigate({ ...initial, search: ['x', null] })
  expect(ui.d.search.value).toBe('')
  expect(ui.d.linkedSearchRevision.value).toBe(revision + 1)
  await ui.navigate({ ...initial, search: '' })
  expect(ui.d.linkedSearchRevision.value).toBe(revision + 1)
  await ui.navigate({ ...initial, search: undefined })
  expect(ui.d.linkedSearchRevision.value).toBe(revision + 2)
})

test('linked IDs and custom categories remain exact; manually edited filters still trim padding', async () => {
  const ui = liveRows(false, { category: ' Custom ', request_id: '  ', model: ' models/m ', account_id: ' a ' })
  const params = () => Object.fromEntries(new URL(ui.source().url, 'http://local').searchParams)
  expect(params()).toMatchObject({ category: ' Custom ', request_id: '  ', model: ' models/m ', account_id: ' a ' })
  ui.d.modelFilter.value = ' B '
  await nextTick(); jest.advanceTimersByTime(300)
  expect(params()).toMatchObject({ category: ' Custom ', request_id: '  ', model: 'B', account_id: ' a ' })
  const source = ui.source()
  ui.d.modelFilter.value = 'B'
  await nextTick(); jest.advanceTimersByTime(300)
  expect(source.closed).toBe(false)
})

test('switching to archive takes the latest live keyword without a trailing debounce', async () => {
  const ui = liveRows(false, { search: 'before' })
  ui.d.searchInput.value = 'new keyword'
  await nextTick(); jest.advanceTimersByTime(50)
  expect(ui.d.search.value).toBe('before')
  ui.d.historical.value = true
  await nextTick()
  expect(ui.d.search.value).toBe('new keyword')
  await ui.navigate({ search: 'updated' })
  jest.advanceTimersByTime(400)
  expect(ui.d.search.value).toBe('updated')
})

test('live keywords match individual fields, including timestamps, stages and fingerprint metadata', () => {
  const ui = liveRows(); ui.ready()
  const entry = { ts: '2026-12-13 10:30:00', ts_ms: 100, name: 'logger', category: 'system', stage: 'transport',
    message: 'response received', level: 'INFO', model: 'models/m', request_id: 'req-X', account_id: 'acct-1',
    sig_meta: { fingerprints: ['AC12BD34'] } }
  ui.source().frame('snapshot', { logs: [entry] })
  const count = (needle: string) => { ui.d.search.value = needle; return ui.d.visibleLogs.value.length }
  expect(count('response received')).toBe(1)
  expect(count('received logger')).toBe(0)
  expect(count('req-X models')).toBe(0)
  for (const term of ['RESPONSE rec', 'Logger', 'INFO', 'system', '10:30', 'Transport', 'req-x', 'models/m', 'acct-1', 'ac12bd34']) {
    expect(count(term)).toBe(1)
  }
  ui.row(2, 'new entry'); ui.flush()
  expect(count('ac12bd34')).toBe(1)
  expect(count('new entry')).toBe(1)
})

test('a scroll gesture defers an incoming batch only until 100 ms of quiet', () => {
  const ui = liveRows(); ui.ready(); ui.snapshot(1, ['old'])
  const now = spyOn(performance, 'now').mockReturnValue(0)
  ui.row(2, 'one')
  now.mockReturnValue(80); ui.d.onLogGesture()
  now.mockReturnValue(100); ui.flush()
  ui.row(3, 'two')
  expect(ui.shown()).toEqual(['old'])
  now.mockReturnValue(180); jest.advanceTimersByTime(80)
  expect(ui.shown()).toEqual(['old', 'one', 'two'])
})

test('continuous gestures cannot starve a batch or reorder subsequent snapshots', () => {
  const ui = liveRows(); ui.ready(); ui.snapshot(1, ['old'])
  const now = spyOn(performance, 'now').mockReturnValue(0)
  ui.row(2, 'one')
  for (let ms = 100; ms <= 500; ms += 100) {
    now.mockReturnValue(ms); ui.d.onLogGesture()
    ui.flush()
    expect(ui.shown()).toEqual(ms < 500 ? ['old'] : ['old', 'one'])
  }
  ui.row(3, 'two')
  now.mockReturnValue(600); ui.d.onLogGesture(); ui.flush()
  expect(ui.shown()).toEqual(['old', 'one'])
  ui.ready('B'); ui.snapshot(1, ['new'])
  now.mockReturnValue(1100); jest.advanceTimersByTime(500)
  expect(ui.shown()).toEqual(['new'])
})

test('clearing while a scroll batch is waiting only drops rows before the cut', () => {
  const ui = liveRows(); ui.ready(); ui.snapshot(1, ['old'])
  const now = spyOn(performance, 'now').mockReturnValue(0)
  ui.row(2, 'cut'); ui.row(3, 'after')
  now.mockReturnValue(100); ui.d.onLogGesture(); ui.flush()
  ui.source().frame('clear', { ring_id: 'A', cleared_through: 2 })
  expect(ui.shown()).toEqual([])
  now.mockReturnValue(200); ui.flush()
  expect(ui.shown()).toEqual(['after'])
})

test('paused minimum level filters the retained snapshot and just-flushed rows without discarding either', async () => {
  const ui = liveRows(); ui.ready('A', 4)
  const old = ui.source()
  const logs = ['INFO', 'WARNING', 'ERROR', 'CRITICAL'].map((level, i) => ({ ts: 'fixed', level, ring_seq: i + 1, message: level }))
  old.frame('snapshot', { logs })
  ui.row(5, 'queued')
  old.frame('log', { ts: 'fixed', level: 'ERROR', ring_seq: 6, message: 'late error' })
  ui.d.live.value = false
  ui.d.level.value = 'ERROR'
  await nextTick()
  const messages = () => ui.d.visibleLogs.value.map((row: { message: string }) => row.message)
  expect(messages()).toEqual(['late error', 'CRITICAL', 'ERROR'])
  expect(ui.shown()).toHaveLength(6)
  old.frame('snapshot', { logs: [] })
  ui.d.level.value = 'WARNING'
  await nextTick(); jest.advanceTimersByTime(300)
  expect(ui.source()).toBe(old)
  expect(old.closed).toBe(true)
  expect(messages()).toEqual(['late error', 'CRITICAL', 'ERROR', 'WARNING'])
  ui.d.search.value = 'late'; expect(messages()).toEqual(['late error'])
  ui.d.search.value = ''; ui.d.level.value = 'INFO'
  expect(messages()).toEqual(ui.shown().reverse())
})

test('a stricter level applies through debounce, ready and interruption, until a new snapshot takes over', async () => {
  const ui = liveRows(); ui.ready()
  const old = ui.source()
  old.frame('snapshot', { logs: ['INFO', 'ERROR'].map(level => ({ ts: 'fixed', level, message: level })) })
  ui.d.level.value = 'ERROR'
  await nextTick()
  jest.advanceTimersByTime(299)
  expect(ui.source()).toBe(old)
  expect(ui.d.visibleLogs.value).toEqual([expect.objectContaining({ level: 'ERROR' })])
  jest.advanceTimersByTime(1)
  expect(new URL(ui.source().url, 'http://local').searchParams.get('level')).toBe('ERROR')
  ui.ready('B')
  old.frame('log', { level: 'INFO' })
  ui.source().onerror!()
  ui.flush()
  expect(ui.d.visibleLogs.value).toHaveLength(1)
  ui.ready('B')
  ui.source().frame('snapshot', { logs: [{ ts: 'fixed', level: 'CRITICAL', message: 'replacement' }] })
  expect(ui.shown()).toEqual(['replacement'])
  ui.d.level.value = 'DEBUG'
  expect(ui.d.visibleLogs.value).toEqual(ui.d.entries.value)
})

test('legacy rows preserve level aliases and the INFO fallback when filtering locally', async () => {
  const ui = liveRows()
  ui.source().frame('ready', { total: 8 })
  const levels = ['DEBUG', undefined, 'unknown', 'INFO', 'warn', ' WARNING ', 'Error', 'fatal']
  ui.source().frame('snapshot', { logs: levels.map(level => ({ ts: 'fixed', level, message: '' })) })
  ui.d.live.value = false
  await nextTick()
  for (const [minimum, count] of [['ERROR', 2], ['WARNING', 4], ['INFO', 7], ['DEBUG', 8]] as const) {
    ui.d.level.value = minimum
    expect(ui.d.visibleLogs.value.map((row: { level: string }) => row.level)).toEqual(levels.slice(-count).reverse())
  }
})

test('the fast path rechecks the level of a new batch even after an all-critical snapshot', () => {
  const ui = liveRows(); ui.ready()
  ui.source().frame('snapshot', { logs: [{ ts: 'fixed', level: 'CRITICAL', message: 'first' }] })
  ui.source().frame('log', { ts: 'fixed', level: 'DEBUG', message: 'lower' })
  ui.row(3, 'info'); ui.flush()
  expect(ui.shown()).toEqual(['first', 'lower', 'info'])
  const messages = () => ui.d.visibleLogs.value.map((row: { message: string }) => row.message)
  expect(messages()).toEqual(['info', 'first'])
  ui.d.level.value = 'ERROR'; expect(messages()).toEqual(['first'])
  ui.d.level.value = 'DEBUG'; expect(messages()).toEqual(['info', 'lower', 'first'])
})

test.each(['asc', 'desc'])('unchanged %s matches stay stable until eviction, even for identical message text', order => {
  const ui = liveRows(false, { search: 'match' }); ui.ready()
  ui.d.order.value = order
  ui.row(1, 'match'); ui.row(2, 'match'); ui.flush()
  const first = ui.d.visibleLogs.value
  for (let seq = 3; seq <= 1000; seq++) ui.row(seq, 'other')
  ui.flush()
  expect(ui.d.visibleLogs.value).toBe(first)
  ui.row(1001, 'match'); ui.flush()
  const next = ui.d.visibleLogs.value
  expect(next).not.toBe(first)
  expect(next.map((row: { ring_seq: number }) => row.ring_seq)).toEqual(order === 'asc' ? [2, 1001] : [1001, 2])
  ui.row(1002, 'other'); ui.flush()
  expect(ui.d.visibleLogs.value).toHaveLength(1)
  ui.source().frame('clear', cleared(1001))
  expect(ui.d.visibleLogs.value).toHaveLength(0)
  ui.d.search.value = ''
  expect(ui.d.visibleLogs.value).toEqual([expect.objectContaining({ ring_seq: 1002 })])
})

test('a sparse live filter inspects only appended rows, handles evictions and catches up after skipped batches', () => {
  const ui = liveRows()
  ui.ready()
  ui.d.level.value = 'ERROR'
  let olderReads = 0, newReads = 0
  const row = (id: number, isOld: boolean) => ({
    ts: 'fixed', message: String(id), ring_seq: id,
    get level() {
      if (isOld) olderReads++
      else newReads++
      return id % 100 === 1 ? 'ERROR' : 'INFO'
    },
  })
  ui.d.appendEntries(Array.from({ length: 1000 }, (_, i) => row(i + 1, true)))
  const ids = () => ui.d.visibleLogs.value.map((entry: { ring_seq: number }) => entry.ring_seq)
  expect(ids()).toEqual([901, 801, 701, 601, 501, 401, 301, 201, 101, 1])
  olderReads = 0
  ui.d.appendEntries([row(1001, false), row(1002, false)])
  expect(ids()).toEqual([1001, 901, 801, 701, 601, 501, 401, 301, 201, 101])
  expect(olderReads).toBe(0)
  expect(newReads).toBe(2)
  // Rendering can skip intermediate updates. A stale delta must not drop either batch.
  ui.d.appendEntries(Array.from({ length: 100 }, (_, i) => row(1003 + i, false)))
  ui.d.appendEntries(Array.from({ length: 100 }, (_, i) => row(1103 + i, false)))
  expect(ids()).toEqual([1201, 1101, 1001, 901, 801, 701, 601, 501, 401, 301])
  ui.d.order.value = 'asc'
  expect(ids()).toEqual([301, 401, 501, 601, 701, 801, 901, 1001, 1101, 1201])
  ui.d.level.value = 'DEBUG'
  expect(ids()).toHaveLength(1000)
})

test('the all-match fast path drops newly nonmatching rows even when a batch replaces the entire ring', () => {
  const ui = liveRows()
  ui.ready()
  ui.d.level.value = 'ERROR'
  const row = (id: number, level = 'ERROR') => ({ ts: 'fixed', message: String(id), ring_seq: id, level })
  ui.d.appendEntries(Array.from({ length: 1000 }, (_, i) => row(i + 1)))
  const ids = () => ui.d.visibleLogs.value.map((entry: { ring_seq: number }) => entry.ring_seq)
  expect(ids()).toHaveLength(1000)
  ui.d.appendEntries([row(1001), row(1002, 'INFO')])
  expect(ids()).toEqual([1001, ...Array.from({ length: 998 }, (_, i) => 1000 - i)])
  // A dense partial result falls back; the all-match criterion can be
  // reestablished after the last nonmatching row leaves the ring.
  ui.d.appendEntries(Array.from({ length: 1000 }, (_, i) => row(i + 1003)))
  expect(ids()).toHaveLength(1000)
  ui.d.appendEntries(Array.from({ length: 1200 }, (_, i) => row(i + 2003, i % 2 ? 'INFO' : 'ERROR')))
  expect(ids()).toEqual(Array.from({ length: 500 }, (_, i) => 3201 - 2 * i))
})

test('search by ordinary fields avoids serializing per-row metadata until a metadata match is needed', () => {
  const ui = liveRows()
  ui.ready()
  ui.source().frame('snapshot', { logs: [{
    ts: 'fixed', level: 'INFO', message: 'message', model: 'sample-model', sig_meta: { fingerprints: ['fp-value'] },
  }] })
  const meta = ui.d.entries.value[0].sig_meta
  const stringify = spyOn(JSON, 'stringify')
  const serialized = () => stringify.mock.calls.filter(([value]) => value === meta).length
  ui.d.search.value = 'sample-model'
  expect(ui.d.visibleLogs.value).toHaveLength(1)
  expect(serialized()).toBe(0)
  ui.d.search.value = 'fp-value'
  expect(ui.d.visibleLogs.value).toHaveLength(1)
  expect(serialized()).toBe(1)
  ui.d.search.value = 'missing'
  expect(ui.d.visibleLogs.value).toHaveLength(0)
  expect(serialized()).toBe(1)
})

test('same-position reconnect stays stable but replacement rings and cursorless snapshots redraw', () => {
  const ui = liveRows(false, { search: 'hit' })
  const snapshot = (ring_id?: string) => {
    ui.source().frame('ready', { ring_id, ring_seq: 1 })
    ui.source().frame('snapshot', { logs: [{ ts: 'fixed', ring_seq: 1, level: 'INFO', message: 'hit' }] })
    return ui.d.visibleLogs.value
  }
  const first = snapshot('A')
  expect(snapshot('A')).toBe(first)
  expect(snapshot('B')).not.toBe(first)
  expect(snapshot()).not.toBe(snapshot())
})

test('following scrolls on enable and search; following and full batches flush on time', async () => {
  const ui = liveRows(); ui.ready()
  const now = spyOn(performance, 'now').mockReturnValue(0)
  const frame = Object.getOwnPropertyDescriptor(globalThis, 'requestAnimationFrame')
  const cancel = Object.getOwnPropertyDescriptor(globalThis, 'cancelAnimationFrame')
  const follow = mock((_callback: FrameRequestCallback) => 1)
  const stopFollow = mock(() => {})
  const viewport = { scrollTop: 0, scrollHeight: 100 }
  ui.d.logContainer.value = viewport
  Object.defineProperty(globalThis, 'requestAnimationFrame', { configurable: true, value: follow })
  Object.defineProperty(globalThis, 'cancelAnimationFrame', { configurable: true, value: stopFollow })
  try {
    ui.d.order.value = 'asc'
    await nextTick()
    ui.d.autoScroll.value = true
    await nextTick()
    expect(follow).toHaveBeenCalledTimes(1)
    follow.mock.calls[0]![0](0)
    expect(viewport.scrollTop).toBe(100)
    follow.mockClear()
    ui.row(1, 'following')
    now.mockReturnValue(100); ui.d.onLogGesture(); ui.flush()
    expect(ui.shown()).toEqual(['following'])
    await nextTick()
    expect(follow).toHaveBeenCalledTimes(1)
    follow.mockClear()
    viewport.scrollHeight = 200
    ui.d.search.value = 'following'
    await nextTick()
    expect(follow).toHaveBeenCalledTimes(1)
    follow.mock.calls[0]![0](100)
    expect(viewport.scrollTop).toBe(200)
    for (let seq = 2; seq <= 4; seq++) {
      ui.row(seq, 'unrelated'); ui.flush()
      await nextTick()
    }
    expect(follow).toHaveBeenCalledTimes(1)
    ui.row(5, 'following again'); ui.flush()
    await nextTick()
    expect(follow).toHaveBeenCalledTimes(2)
    ui.d.search.value = ''
    await nextTick()
    expect(follow).toHaveBeenCalledTimes(3)
    follow.mockClear()
    stopFollow.mockClear()
    ui.d.autoScroll.value = false
    await nextTick()
    expect(stopFollow).toHaveBeenCalledTimes(1)
    for (let seq = 6; seq <= 1005; seq++) ui.row(seq, String(seq))
    now.mockReturnValue(200); ui.d.onLogGesture(); ui.flush()
    expect(ui.shown()).toHaveLength(1000)
    expect(ui.shown().at(-1)).toBe('1005')
    await nextTick()
    expect(follow).not.toHaveBeenCalled()
  } finally {
    stop?.(); stop = undefined
    if (frame) Object.defineProperty(globalThis, 'requestAnimationFrame', frame)
    else Reflect.deleteProperty(globalThis, 'requestAnimationFrame')
    if (cancel) Object.defineProperty(globalThis, 'cancelAnimationFrame', cancel)
    else Reflect.deleteProperty(globalThis, 'cancelAnimationFrame')
  }
})

test('topbar live refresh waits for the new log snapshot, not for a socket open or earlier source', async () => {
  const ui = liveRows(); ui.ready(); ui.snapshot(1, ['old'])
  const old = ui.source()
  const completed = mock(() => {})
  const refresh = refreshCurrentPage().then(result => { completed(); return result })
  expect(old.closed).toBe(true)
  expect(ui.source()).not.toBe(old)
  old.frame('snapshot', { logs: [] }); ui.source().onopen!(); ui.ready()
  // Allow the refresh aggregator and caller to settle if no snapshot is required.
  jest.advanceTimersByTime(100); await flushRefreshFeedback()
  expect(completed).not.toHaveBeenCalled()
  expect(ui.shown()).toEqual(['old'])
  ui.snapshot(2, [])
  expect(await refresh).toBe(true)
  expect(ui.shown()).toEqual([])
})

test('topbar live refresh reports connection failure and preserves native reconnect', async () => {
  const ui = liveRows(); ui.ready(); ui.snapshot(1, ['old'])
  const refresh = refreshCurrentPage()
  const source = ui.source()
  source.onerror!()
  expect(await refresh).toBe(false)
  expect(source.closed).toBe(false)
  expect(ui.shown()).toEqual(['old'])
  ui.ready('B'); ui.snapshot(1, ['after retry'])
  expect(ui.d.loadError.value).toBe('')
  expect(ui.shown()).toEqual(['after retry'])
})

test('topbar live refresh times out when there is no snapshot and leaves the stream alive', async () => {
  const ui = liveRows()
  const completed = mock(() => {})
  const refresh = refreshCurrentPage().then(result => { completed(); return result })
  jest.advanceTimersByTime(14999); await flushRefreshFeedback()
  expect(completed).not.toHaveBeenCalled()
  jest.advanceTimersByTime(1)
  expect(await refresh).toBe(false)
  expect(ui.source().closed).toBe(false)
  expect(ui.d.loadError.value).toContain('超时')
  ui.snapshot(1, ['late but usable'])
  expect(ui.d.loadError.value).toBe('')
  expect(ui.shown()).toEqual(['late but usable'])
})

test('opening the socket and receiving ready do not confirm an empty view', async () => {
  const ui = liveRows()
  ui.source().onopen!()
  ui.ready('A', 100)
  expect(ui.d.emptyOutput.value.title).toContain('接入')
  ui.source().frame('snapshot', { count: 0, logs: [] })
  expect(ui.d.emptyOutput.value.title).toContain('暂无日志')
  await ui.navigate({ model: 'other' })
  jest.advanceTimersByTime(300)
  ui.ready('A', 110)
  expect(ui.d.emptyOutput.value.title).toContain('接入')
  ui.source().frame('snapshot', { count: 1, logs: [] })
  expect(ui.d.emptyOutput.value.title).toContain('无法确认')
})

test('a broken snapshot fails refresh promptly without losing the retained rows or their gap', async () => {
  const ui = liveRows()
  ui.ready('A', 5); ui.snapshot(5, ['old'])
  ui.source().frame('gap', gap(6, 7))
  ui.row(108, 'pending')
  const refresh = refreshCurrentPage()
  ui.ready('A', 140)
  const retained = ui.d.visibleLogs.value
  ui.source().frame('snapshot', { count: 1, logs: [] })
  await flushRefreshFeedback()
  expect(await Promise.race([refresh, 'pending'])).toBe(false)
  expect(ui.d.snapshotState.value).toBe('incomplete')
  expect(ui.d.visibleLogs.value).toBe(retained)
  expect(ui.shown()).toEqual(['old', 'pending'])
  expect(ui.d.logGap.value.count).toBe(2)
  expect(ui.source().closed).toBe(false)
  ui.row(141, 'live'); ui.flush()
  jest.advanceTimersByTime(15000)
  expect(ui.shown()).toEqual(['old', 'pending', 'live'])
  expect(ui.d.loadError.value).toBe('')
  ui.source().onerror!()
  ui.ready('A', 160)
  expect(ui.d.snapshotState.value).toBe('incomplete')
  ui.source().frame('snapshot', { count: 0, logs: [], ring_seq: 160 })
  expect(ui.d.snapshotState.value).toBe('ready')
  expect(ui.d.logGap.value).toBeUndefined()
  expect(ui.shown()).toEqual([])
})

test('ignore malformed individual live log rows without losing valid rows from the same batch', () => {
  const ui = liveRows()
  ui.ready('A', 7)
  ui.snapshot(7, ['old'])
  const valid = linkedRow(8)
  for (const bad of [null, { level: 1 }, { message: 5 }, { ts: null }, { name: {} },
    { model: 7 }, { category: false }, { request_id: [] }, { ring_seq: 8.5 },
    { sig_meta: { fingerprints: 'bad' } }]) {
    ui.source().frame('log', bad === null ? bad : { ...valid, message: 'invalid', ...bad })
  }
  // Missing required fields and a non-object payload must never enter the render/search buffer.
  ui.source().frame('log', {})
  ui.source().frame('log', 42)
  ui.row(9, 'valid')
  ui.flush()
  expect(ui.shown()).toEqual(['old', 'valid'])
})

test('check a snapshot as one result before reconciling positions or searching its fields', () => {
  const ui = liveRows(false, { search: 'missing' })
  ui.ready('A', 7); ui.snapshot(7, ['old'])
  const first = linkedRow(8)
  const bad = [
    null, {}, { logs: null }, { logs: [{}] }, { logs: [], count: null }, { logs: [first], count: '1' },
    { logs: [first], count: 0 }, { logs: [first], count: 2 }, { logs: [first], ring_seq: 7 },
    { logs: [first], ring_seq: -1 }, { logs: [first, first] }, { logs: [first, linkedRow(7)] },
    ...[null, { ts: null }, { level: 1 }, { message: undefined }, { request_id: 9 }, { model: [] },
      { account_id: 3 }, { category: {} }, { name: 1 }, { stage: true }, { sig_meta: { fingerprints: 'fp' } },
      { ring_seq: 8.5 }].map(row => ({ logs: [first, row === null ? null : { ...linkedRow(9), ...row }], count: 2 })),
  ]
  for (const frame of bad) {
    ui.source().frame('snapshot', frame)
    expect(ui.shown()).toEqual(['old'])
    expect(ui.d.visibleLogs.value).toEqual([])
  }
  ui.source().dispatchEvent(new MessageEvent('snapshot', { data: '{' }))
  expect(ui.shown()).toEqual(['old'])
  expect(ui.d.snapshotState.value).toBe('incomplete')
})

test('count describes the wire rows, not the ring, displayed matches or survivors of a clear', async () => {
  const ui = liveRows(false, { search: 'missing' })
  const refresh = refreshCurrentPage()
  ui.ready('A', 80)
  ui.source().frame('clear', cleared(5))
  const meta = { fingerprints: null }
  const logs = [linkedRow(2), linkedRow(6), { ...linkedRow(40), sig_meta: meta }]
  ui.source().frame('snapshot', { logs, count: 3, ring_seq: 80 })
  expect(await refresh).toBe(true)
  expect(ui.d.visibleLogs.value).toEqual([])
  expect(ui.shown()).toEqual(['match', 'match'])
  ui.source().frame('snapshot', { logs: [linkedRow(41)], count: 0 })
  ui.row(81, 'late')
  ui.source().frame('clear', cleared(80))
  ui.flush()
  expect(ui.shown()).toEqual(['late'])
  ui.source().frame('ready', { total: 900 })
  ui.source().frame('snapshot', { logs: [{ ...linkedRow(2), ring_seq: undefined }] })
  expect(ui.shown()).toEqual(['match'])
})

test('an incomplete replacement ring cannot combine its arrivals with the previous process', () => {
  const ui = liveRows()
  ui.ready('A', 9); ui.snapshot(9, ['old'])
  ui.source().frame('gap', gap(10, 12))
  ui.row(113, 'pending')
  ui.ready('B', 1)
  ui.source().frame('snapshot', { count: 1, logs: [] })
  ui.source().frame('gap', gap(2, 3, 'B'))
  ui.row(104, 'new'); ui.flush()
  expect(ui.shown()).toEqual(['new'])
  expect(ui.d.logGap.value.count).toBe(2)
  expect(ui.d.snapshotState.value).toBe('incomplete')
})

test('pause keeps a failed snapshot visible; a new filter retires it and any late events', async () => {
  const ui = liveRows()
  ui.ready(); ui.snapshot(1, ['old'])
  const stream = ui.source()
  stream.frame('snapshot', { logs: [], count: 1 })
  ui.d.live.value = false; await nextTick()
  stream.frame('snapshot', { logs: [] })
  expect(ui.shown()).toEqual(['old'])
  expect(ui.d.snapshotState.value).toBe('incomplete')
  await ui.navigate({ model: 'other' })
  stream.frame('snapshot', { count: 2, logs: [] })
  expect(ui.d.snapshotState.value).toBe('waiting')
  expect(ui.shown()).toEqual([])
})

test('an obsolete ticket or snapshot cannot decide a newer protected refresh', async () => {
  const late = Promise.withResolvers<{ ok: boolean; ticket: string }>()
  const tickets = spyOn(systemApi, 'createLogStreamTicket')
    .mockResolvedValueOnce({ ok: true, ticket: 'first' })
    .mockReturnValueOnce(late.promise)
    .mockResolvedValueOnce({ ok: true, ticket: 'current' })
  const ui = liveRows(true)
  await flushRefreshFeedback()
  const old = ui.source()
  const earlier = refreshCurrentPage()
  const current = refreshCurrentPage()
  expect(await earlier).toBe(refreshSuperseded)
  const active = ui.source()
  late.resolve({ ok: true, ticket: 'late' })
  await flushRefreshFeedback()
  expect(ui.source()).toBe(active)
  expect(active.url).toContain('ticket=current')
  old.frame('snapshot', { count: 1, logs: [] })
  ui.ready(); active.frame('snapshot', { logs: [], count: 0 })
  expect(await current).toBe(true)
  expect(tickets).toHaveBeenCalledTimes(3)
})

test('changing scope cancels refresh feedback; paused live refresh does not start another stream', async () => {
  const ui = liveRows()
  const refresh = refreshCurrentPage()
  await ui.navigate({ model: 'new' })
  expect(await refresh).toBe(refreshSuperseded)
  ui.d.live.value = false
  await nextTick()
  const source = ui.source()
  expect(await refreshCurrentPage()).toBe(refreshSuperseded)
  jest.advanceTimersByTime(15000); await nextTick()
  expect(ui.source()).toBe(source)
  expect(ui.d.loadError.value).toBe('')
})

test('topbar live refresh reports a ticket request failure without opening a new source', async () => {
  spyOn(systemApi, 'createLogStreamTicket')
    .mockResolvedValueOnce({ ok: true, ticket: 'fixture' })
    .mockRejectedValueOnce(new Error('local failure'))
  const ui = liveRows(true)
  await flushRefreshFeedback()
  const source = ui.source()
  expect(await refreshCurrentPage()).toBe(false)
  expect(ui.source()).toBe(source)
  expect(source.closed).toBe(true)
  expect(ui.d.connState.value).toBe('retrying')
})

test('unmount cancels live refresh while a ticket request is pending', async () => {
  const ticket = Promise.withResolvers<{ ok: boolean; ticket: string }>()
  spyOn(systemApi, 'createLogStreamTicket').mockReturnValue(ticket.promise)
  const ui = liveRows(true)
  const refresh = refreshCurrentPage()
  stop?.(); stop = undefined
  expect(await refresh).toBe(refreshSuperseded)
  ticket.resolve({ ok: true, ticket: 'late-fixture' })
  jest.advanceTimersByTime(15000); await flushRefreshFeedback()
  expect(ui.source()).toBeUndefined()
  expect(ui.d.loadError.value).toBe('')
})

test('ticket failures retry once per timeout, and pausing fences a late replacement ticket', async () => {
  const replacement = Promise.withResolvers<{ ok: boolean; ticket: string }>()
  const tickets = spyOn(systemApi, 'createLogStreamTicket')
    .mockRejectedValueOnce(new Error('unavailable'))
    .mockResolvedValueOnce({ ok: true, ticket: 'fixture' })
    .mockReturnValueOnce(replacement.promise)
  const ui = liveRows(true)
  await Promise.resolve()
  expect(ui.d.connState.value).toBe('retrying')
  jest.advanceTimersByTime(4999)
  expect(tickets).toHaveBeenCalledTimes(1)
  jest.advanceTimersByTime(1)
  await Promise.resolve()
  expect(tickets).toHaveBeenCalledTimes(2)
  const active = ui.source()
  expect(new URL(active.url, 'http://local').searchParams.get('ticket')).toBe('fixture')
  active.onerror!()
  expect(active.closed).toBe(true)
  jest.advanceTimersByTime(5000)
  expect(tickets).toHaveBeenCalledTimes(3)
  ui.d.live.value = false
  await nextTick()
  replacement.resolve({ ok: true, ticket: 'late-fixture' })
  await Promise.resolve()
  expect(ui.source()).toBe(active)
  expect(ui.d.connState.value).toBe('idle')
  jest.advanceTimersByTime(5000)
  expect(tickets).toHaveBeenCalledTimes(3)
})

const cleared = (cleared_through: number, ring_id = 'A', ring_seq = cleared_through) => ({
  ok: true, removed: 1, total: 0, capacity: 100, ring_id, cleared_through, ring_seq,
})
for (const flushBeforeClear of [true, false]) {
  test(`late clear removes pre-cut logs but retains new logs (already flushed=${flushBeforeClear})`, async () => {
    const ui = liveRows(); ui.ready(); ui.snapshot(1, ['old snapshot'])
    expect(new URL(ui.source().url, 'http://local').searchParams.get('with_cursor')).toBe('1')
    const reply = Promise.withResolvers<ReturnType<typeof cleared>>()
    const remove = spyOn(systemApi, 'clearLogs').mockReturnValue(reply.promise)
    const wait = ui.d.handleClear(); ui.row(2, 'old queued'); ui.row(4, 'new')
    if (flushBeforeClear) ui.flush()
    reply.resolve(cleared(3)); await wait
    ui.row(2, 'old delivered after 200'); ui.row(5, 'new delivered after 200'); ui.flush()
    expect(ui.shown()).toEqual(['new', 'new delivered after 200']); expect(remove).toHaveBeenCalledTimes(1)
  })
}
for (const reverse of [true, false]) {
  test(`two clear replies cannot weaken the server cut (reversed=${reverse})`, async () => {
    const ui = liveRows(); ui.ready()
    const early = Promise.withResolvers<ReturnType<typeof cleared>>()
    const late = Promise.withResolvers<ReturnType<typeof cleared>>()
    spyOn(systemApi, 'clearLogs').mockReturnValueOnce(early.promise).mockReturnValueOnce(late.promise)
    const first = ui.d.handleClear(), second = ui.d.handleClear()
    ui.row(1, 'old'); ui.row(3, 'middle'); ui.row(5, 'new'); ui.flush()
    if (reverse) {
      late.resolve(cleared(4)); await second; expect(ui.shown()).toEqual(['new'])
      early.resolve(cleared(2)); await first
    } else {
      early.resolve(cleared(2)); await first; expect(ui.shown()).toEqual(['middle', 'new'])
      late.resolve(cleared(4)); await second
    }
    ui.row(3, 'late old'); ui.flush(); expect(ui.shown()).toEqual(['new'])
  })
}
test('snapshot copied before a clear cannot resurrect old rows; next ring owns its own sequence', async () => {
  const ui = liveRows(); ui.ready()
  spyOn(systemApi, 'clearLogs').mockResolvedValue(cleared(8))
  await ui.d.handleClear(); ui.snapshot(7, ['old']); expect(ui.shown()).toEqual([])
  ui.snapshot(8, []); ui.row(9, 'new on A'); ui.flush()
  expect(ui.shown()).toEqual(['new on A'])
  ui.row(10, 'pending A'); ui.ready('B', 0); ui.snapshot(1, ['new process B'])
  ui.row(2, 'new on B'); ui.flush()
  expect(ui.shown()).toEqual(['new process B', 'new on B'])
  await ui.d.handleClear()
  expect(ui.shown()).toEqual(['new process B', 'new on B'])
})
test('SSE clear keeps fresh rows and fences both queued logs and delayed older frames', () => {
  const ui = liveRows(); ui.ready()
  ui.snapshot(1, ['old snapshot'])
  ui.row(2, 'old queued'); ui.row(4, 'fresh queued')
  ui.source().frame('clear', cleared(3))
  ui.row(3, 'old late'); ui.row(5, 'fresh late'); ui.flush()
  expect(ui.shown()).toEqual(['fresh queued', 'fresh late'])
})

test('failed clear does not remove rows already displayed or pending', async () => {
  const ui = liveRows(); ui.ready(); ui.snapshot(2, ['old'])
  spyOn(systemApi, 'clearLogs').mockRejectedValue(new Error('503'))
  ui.row(3, 'queued'); await ui.d.handleClear(); ui.flush()
  expect(ui.shown()).toEqual(['old', 'queued'])
})

test('late receipt respects a new filter scope; late old source events are ignored', async () => {
  const ui = liveRows(); ui.ready(); ui.snapshot(1, ['scope A'])
  const old = ui.source()
  const reply = Promise.withResolvers<ReturnType<typeof cleared>>()
  spyOn(systemApi, 'clearLogs').mockReturnValue(reply.promise)
  const wait = ui.d.handleClear()
  await ui.navigate({ model: 'B' }); jest.advanceTimersByTime(300); await nextTick()
  ui.ready('A', 5); ui.snapshot(5, ['scope B']); ui.row(6, 'new B')
  reply.resolve(cleared(4)); await wait
  old.frame('log', { message: 'scope A', ring_seq: 10 })
  ui.flush(); expect(ui.shown()).toEqual(['scope B', 'new B'])
})
test('newer stats survive stale receipts and older elapsed heartbeats', async () => {
  const ui = liveRows(); ui.ready('A', 3)
  const reply = Promise.withResolvers<ReturnType<typeof cleared>>()
  spyOn(systemApi, 'clearLogs').mockReturnValue(reply.promise)
  const wait = ui.d.handleClear()
  ui.source().frame('ping', { ring_seq: 9, total: 4, capacity: 100 })
  reply.resolve(cleared(4)); await wait
  ui.source().frame('ping', { ring_seq: 2, total: 2, capacity: 100 })
  expect(ui.d.total.value).toBe(4)
})
test('a native reconnect without a ring cursor cannot append old queued rows after the new snapshot', () => {
  const ui = liveRows()
  ui.source().frame('ready', { total: 1, capacity: 100 })
  ui.snapshot(1, ['old snapshot'])
  ui.row(2, 'old queued')
  ui.source().frame('ready', { total: 1, capacity: 100 })
  ui.snapshot(1, ['replacement snapshot'])
  ui.row(2, 'new queued')
  ui.flush()
  expect(ui.shown()).toEqual(['replacement snapshot', 'new queued'])
})

test('cursorless backend keeps the original clear semantics', async () => {
  const ui = liveRows()
  ui.source().frame('ready', { total: 2, capacity: 100 })
  ui.snapshot(2, ['old']); ui.row(3, 'queued')
  spyOn(systemApi, 'clearLogs').mockResolvedValue({ ok: true, removed: 2, total: 0, capacity: 100 })
  await ui.d.handleClear(); ui.flush(); expect(ui.shown()).toEqual([])
})

test('submitting an archive query cancels the pending automatic read for the same scope', async () => {
  const { props, d, read } = panel()
  jest.advanceTimersByTime(300); await nextTick(); read.mockClear()
  props.model = 'B'; await nextTick()
  jest.advanceTimersByTime(100)
  d.search.value = 'submitted'
  await d.submitDraft()
  d.search.value = 'unsubmitted'
  jest.advanceTimersByTime(300); await nextTick()
  expect(read.mock.calls.map(([params]) => [params.get('model'), params.get('search')]))
    .toEqual([['B', 'submitted']])
})

test('opening the archive starts its initial read without waiting for the typing debounce', async () => {
  const { read } = panel()
  expect(read).toHaveBeenCalledTimes(1)
  jest.advanceTimersByTime(300); await nextTick()
  expect(read).toHaveBeenCalledTimes(1)
})

test('topbar refresh consumes an unsettled archive scope without a trailing read', async () => {
  const { props, d, read } = panel()
  jest.advanceTimersByTime(300); await nextTick(); read.mockClear()
  props.model = 'B'; await nextTick()
  const reply = Promise.withResolvers<Awaited<ReturnType<typeof operationsApi.logs>>>()
  read.mockReturnValue(reply.promise)
  jest.advanceTimersByTime(100)
  const refresh = refreshCurrentPage()
  d.search.value = 'unsubmitted'
  jest.advanceTimersByTime(300); await nextTick()
  reply.resolve({ page: 1, total: 0, page_size: 100, items: [] })
  const result = await refresh
  expect(read.mock.calls.map(([params, signal]) => [
    params.get('model'), params.get('search'), signal?.aborted,
  ])).toEqual([['B', '', false]])
  expect(result).toBe(true)
  expect(d.search.value).toBe('unsubmitted')
})

test('topbar refresh shares a slow archive page turn and its first-page correction', async () => {
  const { d, read } = panel()
  jest.advanceTimersByTime(300); await nextTick(); read.mockClear()
  const emptyPage = { page: 2, total: 50, page_size: 100, items: [] }
  const next = Promise.withResolvers<typeof emptyPage>()
  const correction = Promise.withResolvers<typeof emptyPage>()
  read.mockImplementation(params => params.get('page') === '2' ? next.promise : correction.promise)
  const turn = d.turn(1)
  const refresh = refreshCurrentPage()
  next.resolve(emptyPage)
  await Promise.resolve()
  const duringCorrection = refreshCurrentPage()
  correction.resolve({ ...emptyPage, page: 1, total: 0 })
  const results = await Promise.all([turn, refresh, duringCorrection])
  expect(read.mock.calls.map(([params, signal]) => [params.get('page'), signal?.aborted]))
    .toEqual([['2', false], ['1', false]])
  expect(results).toEqual([true, true, true])
  expect(d.displayed.value.page).toBe(1)
})

test('a high-volume live batch replaces rows and keeps the most recent 1000 in both sort orders', () => {
  const ui = liveRows(); ui.ready()
  ui.snapshot(1, ['old'])
  for (let i = 2; i <= 2050; i++) ui.row(i, `row ${i}`)
  ui.flush()
  const expected = Array.from({ length: 1000 }, (_, i) => `row ${i + 1051}`)
  expect(ui.shown()).toEqual(expected)
  expect(ui.d.visibleLogs.value.map((x: { message: string }) => x.message)).toEqual([...expected].reverse())
  ui.d.order.value = 'asc'
  expect(ui.d.visibleLogs.value.map((x: { message: string }) => x.message)).toEqual(expected)
})

// Opt-in benchmark: AISTUDIO_BENCH_LOGS=1 bun test tests/logRouteFilters.test.ts -t "live log benchmark".
if (Bun.env.AISTUDIO_BENCH_LOGS) {
  test('live log benchmark: flush and search a 1,000-row view', () => {
    const ui = liveRows(); ui.ready()
    ui.d.search.value = 'row'
    let cursor = 0
    function batch(count: number) {
      for (let i = 0; i < count; i++) ui.row(++cursor, `row ${cursor}`)
      ui.flush()
      return ui.d.visibleLogs.value.length
    }
    batch(1000)
    for (let i = 0; i < 30; i++) batch(100)
    const samples = Array.from({ length: 7 }, () => {
      const start = process.cpuUsage()
      for (let i = 0; i < 100; i++) batch(100)
      const cpu = process.cpuUsage(start)
      return (cpu.user + cpu.system) / 1000
    })
    expect(ui.d.visibleLogs.value).toHaveLength(1000)
    console.info('100 batches of 100 frames, process CPU ms:', samples.map(x => x.toFixed(1)).join(', '))
  })
}

// Measure only the view's actual batch append/filter operations, separately
// from JSON parsing and EventSource scheduling in the existing benchmark.
if (Bun.env.AISTUDIO_BENCH_LOGS) {
  test.each(['match', 'row', ''])('live log selection benchmark (keyword %j)', needle => {
    const ui = liveRows()
    ui.d.search.value = needle
    let cursor = 0
    function batch(count: number) {
      const rows = Array.from({ length: count }, () => {
        const ring_seq = ++cursor
        return { ts: 'fixed', level: 'INFO', name: 'logger', message: ring_seq % 100 === 0 ? 'match row' : 'ordinary row', ring_seq }
      })
      ui.d.appendEntries(rows)
      return ui.d.visibleLogs.value.length
    }
    batch(1000)
    for (let i = 0; i < 2000; i++) batch(10)
    const samples = Array.from({ length: 3 }, () => {
      const start = process.cpuUsage()
      for (let i = 0; i < 5000; i++) batch(10)
      const cpu = process.cpuUsage(start)
      return (cpu.user + cpu.system) / 1000
    })
    expect(ui.d.visibleLogs.value).toHaveLength(needle === 'match' ? 10 : 1000)
    console.info('5000 batches × 10 rows, process CPU ms:', samples.map(x => x.toFixed(1)).join(', '))
  }, 60000)
}

test('replacing or leaving a protected stream aborts its unfinished ticket request', async () => {
  const signals: AbortSignal[] = []
  const fakeFetch = spyOn(globalThis, 'fetch').mockImplementation((url, options) => {
    expect(url).toBe('/api/logs/stream-ticket')
    const signal = options?.signal
    if (!signal) throw new Error('request must be cancelable')
    signals.push(signal)
    return new Promise((_, reject) => {
      signal.addEventListener('abort', () => reject(signal.reason), { once: true })
    })
  })
  const ui = liveRows(true)
  expect(signals).toHaveLength(1)
  await ui.navigate({ model: 'another' })
  expect(signals.map(signal => signal.aborted)).toEqual([true])
  jest.advanceTimersByTime(300)
  expect(signals.map(signal => signal.aborted)).toEqual([true, false])
  ui.d.historical.value = true
  await nextTick()
  expect(signals.map(signal => signal.aborted)).toEqual([true, true])
  jest.advanceTimersByTime(30000)
  await flushRefreshFeedback()
  expect(fakeFetch).toHaveBeenCalledTimes(2)
  expect(ui.d.loadError.value).toBe('')
  expect(ui.source()).toBeUndefined()
})

test('a reconnect reuses only surviving positions in the same ring, including incremental rows', () => {
  const ui = liveRows(); ui.ready('A', 4)
  const snapshot = (ring_seq: number, ...positions: number[]) => ui.source().frame('snapshot', {
    ring_seq, logs: positions.map(seq => ({ ts: 'fixed', ts_ms: 1000, level: 'INFO', message: 'same', ring_seq: seq })),
  })
  snapshot(4, 1, 3)
  ui.row(5, 'same'); ui.flush()
  const [dropped, retained, appended] = ui.d.entries.value
  ui.ready('A', 9); snapshot(9, 3, 5, 8)
  const rows = ui.d.entries.value
  expect(rows[0]).toBe(retained)
  expect(rows[1]).toBe(appended)
  expect(rows[2]).not.toBe(dropped)
  expect(rows.map((row: { ring_seq: number }) => row.ring_seq)).toEqual([3, 5, 8])
  ui.ready('B', 9); snapshot(9, 3, 5, 8)
  for (let i = 0; i < 3; i++) expect(ui.d.entries.value[i]).not.toBe(rows[i])
  ui.source().frame('clear', cleared(9, 'A'))
  expect(ui.shown()).toHaveLength(3)
  ui.source().frame('clear', cleared(9, 'B'))
  expect(ui.shown()).toEqual([])
  snapshot(8, 3, 5, 8)
  expect(ui.shown()).toEqual([])
  expect(new URL(ui.source().url, 'http://local').searchParams.get('snapshot_positions')).toBe('1')
})

test('a legacy snapshot watermark is never used as a row identity', () => {
  const ui = liveRows(); ui.ready('A', 3)
  ui.snapshot(3, ['one', 'two'])
  ui.ready('A', 4)
  ui.source().frame('snapshot', { ring_seq: 4, logs: [{ ts: 'fixed', level: 'INFO', ring_seq: 3, message: 'three' }] })
  expect(ui.shown()).toEqual(['three'])
  ui.snapshot(5, ['four', 'five'])
  ui.source().frame('clear', cleared(5))
  expect(ui.shown()).toEqual([])
})

const gap = (from_seq: number, through_seq: number, ring_id = 'A') => ({
  ring_id, from_seq, through_seq, ring_seq: through_seq + 100, total: 100, capacity: 100,
})

test('overruns count overwritten positions before filtering, without inserting or replaying rows', () => {
  const ui = liveRows(false, { request_id: 'rare' })
  ui.ready('A', 400); ui.snapshot(400, ['snapshot'])
  ui.row(480, 'new'); ui.source().frame('ping', { ring_seq: 600, total: 100, capacity: 100 })
  expect(ui.d.logGap.value).toBeUndefined()
  ui.source().frame('gap', gap(501, 503))
  ui.source().frame('gap', gap(501, 503))
  ui.source().frame('gap', gap(610, 610))
  ui.flush()
  expect(ui.d.logGap.value.count).toBe(4)
  expect(ui.shown()).toEqual(['snapshot', 'new'])
  ui.d.search.value = 'absent'
  expect(ui.d.visibleLogs.value).toEqual([])
  expect(ui.d.logGap.value.count).toBe(4)
})

test('a late clear removes old warnings but cannot erase or recount the gap after its cut', async () => {
  const ui = liveRows(); ui.ready(); ui.snapshot(0, [])
  const reply = Promise.withResolvers<ReturnType<typeof cleared>>()
  spyOn(systemApi, 'clearLogs').mockReturnValue(reply.promise)
  const wait = ui.d.handleClear()
  ui.source().frame('gap', gap(1, 2))
  ui.source().frame('clear', cleared(103, 'A', 208))
  ui.source().frame('gap', gap(104, 108))
  reply.resolve(cleared(103)); await wait
  expect(ui.d.logGap.value.count).toBe(5)
  expect(ui.d.total.value).toBe(100)
  ui.source().frame('clear', cleared(208))
  ui.source().frame('gap', gap(104, 108))
  expect(ui.d.logGap.value).toBeUndefined()
  expect(ui.d.total.value).toBe(0)
})

test('a replacement snapshot or scope discards the gap, but pausing and opening a socket do not', async () => {
  const ui = liveRows(); ui.ready(); ui.snapshot(0, [])
  const old = ui.source()
  old.frame('gap', gap(1, 2))
  ui.d.live.value = false; await nextTick()
  expect(ui.d.logGap.value.count).toBe(2)
  ui.d.live.value = true; await nextTick()
  ui.ready('A', 900)
  expect(ui.d.logGap.value.count).toBe(2)
  ui.snapshot(900, ['latest'])
  old.frame('gap', gap(901, 910))
  expect(ui.d.logGap.value).toBeUndefined()
  ui.source().frame('gap', gap(901, 910))
  await ui.navigate({ model: 'other' })
  expect(ui.d.logGap.value).toBeUndefined()
})

test('cursorless, malformed or cross-ring notices cannot introduce or reset an overrun', () => {
  const ui = liveRows()
  ui.source().frame('ready', { total: 0 }); ui.snapshot(0, [])
  ui.source().frame('gap', gap(1, 2))
  expect(ui.d.logGap.value).toBeUndefined()
  ui.ready('B'); ui.snapshot(0, [])
  for (const data of [null, gap(1, 4), gap(2, 1, 'B'), gap(0, 1, 'B'), gap(1, 2.5, 'B')]) {
    ui.source().frame('gap', data)
  }
  expect(ui.d.logGap.value).toBeUndefined()
  ui.source().frame('gap', gap(1, 3, 'B'))
  ui.source().frame('clear', cleared(104, 'A'))
  expect(ui.d.logGap.value.count).toBe(3)
  ui.ready('C'); ui.snapshot(0, [])
  expect(ui.d.logGap.value).toBeUndefined()
})

test('a full-ring burst bounds pending rows without confusing the local view limit with an overrun', () => {
  const ui = liveRows(); ui.ready(); ui.snapshot(0, [])
  for (let i = 1; i <= 5000; i++) ui.row(i, String(i))
  expect(ui.d.pendingEntries.length).toBeLessThan(2000)
  expect(ui.shown()).toEqual([])
  ui.flush()
  expect(ui.shown()).toEqual(Array.from({ length: 1000 }, (_, i) => String(i + 4001)))
  expect(ui.d.logGap.value).toBeUndefined()

  for (let i = 5001; i <= 7001; i++) ui.row(i, String(i))
  ui.source().frame('clear', cleared(6999))
  ui.flush()
  expect(ui.shown()).toEqual(['7000', '7001'])
})

function withLogHistory(check: (slot: ReturnSlot, move: (position: number, path: string, forward?: string, traversal?: boolean) => void) => void) {
  const original = Object.getOwnPropertyDescriptor(globalThis, 'window')
  const history = { state: {} }
  Object.defineProperty(globalThis, 'window', { configurable: true, value: { history } })
  try {
    const slot = createLogReturn()
    check(slot, (position, current, forward = '', traversal = !!forward) => {
      slot.commit(position, traversal ? position : position - 1)
      history.state = { current, position, forward }
    })
  } finally {
    if (original) Object.defineProperty(globalThis, 'window', original)
    else Reflect.deleteProperty(globalThis, 'window')
  }
}

const archiveReturn = {
  page: 2, top: 121, height: 600, category: 'system', model: 'local', request: 'r1',
  account: 'account', level: 'INFO', search: 'first', draftSearch: 'second', draftLevel: 'ERROR',
}

test.each(['live', 'paused', 'archive', 'oversize'])('two Back steps via the detail preserve the first %s visit', mode =>
  withLogHistory((entry, move) => {
    const prior = mode === 'archive' ? archiveReturn
      : { ...backToLive, live: mode !== 'paused', search: mode === 'oversize' ? 'x'.repeat(8200) : 'local' }
    const first = '/logs', detail = '/requests?request_id=r1', later = '/logs?request_id=r1'
    move(1, first)
    expect(entry.take(first)).toBeUndefined()
    move(2, detail)
    expect(entry.jump()).toBe(false)
    entry.displace(() => prior)
    move(3, later)
    expect(entry.jump(later)).toBe(false)
    expect(entry.take(later)).toBeUndefined()
    move(2, detail, later)
    entry.jump()
    entry.displace(() => backToLive)
    move(1, first, detail)
    expect(entry.jump(first)).toBe(false)
    expect(entry.take(first)).toEqual(mode === 'oversize' ? null : prior)
    expect(entry.take(first)).toBeUndefined()
  }))

test.each(['identical paths', 'different paths', 'archive', 'large draft'])('direct traversal exchanges two log visits: %s', mode =>
  withLogHistory((entry, move) => {
    const first = '/logs'
    const later = mode === 'identical paths' ? first : '/logs?request_id=r1'
    const prior = mode === 'archive' ? archiveReturn : { ...backToLive, live: false }
    const second = mode === 'large draft' ? { ...archiveReturn, draftSearch: 'q'.repeat(8192) } : backToLive
    move(1, first)
    entry.take(first)
    move(2, '/requests')
    entry.jump()
    entry.displace(() => prior)
    move(3, later)
    entry.jump(later)
    expect(entry.take(later)).toBeUndefined()
    const read = mock(() => second)
    move(1, first, '/requests?request_id=r1')
    expect(entry.jump(first)).toBe(true)
    entry.displace(read)
    expect(read).toHaveBeenCalledTimes(1)
    expect(entry.take(first)).toEqual(prior)
    move(3, later, '', true)
    expect(entry.jump(later)).toBe(true)
    entry.displace(() => prior)
    expect(entry.take(later)).toEqual(mode === 'large draft' ? null : second)
  }))

test.each(['different URL', 'missing position', 'no Forward', 'new session', 'ordinary replace'])(
  'a log visit cannot force a replacement on %s', mode => withLogHistory((entry, move) => {
    const owner = spyOn(client, 'getTokenGeneration').mockReturnValue(client.getTokenGeneration())
    const first = '/logs', later = '/logs?request_id=r1'
    move(1, first)
    entry.take(first)
    move(2, '/requests')
    entry.jump()
    entry.displace(() => backToLive)
    move(3, later)
    entry.jump(later)
    entry.take(later)
    if (mode === 'new session') owner.mockReturnValue(client.getTokenGeneration() + 1)
    const path = mode === 'different URL' ? '/logs?model=A' : first
    move(mode === 'missing position' ? NaN : mode === 'ordinary replace' ? 3 : 1, path, mode === 'no Forward' ? '' : '/requests')
    expect(entry.jump(path)).toBe(false)
    const read = mock()
    entry.displace(read)
    expect(read).not.toHaveBeenCalled()
    expect(entry.take(path)).toBeUndefined()
  }))

test.each(['live', 'paused', 'archive', 'oversized'])('two nested detail visits retain independent %s settings on Back and Forward', mode =>
  withLogHistory((entry, move) => {
    const old = mode === 'archive' ? archiveReturn : { ...backToLive, live: mode === 'live',
      search: mode === 'oversized' ? 'x'.repeat(8193) : 'older' }
    const first = '/logs', second = '/logs?model=B', detail = '/requests?request_id=r1'
    const later = { ...backToLive, live: false, search: 'later' }
    move(1, first)
    entry.take(first)
    move(2, detail)
    entry.jump()
    entry.displace(() => old)
    move(3, second)
    expect(entry.take(second)).toBeUndefined()
    move(4, detail)
    entry.jump()
    entry.displace(() => later)
    move(3, second, detail)
    expect(entry.take(second)).toEqual(later)
    move(2, detail, second)
    entry.jump()
    entry.displace(() => ({ ...later, search: 'edited B' }))
    move(1, first, detail)
    expect(entry.take(first)).toEqual(mode === 'oversized' ? null : old)
    move(2, detail, second)
    entry.jump()
    entry.displace(() => ({ ...archiveReturn, draftSearch: 'edited A' }))
    move(3, second, detail)
    expect(entry.take(second)).toEqual({ ...later, search: 'edited B' })
    move(1, first, detail)
    expect(entry.jump(first)).toBe(true)
    entry.displace(() => later)
    expect(entry.take(first)).toEqual({ ...archiveReturn, draftSearch: 'edited A' })
  }))

test('take the oldest log destination before a direct jump displaces a fifth visit', () =>
  withLogHistory((entry, move) => {
    for (let i = 1; i <= 9; i += 2) {
      move(i, '/logs')
      expect(entry.take('/logs')).toBeUndefined()
      if (i === 9) break
      move(i + 1, '/requests')
      entry.jump()
      entry.displace(() => ({ ...archiveReturn, page: i }))
    }
    move(1, '/logs', '/requests')
    expect(entry.jump('/logs')).toBe(true)
    entry.displace(() => backToLive)
    expect(entry.take('/logs')).toEqual({ ...archiveReturn, page: 1 })
    move(9, '/logs', '/requests')
    expect(entry.jump('/logs')).toBe(true)
    entry.displace(() => archiveReturn)
    expect(entry.take('/logs')).toEqual(backToLive)
  }))

test.each(['evicted', 'long path'])('a missing log scope after %s returns paused, never an implicit unfiltered stream', mode =>
  withLogHistory((entry, move) => {
    const path = mode === 'long path' ? '/logs?x=' + 'x'.repeat(8193) : '/logs'
    const until = mode === 'long path' ? 1 : 9
    for (let i = 1; i <= until; i += 2) {
      move(i, path)
      entry.take(path)
      move(i + 1, '/requests')
      entry.jump()
      entry.displace(() => backToLive)
    }
    move(1, path, '/requests')
    expect(entry.take(path)).toBeNull()
    move(1, path)
    expect(entry.take(path)).toBeUndefined()
  }))

test.each(['paused', 'active', 'archive', 'oversized'])('an in-place push keeps the first %s visit for Back', mode =>
  withLogHistory((entry, move) => {
    const first = '/logs?request_id=r1'
    const prior = mode === 'archive' ? archiveReturn : { ...backToLive, live: mode === 'active',
      search: mode === 'oversized' ? 'x'.repeat(8193) : 'term A' }
    const reuse = mock((target: unknown) => target === undefined ? prior : undefined)
    move(1, first)
    entry.take(first, reuse)
    move(2, '/logs')
    expect(entry.jump('/logs')).toBe(false)
    expect(reuse.mock.calls).toEqual([[undefined]])
    move(1, first, '/logs')
    expect(entry.jump(first)).toBe(true)
    entry.displace(() => backToLive)
    expect(entry.take(first)).toEqual(mode === 'oversized' ? null : prior)

    // A new push to B's old URL and position must not consume B's controls.
    move(2, '/logs')
    expect(entry.jump('/logs')).toBe(false)
    expect(reuse).toHaveBeenCalledTimes(2)
  }))

test('a same-position replace updates the saved URL and does not create a second visit', () =>
  withLogHistory((entry, move) => {
    const reuse = mock(() => archiveReturn)
    move(1, '/logs')
    entry.take('/logs', reuse)
    move(1, '/logs?model=x', '', true)
    expect(entry.jump('/logs?model=x')).toBe(false)
    expect(reuse).not.toHaveBeenCalled()
    move(2, '/logs')
    entry.jump('/logs')
    expect(reuse).toHaveBeenCalledTimes(1)
    move(3, '/settings')
    entry.jump()
    entry.displace(() => backToLive)
    move(1, '/logs?model=x', '/logs')
    expect(entry.take('/logs?model=x')).toEqual(archiveReturn)
    expect(reuse).toHaveBeenCalledTimes(1)
  }))

test.each(['empty', 'failure', 'pending'])('an archive with %s results keeps the submitted target and the unsent form', async mode => {
  const { d, read } = panel()
  await flushRefreshFeedback()
  d.panel.value = { offsetHeight: 600 }
  d.pane.value = { scrollTop: 0, querySelector: () => null }
  const reply = Promise.withResolvers<ReturnType<typeof archiveResult>>()
  if (mode === 'failure') read.mockRejectedValueOnce(new Error('unavailable'))
  if (mode === 'pending') read.mockReturnValueOnce(reply.promise)
  d.search.value = 'applied'
  d.level.value = 'WARNING'
  const task = d.submitDraft()
  if (mode !== 'pending') await task
  d.search.value = 'edited'
  d.level.value = 'ERROR'
  expect(d.position()).toEqual({
    page: 1, height: 600, top: 0, search: 'applied', level: 'WARNING', draftSearch: 'edited', draftLevel: 'ERROR',
  })
  if (mode === 'pending') {
    reply.resolve(archiveResult(1))
    await task
  }
})

test.each(['local', 'scope', 'linked padding'])('a live revisit restores all controls before deciding whether to reconnect: %s', async mode => {
  const owner = slot()
  const take = spyOn(owner, 'take')
  const ui = liveRows(false, { request_id: 'req-A', search: 'linked' }, owner)
  const { d } = ui
  const reuse = take.mock.calls[0]![1]!
  d.logContainer.value = {}
  d.liveSection.value = { offsetHeight: 650 }
  d.searchInput.value = 'typed A'
  d.order.value = 'asc'
  await nextTick()
  const first = ui.source()
  const prior = reuse(undefined)
  expect(prior).toMatchObject({ request: 'req-A', search: 'typed A', order: 'asc', live: true })
  await ui.navigate({ request_id: ['old', 'req-A'] })
  expect(ui.state()).toEqual({ ...defaults, request_id: 'req-A' })
  d.searchInput.value = 'typed B'
  d.order.value = 'desc'
  await nextTick()
  const target = mode === 'local' ? prior : { ...prior, account: ' acct ', category: 'system', level: 'WARNING' }
  const linked = mode === 'linked padding' ? { account_id: ' acct ' } : {}
  expect(reuse(target)).toMatchObject({ search: 'typed B', order: 'desc' })
  await ui.navigate({ request_id: 'req-A', search: 'linked', ...linked })
  expect([d.order.value, d.search.value, d.searchInput.value]).toEqual(['asc', 'typed A', 'typed A'])
  jest.advanceTimersByTime(500)
  expect(d.search.value).toBe('typed A')
  expect(first.closed).toBe(mode !== 'local')
  if (mode === 'local') expect(ui.source()).toBe(first)
  else expect(Object.fromEntries(new URL(ui.source().url, 'http://local').searchParams)).toMatchObject({
    request_id: 'req-A', category: 'system', account_id: mode === 'linked padding' ? ' acct ' : 'acct', level: 'WARNING',
  })
  await ui.navigate({ search: 'next', request_id: 'next' })
  expect([d.search.value, d.requestFilter.value]).toEqual(['next', 'next'])
})

test('lost, paused, archive and focused log destinations require an isolated view', () => {
  const owner = slot()
  const take = spyOn(owner, 'take')
  const { d } = liveRows(false, {}, owner)
  d.logContainer.value = {}
  d.liveSection.value = { offsetHeight: 650 }
  const reuse = take.mock.calls[0]![1]!
  for (const target of [null, archiveReturn, backToLive, { ...backToLive, live: false, anchor: undefined }])
    expect(reuse(target)).toBeUndefined()
  const active = { ...backToLive, anchor: undefined }
  d.live.value = false
  expect(reuse(active)).toBeUndefined()
  d.live.value = true
  d.historical.value = true
  expect(reuse(active)).toBeUndefined()
})

test('live history compares the final wire ID, not an intermediate combination of link and draft', async () => {
  const owner = slot()
  const take = spyOn(owner, 'take')
  const ui = liveRows(false, { request_id: ' A ' }, owner)
  const { d } = ui
  const reuse = take.mock.calls[0]![1]!
  d.logContainer.value = {}
  d.liveSection.value = { offsetHeight: 650 }
  d.requestFilter.value = 'A'
  await nextTick(); jest.advanceTimersByTime(300)
  const first = ui.source()
  const prior = reuse(undefined)
  await ui.navigate({ request_id: 'A' })
  d.requestFilter.value = ' A '
  await nextTick(); jest.advanceTimersByTime(300)
  expect(ui.source()).toBe(first)
  const second = reuse(prior)
  await ui.navigate({ request_id: ' A ' })
  jest.advanceTimersByTime(300)
  expect([d.requestFilter.value, d.requestId.value]).toEqual(['A', 'A'])
  expect(ui.source()).toBe(first)
  reuse(second)
  await ui.navigate({ request_id: 'A' })
  jest.advanceTimersByTime(300)
  expect([d.requestFilter.value, d.requestId.value]).toEqual([' A ', 'A'])
  expect(ui.source()).toBe(first)
  expect(first.closed).toBe(false)
})

test.each([true, false])('an archive return preserves the inactive subscriber and its controls (live=%s)', async live => {
  const standby = { live, level: 'WARNING', order: 'asc' as const, autoScroll: false, search: 'live draft' }
  const owner = slot({ ...archiveReturn, standby })
  const ui = liveRows(false, {}, owner)
  const { d } = ui
  expect(ui.source()).toBeUndefined()
  expect(d.historical.value).toBe(true)
  expect([d.live.value, d.level.value, d.order.value, d.searchInput.value]).toEqual([live, 'WARNING', 'asc', 'live draft'])
  d.historical.value = false
  await nextTick()
  expect(!!ui.source()).toBe(live)
  d.historical.value = true
  await nextTick()
  d.panel.value = { position: () => archiveReturn }
  ui.leave('r1')
  expect(owner.displace.mock.results[0].value.standby).toEqual(standby)
})

test('the inactive live filter is charged to the same archive return limit', () =>
  withLogHistory((entry, move) => {
    const standby = { live: false, level: 'WARNING', order: 'asc' as const, autoScroll: true, search: 'x'.repeat(8192) }
    move(1, '/logs')
    entry.take('/logs')
    move(2, '/settings')
    entry.jump()
    entry.displace(() => ({ ...archiveReturn, standby }))
    move(1, '/logs', '/settings')
    expect(entry.take('/logs')).toBeNull()
  }))

function logPane(ui: ReturnType<typeof liveRows>) {
  const { d } = ui
  const pane = { scrollTop: 0, getBoundingClientRect: () => ({ top: 70 }) }
  d.logContainer.value = pane
  d.logRows.value = {
    get children() {
      return d.visibleLogs.value.map((_: unknown, index: number) => ({
        getBoundingClientRect() {
          const top = 70 + 64 * index - pane.scrollTop
          return { top, height: 64, bottom: top + 64 }
        },
      }))
    },
  }
  const snapshot = (start: number, ring = 'A', legacy = false) => {
    ui.ready(ring, start + 15)
    ui.source().frame('snapshot', {
      logs: Array.from({ length: 16 }, (_, i) => ({ ...linkedRow(start + i), ring_seq: legacy ? undefined : start + i })),
    })
  }
  return { pane, snapshot, async show() {
    // v-if mounts a fresh scroll pane over the retained entries.
    pane.scrollTop = 0
    d.historical.value = false
    await nextTick()
  } }
}

const reading = {
  category: 'model', request: '', account: '', model: '',
  level: 'INFO', live: true, autoScroll: false, order: 'desc' as const, search: '',
  height: 675, anchor: { ring: 'A', seq: 113, offset: -21, top: 310, viewport: true as const },
}

test.each(['reading', 'queued', 'paused', 'following', 'top', 'legacy', 'editing'])(
  'leaving without a request link saves only the visible live cursor: %s', async mode => {
    const owner = slot()
    const ui = liveRows(false, {}, owner)
    const { pane, snapshot } = logPane(ui)
    ui.d.liveSection.value = { offsetHeight: reading.height }
    snapshot(100, 'A', mode === 'legacy')
    if (mode === 'paused') ui.d.live.value = false
    await nextTick()
    if (mode === 'queued') ui.row(116, 'pending')
    if (mode === 'following') {
      ui.d.order.value = 'asc'
      ui.d.autoScroll.value = true
    }
    if (mode === 'editing') ui.d.searchInput.value = 'unapplied'
    if (mode !== 'top') pane.scrollTop = 149
    ui.leave('')
    const saved = owner.displace.mock.results[0].value
    if (mode === 'reading' || mode === 'queued') expect(saved).toEqual(reading)
    else expect(saved.anchor).toBeUndefined()
    expect(JSON.stringify(saved)).not.toMatch(/match|pending|req-A/)
    expect(ui.source().closed).toBe(true)
  },
)

test.each(['same', 'shift', 'focusin', 'wheel', 'home', 'blur', 'branch', 'session', 'error', 'broken',
  'new ring', 'evicted', 'legacy', 'clear', 'sort', 'filter', 'paused', 'interrupted'])(
  'ordinary log return uses the first matching snapshot, never moves focus: %s', async mode => {
    const browser = logWindow()
    const owner = slot({ ...reading })
    const ui = liveRows(false, {}, owner, browser)
    const { pane, snapshot } = logPane(ui)
    const menu = { focus: mock() }
    Object.assign(document, { activeElement: menu })
    const initial = ui.source()
    if (mode === 'interrupted') {
      ui.d.liveSection.value = { offsetHeight: 305 }
      ui.leave('')
      expect(owner.displace.mock.results[0].value).toEqual(reading)
      expect(initial.closed).toBe(true)
      snapshot(102)
      expect(ui.shown()).toEqual([])
      return
    }
    if (mode === 'home') browser.scrollY = 0
    if (['focusin', 'wheel', 'blur'].includes(mode)) browser.dispatchEvent(new Event(mode))
    if (mode === 'branch') browser.history.state.position++
    if (mode === 'session') client.setToken('')
    if (mode === 'error') initial.onerror!()
    if (mode === 'broken') initial.frame('snapshot', { count: 1, logs: [] })
    if (mode === 'clear') initial.frame('clear', cleared(113))
    if (mode === 'sort') ui.d.order.value = 'asc'
    if (mode === 'filter') ui.d.searchInput.value = 'match'
    if (mode === 'paused') ui.d.live.value = false
    await nextTick()
    snapshot(mode === 'same' ? 100 : mode === 'evicted' ? 200 : 102, mode === 'new ring' ? 'B' : 'A', mode === 'legacy')
    await nextTick()
    expect(pane.scrollTop).toBe(mode === 'same' ? 149 : mode === 'shift' ? 277 : 0)
    expect(document.activeElement).toBe(menu)
    expect(menu.focus).not.toHaveBeenCalled()
    expect(ui.source()).toBe(initial)
    pane.scrollTop = 18
    snapshot(103)
    await nextTick()
    expect(pane.scrollTop).toBe(18)
  },
)

test('a shorter row after reflow stays first even when scrollTop rounds down', async () => {
  const owner = slot({ ...reading, anchor: { ...reading.anchor, offset: -114 } })
  const ui = liveRows(false, {}, owner)
  const { pane, snapshot } = logPane(ui)
  let scroll = 0
  Object.defineProperty(pane, 'scrollTop', { get: () => scroll, set: top => { scroll = Math.round(top) } })
  ui.d.logRows.value = {
    children: Array.from({ length: 16 }, (_, i) => ({
      getBoundingClientRect() {
        const top = 70 + 64.125 * i - scroll
        return { top, height: 64.125, bottom: top + 64.125 }
      },
    })),
  }
  ui.d.liveSection.value = { offsetHeight: reading.height }
  snapshot(100)
  await nextTick()
  expect(scroll).toBe(129)
  ui.leave('')
  expect(owner.displace.mock.results[0].value.anchor).toEqual({ ...reading.anchor, offset: -0.75 })
})

test.each(['same scope', 'reverse', 'top', 'focused', 'new scope', 'moved', 'input', 'old stream'])(
  'direct live traversal exchanges reading positions without an extra subscription: %s', async mode => {
    const owner = slot()
    const take = spyOn(owner, 'take')
    const ui = liveRows(false, {}, owner)
    const { pane, snapshot } = logPane(ui)
    ui.d.liveSection.value = { offsetHeight: reading.height }
    snapshot(102)
    await nextTick()
    pane.scrollTop = 96
    const prior = ui.source()
    const same = ['same scope', 'reverse', 'top', 'focused'].includes(mode)
    if (mode === 'focused') {
      Object.assign(document, { activeElement: {} })
      Object.assign(pane, { contains: () => true })
    }
    const reuse = take.mock.calls[0]![1]!
    const dest = { ...reading, order: mode === 'reverse' ? 'asc' as const : reading.order,
      model: same ? '' : 'B', anchor: mode === 'top' ? undefined : reading.anchor }
    const outgoing = reuse(dest)
    expect(outgoing?.anchor).toEqual({ ...reading.anchor, seq: 116, offset: -32 })
    await ui.navigate({ search: 'replaced' })
    jest.advanceTimersByTime(300)
    if (same) {
      expect(ui.source()).toBe(prior)
      if (mode === 'focused') {
        expect(pane.scrollTop).toBe(96)
        return
      }
      expect(pane.scrollTop).toBe(mode === 'top' ? 0 : mode === 'reverse' ? 725 : 277)
      expect(reuse(outgoing)).toEqual(dest)
      await ui.navigate({})
      expect(pane.scrollTop).toBe(96)
      expect(ui.source()).toBe(prior)
    } else {
      expect(ui.source()).not.toBe(prior)
      expect(prior.closed).toBe(true)
      expect(new URL(ui.source().url, 'http://local').searchParams.get('model')).toBe('B')
      pane.scrollTop = mode === 'moved' ? 27 : 96
      if (mode === 'input') window.dispatchEvent(new Event('keydown'))
      if (mode === 'old stream') prior.frame('snapshot', { logs: [linkedRow(113)] })
      snapshot(104)
      await nextTick()
      expect(pane.scrollTop).toBe(mode === 'moved' ? 27 : mode === 'input' ? 96 : 405)
    }
  },
)

test.each(['paused', 'same', 'appended', 'queued', 'replaced', 'evicted', 'legacy', 'scroll', 'gesture', 'pause', 'reconnect'])(
  'switching log tabs keeps the visible row without owning later scroll: %s', async mode => {
    const ui = liveRows()
    const { pane, snapshot, show } = logPane(ui)
    const first = ui.source()
    snapshot(100)
    if (mode === 'paused') ui.d.live.value = false
    await nextTick()
    pane.scrollTop = 149
    if (mode === 'queued') ui.row(116, 'pending')
    ui.d.historical.value = true
    await nextTick()
    expect(first.closed).toBe(true)
    await show()
    expect(ui.source() === first).toBe(mode === 'paused')
    const immediate = mode === 'queued' ? 213 : 149
    expect(pane.scrollTop).toBe(immediate)
    if (mode === 'paused') return
    if (mode === 'scroll') pane.scrollTop = 76
    if (mode === 'gesture') ui.d.skipAnchor()
    if (mode === 'pause') { ui.d.live.value = false; await nextTick() }
    if (mode === 'reconnect') await ui.d.connectStream()
    const fresh = ['replaced', 'evicted', 'legacy'].includes(mode)
    snapshot(mode === 'evicted' ? 200 : mode === 'same' ? 100 : 102, mode === 'replaced' ? 'B' : 'A', mode === 'legacy')
    await nextTick()
    const untouched = ['same', 'gesture', 'pause', 'reconnect'].includes(mode)
    expect(pane.scrollTop).toBe(fresh ? 0 : mode === 'scroll' ? 76 : untouched ? immediate : 277)
    // A later snapshot is not another navigation.
    pane.scrollTop = 37
    snapshot(103)
    await nextTick()
    expect(pane.scrollTop).toBe(37)
  },
)

test.each(['active', 'paused', 'scope', 'search', 'new visit'])(
  'an archive departure saves only a matching, resumable live cursor: %s', async mode => {
    const owner = slot()
    const take = spyOn(owner, 'take')
    const ui = liveRows(false, {}, owner)
    const { pane, snapshot } = logPane(ui)
    snapshot(100)
    if (mode === 'paused') ui.d.live.value = false
    await nextTick()
    pane.scrollTop = 149
    if (mode === 'search') ui.d.searchInput.value = 'different'
    ui.d.historical.value = true
    await nextTick()
    ui.d.panel.value = { position: () => archiveReturn }
    if (mode === 'scope') { ui.d.modelFilter.value = 'other'; await nextTick() }
    const target = { ring: 'A', seq: 113, offset: -21 }
    if (mode === 'new visit') expect(take.mock.calls[0]![1]!(undefined)).toMatchObject({ viewport: target })
    ui.leave('r1')
    const saved = owner.displace.mock.results[0].value
    expect(saved.viewport).toEqual(mode === 'active' ? target : undefined)
    expect(JSON.stringify(saved)).not.toContain('match')
  },
)

test.each(['return', 'key', 'missing'])('the live tab after Back waits for its first snapshot: %s', async mode => {
  const standby = { live: true, level: 'INFO', search: '', order: 'desc' as const, autoScroll: false }
  const viewport = { ring: 'A', seq: 113, offset: -21 }
  const ui = liveRows(false, {}, slot({ ...archiveReturn, standby, viewport }))
  const { pane, snapshot, show } = logPane(ui)
  const list = ui.d.logRows.value
  ui.d.logRows.value = undefined
  expect(ui.source()).toBeUndefined()
  await show()
  if (mode === 'key') ui.d.skipAnchor()
  ui.d.logRows.value = list
  snapshot(102, mode === 'missing' ? 'B' : 'A')
  await nextTick()
  expect(pane.scrollTop).toBe(mode === 'return' ? 277 : 0)
})

const archiveBookmark: ArchivePosition = {
  page: 2, top: 675, height: 840, search: 'applied', level: 'WARNING', draftSearch: 'typing', draftLevel: 'ERROR',
}

test.each(['paused', 'live', 'edit live', 'reconnect', 'same scope'])(
  'the live tab retains the separate archive query, draft and position: %s', async mode => {
    const ui = liveRows()
    const { d } = ui
    d.live.value = mode !== 'paused'
    d.modelFilter.value = 'fixture'
    d.historical.value = true
    await nextTick()
    const position = mock(() => archiveBookmark)
    d.panel.value = { position }
    d.historical.value = false
    await nextTick()
    expect(position).toHaveBeenCalledTimes(1)
    d.panel.value = undefined
    if (mode === 'edit live') { d.searchInput.value = 'live only'; d.level.value = 'DEBUG' }
    if (mode === 'same scope') d.modelFilter.value = ' fixture '
    if (mode === 'reconnect') await d.connectStream()
    await nextTick()
    d.historical.value = true
    await nextTick()
    jest.advanceTimersByTime(400)
    expect(d.previous.value).toEqual(archiveBookmark)
    expect(d.search.value).toBe(mode === 'edit live' ? 'live only' : '')
  },
)

test.each(['requestFilter', 'modelFilter', 'accountFilter', 'category', 'linked search'])(
  'editing %s in live resets only the affected archive controls', async field => {
    const ui = liveRows(false, {}, slot({ ...backToLive, archive: archiveBookmark }))
    const { d } = ui
    expect(d.historical.value).toBe(false)
    if (field === 'linked search') await ui.navigate({ search: 'linked' })
    else d[field].value = 'changed'
    await nextTick()
    d.historical.value = true
    await nextTick()
    const expected = { ...archiveBookmark, page: 1, top: 0, height: 0 }
    if (field === 'linked search') expected.search = expected.draftSearch = 'linked'
    expect(d.previous.value).toEqual(expected)
  },
)

test.each(['paused', 'waiting', 'ready'])('a %s live history return carries the hidden archive without reading it', async mode => {
  const saved = slot({ ...backToLive, live: mode !== 'paused', archive: archiveBookmark })
  const read = spyOn(operationsApi, 'logs')
  const ui = liveRows(false, {}, saved)
  const { d } = ui
  d.logContainer.value = {}
  d.liveSection.value = { offsetHeight: 720 }
  if (mode === 'ready') { ui.ready(); ui.snapshot(3, ['row text']); await nextTick() }
  ui.leave('other')
  const result = saved.displace.mock.results[0].value
  expect(result.archive).toEqual(archiveBookmark)
  expect(result.live).toBe(mode !== 'paused')
  expect(JSON.stringify(result)).not.toContain('row text')
  expect(read).not.toHaveBeenCalled()
})

test('in-place live traversal restores only its own hidden archive; a fresh entry inherits none', async () => {
  const owner = slot()
  const take = spyOn(owner, 'take')
  const ui = liveRows(false, {}, owner)
  const { d } = ui
  d.logContainer.value = {}
  d.liveSection.value = { offsetHeight: 720 }
  const reuse = take.mock.calls[0]![1]!
  const target = { ...backToLive, anchor: undefined, archive: archiveBookmark }
  const next = { ...target, model: 'next', archive: { ...archiveBookmark, top: 325, draftSearch: 'new' } }
  expect(reuse(target)?.archive).toBeUndefined()
  await ui.navigate({ model: 'first' })
  expect(reuse(next)?.archive).toEqual(archiveBookmark)
  await ui.navigate({ model: 'second' })
  expect(reuse(target)?.archive).toEqual(next.archive)
  await ui.navigate({ model: 'first' })
  expect(reuse(undefined)?.archive).toEqual(archiveBookmark)
  await ui.navigate({ model: 'first', extra: 'branch' })
  d.historical.value = true
  await nextTick()
  expect(d.previous.value).toBeUndefined()
})

test('a lost visit starts paused and requires an explicit query in the archive too', async () => {
  const owner = slot(null)
  const ui = filters({ search: 'linked' }, false, owner)
  const { d } = ui
  expect(d.live.value).toBe(false)
  d.logContainer.value = {}
  d.liveSection.value = { offsetHeight: 710 }
  d.modelFilter.value = 'changed'
  await nextTick()
  ui.leave('')
  expect(owner.displace.mock.results[0].value.archive).toMatchObject({ needsQuery: true, draftSearch: 'linked' })
})

test.each(['refresh', 'scope', 'linked'])('an unconfirmed archive blocks automatic %s until explicit submission', async mode => {
  const { d, props, read } = panel({ ...archiveBookmark, needsQuery: true })
  if (mode === 'scope') props.model = 'other'
  if (mode === 'linked') props.initialSearch = 'linked'
  await nextTick()
  jest.advanceTimersByTime(400)
  expect(await refreshCurrentPage()).toBe(refreshSuperseded)
  expect(read).not.toHaveBeenCalled()
  d.search.value = 'reviewed'
  expect(d.position()).toMatchObject({ needsQuery: true, draftSearch: 'reviewed', draftLevel: 'ERROR' })
  await d.submitDraft()
  expect(read).toHaveBeenCalledTimes(1)
  expect(Object.fromEntries(read.mock.calls[0]![0])).toMatchObject({
    page: '1', search: 'reviewed', level: 'ERROR', model: mode === 'scope' ? 'other' : '',
  })
  await refreshCurrentPage()
  expect(read).toHaveBeenCalledTimes(2)
})

const archived = (message: string) => ({
  ts: 'same', ts_ms: 42, name: 'model', level: 'INFO', message, request_id: 'req-A',
  sig_meta: { protocol: 'example', direction: 'outbound', client_model_turns: 1 },
})
function archivedPage() {
  return { page: 2, page_size: 3, total: 6, source: 'archive', items: ['first', 'private note', 'third'].map(archived) }
}

async function archiveVisit(before = archivedPage()) {
  // Use the same SHA-256 synchronously under the suite's fake timers.
  spyOn(crypto.subtle, 'digest').mockImplementation(async (_, input) =>
    new Bun.CryptoHasher('sha256').update(input).digest().buffer)
  const browser = Object.assign(new EventTarget(), { scrollY: 405, history: { state: { position: 1 } } })
  const body = {}
  const link = Object.freeze({
    getBoundingClientRect: () => ({ left: 120, top: 270, width: 100, height: 20 }),
    closest: () => link, contains: (v: unknown) => v === link, focus: mock(),
  })
  const doc = { body, activeElement: body, hidden: false,
    elementFromPoint: (x: number, y: number) => x === 170 && y === 280 ? link : null }
  Object.defineProperty(globalThis, 'window', { configurable: true, value: browser })
  Object.defineProperty(globalThis, 'document', { configurable: true, value: doc })
  const pane = { scrollTop: 520, querySelector: () => null, contains: () => true, focus: mock() }
  const rows = Object.freeze({
    querySelector: () => link, contains: () => true, parentElement: pane,
    children: before.items.map((_, i) => ({ contains: () => i === 1 })),
  })
  const source = panel(archiveBookmark, Promise.resolve(before))
  await flushRefreshFeedback()
  source.d.panel.value = { offsetHeight: 800 }
  source.d.pane.value = pane
  if (source.d.rows) source.d.rows.value = rows
  expect(source.d.position().focus).toBeUndefined()
  expect(source.d.position('req-B').focus).toBeUndefined()
  const saved = source.d.position('req-A')
  expect(JSON.stringify(saved)).not.toContain('private note')
  expect(JSON.stringify(saved)).not.toContain('req-A')
  source.read.mockRestore()
  stop?.()
  stop = undefined
  pane.scrollTop = 0
  const reply = Promise.withResolvers<ReturnType<typeof archivedPage>>()
  const { d, read } = panel(saved, reply.promise)
  d.pane.value = pane
  if (d.rows) d.rows.value = rows
  const finish = async (after = archivedPage()) => {
    reply.resolve(after)
    await flushRefreshFeedback()
    await flushRefreshFeedback()
    expect(read).toHaveBeenCalledTimes(1)
    expect(pane.scrollTop).toBe(520)
  }
  return { d, pane, link, saved, browser, doc, finish, reply, read }
}

test.each(['same', 'other row', 'source duplicate', 'target duplicate', 'metadata', 'request', 'message', 'partial', 'source', 'oversize'])(
  'archive link return verifies both pages and never guesses from request ID or order: %s', async mode => {
    const before = archivedPage(), after = archivedPage()
    if (mode === 'source duplicate') before.items[0] = { ...before.items[1]! }
    if (mode === 'target duplicate') after.items[2] = { ...after.items[1]! }
    if (mode === 'metadata') after.items[1]!.sig_meta.client_model_turns++
    if (mode === 'request') after.items[1]!.request_id = 'req-B'
    if (mode === 'message') after.items[1]!.message = 'other'
    if (mode === 'other row') after.items[2]!.message = 'other'
    if (mode === 'partial') Object.assign(after, { partial: true })
    if (mode === 'source') after.source = 'memory'
    if (mode === 'oversize') before.items[1]!.message = after.items[1]!.message = 'A'.repeat(16385)
    const { finish, pane, link, saved } = await archiveVisit(before)
    await finish(after)
    expect(saved.focus).toBeDefined()
    const exact = mode === 'same' || mode === 'other row'
    expect(exact ? link.focus : pane.focus).toHaveBeenCalledWith({ preventScroll: true })
    expect(exact ? pane.focus : link.focus).not.toHaveBeenCalled()
  },
)

test.each(['gesture', 'round trip', 'focus', 'branch', 'session', 'hidden', 'covered'])(
  'archive response cannot reclaim keyboard focus after %s', async reason => {
    const { finish, browser, doc, pane, link } = await archiveVisit()
    if (reason === 'gesture') browser.dispatchEvent(new Event('keydown'))
    if (reason === 'round trip') {
      browser.scrollY = 0
      browser.dispatchEvent(new Event('scroll'))
      browser.scrollY = 405
    }
    if (reason === 'focus') doc.activeElement = {}
    if (reason === 'branch') browser.history.state.position++
    if (reason === 'session') spyOn(client, 'getTokenGeneration').mockReturnValue(client.getTokenGeneration() + 1)
    if (reason === 'hidden') doc.hidden = true
    if (reason === 'covered') doc.elementFromPoint = () => null
    await finish()
    expect(link.focus).not.toHaveBeenCalled()
    expect(pane.focus).not.toHaveBeenCalled()
  },
)

test('a retry may restore the archive offset but not an old request link', async () => {
  const { read, reply, pane, link } = await archiveVisit()
  reply.reject(new Error('offline'))
  await flushRefreshFeedback()
  read.mockResolvedValue(archivedPage())
  await refreshCurrentPage()
  await flushRefreshFeedback()
  expect(pane.scrollTop).toBe(520)
  expect(link.focus).not.toHaveBeenCalled()
  expect(pane.focus).not.toHaveBeenCalled()
})

test.each(['untouched', 'key', 'other view'])('leaving the archive placeholder: %s', async mode => {
  const { browser, saved, d } = await archiveVisit()
  d.panel.value = { offsetHeight: 420 }
  if (mode === 'key') browser.dispatchEvent(new Event('keydown'))
  const next = d.position(mode === 'other view' ? '' : 'req-A')
  expect(next.top).toBe(520)
  if (mode === 'untouched') expect(next.focus).toBeDefined()
  expect(next.focus).toEqual(mode === 'untouched' ? saved.focus : undefined)
})

test('the archive panel only gets the destination request on a committed departure', () => {
  const owner = slot()
  const ui = liveRows(false, {}, owner)
  const position = mock(() => archiveReturn)
  ui.d.historical.value = true
  ui.d.panel.value = { position }
  ui.d.readLogPosition()
  expect(position).toHaveBeenLastCalledWith('')
  ui.leave('req-A')
  expect(position).toHaveBeenLastCalledWith('req-A')
})

const bookmark = { ...archiveBookmark, draftSearch: archiveBookmark.search, draftLevel: archiveBookmark.level }
const applied = { ...defaults, search: bookmark.search, level: bookmark.level }
const previewPage = () => ({ ...archiveResult(2), source: 'archive' as const })

test('only a small settled file page can pass to the live tab; never a draft, partial page or response envelope', async () => {
  const page = previewPage()
  const { d, read } = panel(bookmark, Promise.resolve({ ...page, alias: ['ignored'], positions: ['x'.repeat(22)] }))
  await flushRefreshFeedback()
  expect(d.preview()).toMatchObject({ page, filters: applied })
  expect(d.preview().page).not.toHaveProperty('alias')
  expect(d.preview().page).not.toHaveProperty('positions')
  d.search.value = 'unsent'; expect(d.preview()).toBeUndefined()
  d.search.value = bookmark.search
  for (const change of [
    { partial: true }, { dropped: 1 }, { source: 'memory' }, { source: undefined },
    { items: [{ ...page.items[0], extra: 'ignored' }] }, { items: [{ ...page.items[0], message: 'a'.repeat(32768) }] },
    { items: [{ ...page.items[0], sig_meta: { fingerprints: ['fp'] } }] },
    { page_size: 101, total: 202, items: Array(101).fill(page.items[0]) },
  ]) {
    read.mockResolvedValueOnce({ ...page, ...change })
    expect(await d.load(2)).toBe(true)
    expect(d.preview()).toBeUndefined()
  }
})

test.each(['same', 'changed', 'offline', 'short', 'rolled'])(
  'a returned tab reads once and consumes its offset on preview, not after the user scrolls: %s', async mode => {
    const reply = Promise.withResolvers<ReturnType<typeof archiveResult>>()
    const page = previewPage()
    const { d, read } = panel(bookmark, reply.promise, () => ({ preview: { page, filters: applied } }))
    const pane = { scrollTop: 0, querySelector: () => null }
    d.pane.value = pane
    await nextTick()
    expect(d.loading.value).toBe(true)
    expect(d.displayed.value).toBe(page)
    expect(d.preview()).toBeUndefined()
    expect(pane.scrollTop).toBe(bookmark.top)
    pane.scrollTop = 321
    const refresh = refreshCurrentPage()
    if (mode === 'offline') reply.reject(new Error('unavailable'))
    else if (mode === 'short') reply.resolve({ ...page, items: [] })
    else if (mode === 'rolled') {
      read.mockResolvedValueOnce(archiveResult(1))
      reply.resolve({ ...page, total: 1, items: [] })
    } else if (mode === 'changed') reply.resolve({ ...page, items: [{ ...page.items[0]!, message: 'new' }] })
    else reply.resolve(previewPage())
    const failed = mode === 'offline' || mode === 'short'
    expect(await refresh).toBe(!failed)
    expect(read.mock.calls.map(([query]) => query.get('page'))).toEqual(mode === 'rolled' ? ['2', '1'] : ['2'])
    expect(pane.scrollTop).toBe(mode === 'rolled' ? 0 : 321)
    expect(!!d.error.value).toBe(failed)
    if (failed) expect(d.preview()).toBeUndefined()
    if (mode === 'changed') expect(d.displayed.value.items[0].message).toBe('new')
    else if (mode !== 'rolled') expect(d.displayed.value.items).toBe(page.items)
  },
)

test.each(['page', 'category', 'request_id', 'model', 'account_id', 'level', 'search'])(
  'refuse a preview with a different %s', async field => {
    const page = previewPage(), filters = { ...applied }
    if (field === 'page') page.page = 1
    else Object.assign(filters, { [field]: 'different' })
    const { d } = panel(bookmark, new Promise(() => {}), () => ({ preview: { page, filters } }))
    await nextTick()
    expect(d.ready.value).toBe(false)
  },
)

test.each(['once', 'expired', 'session', 'filter', 'clear', 'command', 'ring', 'jump', 'leave'])(
  'only the same live tab can hand a recent preview back: %s', async mode => {
    const owner = slot()
    const take = spyOn(owner, 'take')
    const ui = liveRows(false, {}, owner)
    const { d } = ui
    Object.assign(window.history.state, { current: '/logs' })
    ui.ready()
    d.historical.value = true
    await nextTick()
    d.panel.value = { position: () => bookmark, preview: () => ({ page: previewPage(), filters: applied, readAt: Date.now() - 10000 }) }
    d.historical.value = false
    await nextTick()
    d.panel.value = undefined
    d.logContainer.value = {}
    d.liveSection.value = { offsetHeight: 200 }
    if (mode === 'expired') jest.advanceTimersByTime(20001)
    if (mode === 'session') spyOn(client, 'getTokenGeneration').mockReturnValue(client.getTokenGeneration() + 1)
    if (mode === 'filter') {
      d.accountFilter.value = 'other'; await nextTick()
      d.accountFilter.value = ''; await nextTick()
    }
    if (mode === 'clear') ui.source().frame('clear', cleared(2))
    if (mode === 'command') {
      spyOn(systemApi, 'clearLogs').mockResolvedValue(cleared(2))
      await d.handleClear()
    }
    if (mode === 'ring') ui.ready('new')
    if (mode === 'jump') take.mock.calls[0]![1]!(undefined)
    if (mode === 'leave') {
      ui.leave('')
      expect(owner.displace.mock.results[0].value.archive).toEqual(bookmark)
      expect(JSON.stringify(owner.displace.mock.results[0].value)).not.toContain('repeat')
    }
    if (mode === 'once') {
      ui.ready()
      jest.advanceTimersByTime(19000)
      expect(d.takeHandoff()?.preview?.page).toEqual(previewPage())
    }
    expect(d.takeHandoff()).toBeUndefined()
  },
)

const mark = (n: number) => String(n).padStart(22, '0')
function markedArchive(start = 0) {
  return {
    ...archivedPage(), source: 'archive' as const,
    // Even the full contents, timestamps and request links can repeat.
    items: Array.from({ length: 3 }, () => archived('private note')),
    positions: [3 + start, 2 + start, 1 + start].map(mark),
  }
}
async function readingVisit(before = markedArchive(), scroll = 345, tab?: 'preview' | 'blank' | 'resize') {
  const browser = logWindow()
  Object.assign(browser.history.state, { current: '/logs' })
  const doc = { hidden: false }
  Object.defineProperty(globalThis, 'window', { configurable: true, value: browser })
  Object.defineProperty(globalThis, 'document', { configurable: true, value: doc })
  let height = 300
  const pane = { scrollTop: scroll, getBoundingClientRect: () => ({ top: 20 }), querySelector: () => null, focus: mock() }
  const rows = Object.freeze({
    querySelector: () => null,
    children: Array.from({ length: 3 }, (_, i) => ({
      getBoundingClientRect() {
        const top = 20 + i * height - pane.scrollTop
        return { top, bottom: top + height, height }
      },
    })),
  })
  if (tab) before.items.forEach(row => Reflect.deleteProperty(row, 'sig_meta'))
  const source = panel(tab ? bookmark : archiveBookmark, Promise.resolve(before))
  await flushRefreshFeedback()
  source.d.panel.value = { offsetHeight: 800 }
  source.d.pane.value = pane
  source.d.rows.value = rows
  expect(source.d.position().reading).toBeUndefined()
  expect(source.d.position('req-A').reading).toBeUndefined()
  const saved = source.d.position(tab ? undefined : '')
  const reading = tab && source.d.tabReading()
  const preview = tab && tab !== 'blank' ? source.d.preview() : undefined
  expect(JSON.stringify(saved)).not.toMatch(/req-A|private note|positions/)
  source.read.mockRestore()
  stop?.()
  stop = undefined
  pane.scrollTop = 0
  const reply = Promise.withResolvers<ReturnType<typeof markedArchive>>()
  // Clicking a source button changes the document scroll independently.
  if (tab) browser.scrollY = 0
  if (tab === 'resize') height = 400
  const { d, read, props } = panel(saved, reply.promise, tab ? () => ({ reading, preview }) : undefined)
  d.panel.value = { offsetHeight: 300 }
  d.pane.value = pane
  d.rows.value = rows
  const finish = async (after = markedArchive(1)) => {
    reply.resolve(after)
    await flushRefreshFeedback()
    expect(pane.focus).not.toHaveBeenCalled()
  }
  return { d, read, props, browser, doc, pane, reply, saved, finish }
}

test.each(['prepend', 'unchanged', 'move up', 'top', 'source duplicate', 'source partial', 'source memory', 'source backup',
  'legacy', 'target duplicate', 'target partial', 'dropped', 'bad shape', 'bad type', 'bad width', 'short', 'long', 'missing',
  'wrong store', 'page size', 'new writer', 'target backup'])('archive reading position requires the same unique mark: %s', async mode => {
  const before = markedArchive()
  if (mode === 'source duplicate') before.positions[0] = mark(2)
  if (mode === 'source partial') Object.assign(before, { partial: true })
  if (mode === 'source memory') Object.assign(before, { source: 'memory' })
  if (mode === 'source backup') before.positions[1] = ''
  if (mode === 'legacy') Reflect.deleteProperty(before, 'positions')
  const top = mode === 'top' ? 0 : 345
  const { read, pane, saved, finish } = await readingVisit(before, top)
  if (mode.startsWith('source') || !top || mode === 'legacy') expect(saved.reading).toBeUndefined()
  else expect(saved.reading).toEqual({ mark: mark(2), offset: -45, top: 310, pageSize: 3 })
  const after = markedArchive(mode === 'unchanged' ? 0 : mode === 'move up' ? -1 : 1)
  if (mode === 'target duplicate') after.positions[0] = mark(2)
  if (mode === 'target partial') Object.assign(after, { partial: true })
  if (mode === 'dropped') Object.assign(after, { dropped: 1 })
  if (mode === 'bad shape') Object.assign(after, { positions: 'bad' })
  if (mode === 'bad type') Object.assign(after.positions, { 0: false })
  if (mode === 'bad width') after.positions[1] = 'x'.repeat(23)
  if (mode === 'short') after.positions.pop()
  if (mode === 'long') after.positions.push(mark(9))
  if (mode === 'missing') Reflect.deleteProperty(after, 'positions')
  if (mode === 'wrong store') Object.assign(after, { source: 'memory' })
  if (mode === 'page size') Object.assign(after, { page_size: 5, total: 8 })
  if (mode === 'new writer') after.positions = markedArchive(8).positions
  if (mode === 'target backup') after.positions[2] = ''
  await finish(after)
  expect(pane.scrollTop).toBe(mode === 'prepend' ? 645 : mode === 'move up' ? 45 : top)
  expect(read).toHaveBeenCalledTimes(1)
  expect(Object.fromEntries(read.mock.calls[0]![0])).toMatchObject({ page: '2', with_positions: '1', search: saved.search })
  pane.scrollTop = 101
  read.mockResolvedValueOnce(markedArchive())
  expect(await refreshCurrentPage()).toBe(true)
  expect(pane.scrollTop).toBe(101)
})

test.each(['keydown', 'wheel', 'focusin', 'pointerdown', 'touchmove', 'scroll', 'pane', 'session', 'hidden', 'branch', 'replace', 'retry'])(
  'no late archive row adjustment after %s', async mode => {
    const { browser, doc, pane, reply, finish, read } = await readingVisit()
    if (mode === 'session') spyOn(client, 'getTokenGeneration').mockReturnValue(client.getTokenGeneration() + 1)
    else if (mode === 'hidden') doc.hidden = true
    else if (mode === 'branch') browser.history.state.position++
    else if (mode === 'replace') Object.assign(browser.history.state, { current: '/logs?different' })
    else if (mode === 'pane') pane.scrollTop = 85
    else if (mode === 'scroll') browser.scrollY = 30
    else if (mode === 'retry') {
      reply.reject(new Error('offline'))
      await flushRefreshFeedback()
      read.mockResolvedValueOnce(markedArchive(1))
      expect(await refreshCurrentPage()).toBe(true)
    } else browser.dispatchEvent(new Event(mode))
    await finish()
    expect(pane.scrollTop).toBe(mode === 'pane' ? 85 : 345)
  })

test.each(['forward', 'input', 'scope', 'submit'])('archive placeholder carries only an unclaimed position: %s', async mode => {
  const { browser, d, props, saved } = await readingVisit()
  if (mode === 'input') browser.dispatchEvent(new Event('input'))
  if (mode === 'scope') { props.model = 'other'; await nextTick() }
  if (mode === 'submit') await d.submitDraft()
  browser.history.state.position++
  expect(d.position('').reading).toEqual(mode === 'forward' ? saved.reading : undefined)
})

test('a mark that exceeds the history budget cannot displace otherwise valid archive filters', () =>
  withLogHistory((entry, move) => {
    const path = '/logs'
    const reading = { mark: mark(2), offset: -45, top: 310, pageSize: 3 }
    const size = Object.values(archiveReturn).reduce<number>((n, v) => n + (typeof v === 'string' ? v.length : 0), 0)
    const query = { ...archiveReturn, search: archiveReturn.search + 'x'.repeat(8192 - path.length - size) }
    move(1, path)
    entry.take(path)
    move(2, '/requests')
    entry.displace(() => ({ ...query, reading }))
    move(1, path, '/requests')
    expect(entry.take(path)).toEqual(query)
    expect(JSON.stringify(window.history.state)).not.toContain(reading.mark)
  }))

test.each(['blank', 'preview', 'resize'] as const)('align a returning archive tab before and after its only read: %s', async mode => {
  const { d, read, browser, pane, saved, finish } = await readingVisit(markedArchive(), 345, mode)
  await nextTick()
  expect(d.ready.value).toBe(mode !== 'blank')
  expect(d.loading.value).toBe(true)
  expect(d.preview()).toBeUndefined()
  expect(d.tabReading()).toBeUndefined()
  expect(saved.reading).toBeUndefined()
  expect(pane.scrollTop).toBe(mode === 'blank' ? 0 : mode === 'resize' ? 445 : 345)
  const after = markedArchive(1)
  after.items.forEach(row => Reflect.deleteProperty(row, 'sig_meta'))
  await finish(after)
  expect(pane.scrollTop).toBe(mode === 'resize' ? 845 : 645)
  expect(browser.scrollY).toBe(0)
  expect(read).toHaveBeenCalledTimes(1)
  expect(d.tabReading()).toEqual({ mark: mark(2), index: 2, offset: -45, pageSize: 3 })
  expect(d.preview().page).not.toHaveProperty('positions')
  pane.scrollTop = 411
  read.mockResolvedValueOnce(markedArchive())
  expect(await refreshCurrentPage()).toBe(true)
  expect(pane.scrollTop).toBe(411)
})

test.each(['keydown', 'wheel', 'pointerdown', 'touchmove', 'click', 'input', 'focusin', 'blur',
  'scroll', 'pane', 'session', 'hidden', 'branch', 'replace', 'scope', 'submit', 'retry',
  'duplicate', 'reopened', 'partial', 'size', 'missing'])('consume only the preview position on %s', async mode => {
  const { browser, doc, pane, d, props, read, reply, finish } = await readingVisit(markedArchive(), 345, 'preview')
  await nextTick()
  expect(pane.scrollTop).toBe(345)
  const after = markedArchive(1)
  if (mode === 'pane') pane.scrollTop = 202
  else if (mode === 'scroll') browser.scrollY = 201
  else if (mode === 'session') spyOn(client, 'getTokenGeneration').mockReturnValue(client.getTokenGeneration() + 1)
  else if (mode === 'hidden') doc.hidden = true
  else if (mode === 'branch') browser.history.state.position++
  else if (mode === 'replace') Object.assign(browser.history.state, { current: '/logs?changed' })
  else if (mode === 'duplicate') after.positions[0] = mark(2)
  else if (mode === 'reopened') after.positions = markedArchive(6).positions
  else if (mode === 'missing') Reflect.deleteProperty(after, 'positions')
  else if (mode === 'partial') Object.assign(after, { partial: true })
  else if (mode === 'size') Object.assign(after, { page_size: 4, total: 7 })
  else if (mode === 'scope') { props.accountId = 'next'; await nextTick() }
  else if (mode === 'submit') await d.submitDraft()
  else if (mode === 'retry') {
    reply.reject(new Error('offline'))
    await flushRefreshFeedback()
    expect(d.preview()).toBeUndefined()
    read.mockResolvedValueOnce(after)
    expect(await refreshCurrentPage()).toBe(true)
  } else browser.dispatchEvent(new Event(mode))
  await finish(after)
  expect(pane.scrollTop).toBe(mode === 'scope' || mode === 'submit' ? 0 : mode === 'pane' ? 202 : 345)
})

test.each(['once', 'expired', 'oversize', 'entry', 'path', 'session', 'filter', 'combined', 'clear', 'ring', 'initial', 'leave'])(
  'the archive mark is a separate one-use handoff: %s', async mode => {
    const owner = slot()
    const browser = logWindow()
    Object.assign(browser.history.state, { current: '/logs' })
    const ui = liveRows(false, {}, owner, browser)
    const { d } = ui
    if (mode !== 'initial') ui.ready()
    d.historical.value = true
    await nextTick()
    const point = { mark: mark(2), index: 1, offset: -45, pageSize: 3 }
    d.panel.value = {
      position: () => bookmark, tabReading: () => point,
      preview: () => mode === 'oversize' ? undefined : { page: previewPage(), filters: applied, readAt: Date.now() },
    }
    if (mode === 'combined') d.accountFilter.value = 'changed at departure'
    d.historical.value = false
    await nextTick()
    d.panel.value = undefined
    d.logContainer.value = {}
    d.liveSection.value = { offsetHeight: 200 }
    if (mode === 'expired') jest.advanceTimersByTime(30001)
    if (mode === 'entry') browser.history.state.position++
    if (mode === 'path') Object.assign(browser.history.state, { current: '/logs?changed' })
    if (mode === 'session') spyOn(client, 'getTokenGeneration').mockReturnValue(client.getTokenGeneration() + 1)
    if (mode === 'filter') {
      d.accountFilter.value = 'new'; await nextTick()
      d.accountFilter.value = ''; await nextTick()
    }
    if (mode === 'clear') ui.source().frame('clear', cleared(2))
    if (mode === 'ring' || mode === 'initial') ui.ready('new')
    if (mode === 'leave') {
      ui.leave('')
      expect(owner.displace.mock.results[0].value.archive).toEqual(bookmark)
      expect(JSON.stringify(owner.displace.mock.results[0].value)).not.toContain(point.mark)
    }
    const copy = d.takeHandoff()
    if (['once', 'expired', 'oversize', 'initial'].includes(mode)) expect(copy.reading).toEqual(point)
    else expect(copy).toBeUndefined()
    if (mode === 'expired' || mode === 'initial') expect(copy.preview).toBeUndefined()
    expect(d.takeHandoff()).toBeUndefined()
  },
)
