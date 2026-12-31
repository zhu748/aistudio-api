import { installGlobals } from './browserGlobals.ts'
import { createHeadlessRenderer } from './headlessRenderer.ts'
import { afterEach, expect, mock, spyOn, test } from 'bun:test'
import { Node, renderer as controlRenderer } from './dashboardRenderer.ts'
import { inTimeZone } from './inTimeZone.ts'
import { plugin } from 'bun'
import { createPinia } from 'pinia'
import { h, nextTick, reactive, watch } from 'vue'
import { compileScript, parse } from 'vue/compiler-sfc'
import { type LocationQuery, routeLocationKey, routerKey, stringifyQuery } from 'vue-router'
import { createRequestReturn, requestReturnKey } from '../src/composables/requestReturn.ts'
import { setToken } from '../src/api/client.ts'
import { useToastStore } from '../src/stores/toast.ts'
import { useConfirm } from '../src/composables/useConfirm.ts'
import { useSystemStore } from '../src/stores/system.ts'
import { useAuthStore } from '../src/stores/auth.ts'
import * as downloads from '../src/utils/requests.ts'
import { operationsApi, type Page, type RequestSummary } from '../src/api/operations.ts'
import { refreshCurrentPage, refreshSuperseded } from '../src/composables/usePageRefresh.ts'

plugin({ name: 'request-history-fixture', setup(build) {
  build.onLoad({ filter: /.*/, namespace: 'requests-fixture' }, async ({ path }) => {
    const file = `${import.meta.dir}/../src/views/RequestsView.vue`
    const { descriptor } = parse(await Bun.file(file).text(), { filename: file })
    const { content } = compileScript(descriptor, { id: 'requests-fixture', inlineTemplate: path === 'Controls' })
    return { contents: content.replace('./useRequestListPager.ts', '@/views/useRequestListPager.ts'), loader: 'ts' }
  })
  build.onResolve({ filter: /\.vue$/ }, (_args) =>
    _args.importer.startsWith('requests-fixture:') && !/\/(Button|RequestHistoryResults)\.vue$/.test(_args.path)
      ? { path: _args.path, namespace: 'requests-fixture-child' } : undefined)
  build.onLoad({ filter: /.*/, namespace: 'requests-fixture-child' }, ({ path }) => ({
    contents: path.endsWith('/RequestDetail.vue')
      ? 'import { h } from "vue"; export default { methods: { logPosition() {} }, render() { return h("request-detail") } }'
      : 'export default { render() { return null } }',
    loader: 'js',
  }))
} })
const { default: View } = await import('requests-fixture:View')
const { default: Controls } = await import('requests-fixture:Controls')
const renderer = createHeadlessRenderer(() => ({ getElementsByTagName: () => [] }))
let stop: (() => void) | undefined
afterEach(() => { stop?.(); stop = undefined; mock.restore() })

function staged<T>() {
  const calls: { signal?: AbortSignal; reply: (value: T | { detail: string }, status?: number) => void; fail: (error: Error) => void }[] = []
  return {
    calls,
    read: (signal?: AbortSignal) => new Promise<Response>((resolve, fail) => {
      calls.push({
        signal, fail, reply: (value, status = 200) =>
          resolve(status === 204 ? new Response(null, { status }) : Response.json(value, { status })),
      })
      signal?.addEventListener('abort', () => fail(signal.reason), { once: true })
    }),
  }
}
type Options = Awaited<ReturnType<typeof operationsApi.options>>
const opts = { models: [], keys: [], key_names: {}, accounts: [], history_days: 3, enabled: true }
const empty = { items: [], total: 0 }
const current: RequestSummary = {
  request_id: 'req_a', model: 'models/alpha', requested_model: null,
  account_id: 'a1', account_name: 'Eve Smith', key_id: 'k1', protocol: 'openai',
  started_at: 100.25, elapsed_ms: 30000, attempt_count: 2, result: 'running',
  stage: null, status_code: 0, is_stream: false, first_byte_ms: null, total_tokens: null,
}
const saved = { ...current, result: 'success', status_code: 200 }
// The summary count and rows come from one snapshot, including short last pages.
function page(number: number, total: number, leading: RequestSummary[] = []) {
  const start = (number - 1) * 50
  const length = Math.max(0, Math.min(50, total - start))
  const items = Array.from({ length }, (_, i) => leading[i] ?? { ...saved, request_id: 'row_' + (start + i) })
  return { items, total, page: number, page_size: 50 }
}
const flush = async () => { await new Promise(resolve => setTimeout(resolve, 0)) }

function setup(query: LocationQuery = {}, pinia = createPinia(), slot?: ReturnType<typeof createRequestReturn>, root?: Node) {
  const history = staged<Page<RequestSummary>>()
  const active = staged<{ items: RequestSummary[]; total: number }>()
  const options = staged<Options>()
  const deletions = staged<{ removed: number }>()
  const historyParams: URLSearchParams[] = []
  spyOn(globalThis, 'fetch').mockImplementation((input, init) => {
    const url = new URL(String(input), 'http://localhost')
    const signal = init?.signal ?? undefined
    switch (url.pathname) {
      case '/api/requests':
        if (init?.method === 'DELETE') return deletions.read(signal)
        historyParams.push(url.searchParams)
        return history.read(signal)
      case '/api/requests/active': return active.read(signal)
      case '/api/requests/options': return options.read(signal)
      default: throw new Error(`unexpected fetch ${url}`)
    }
  })
  const route = reactive({ name: 'requests', query, get fullPath() { return stringifyQuery(this.query) } })
  const router = { replace: async ({ query }: { query: typeof route.query }) => { route.query = query } }
  let state!: ReturnType<typeof View.setup>
  const app = root ? controlRenderer.createApp(Controls) : renderer.createApp({ setup() {
    state = View.setup({}, { expose() {} })
    // Only the rendered, filtered section can affect a return's geometry.
    return () => slot && state.visibleActive.value.length ? h('section', { ref: state.activeSection }) : null
  } })
  app.use(pinia)
  if (slot) app.provide(requestReturnKey, slot)
  app.provide(routeLocationKey, route as never)
  app.provide(routerKey, router as never)
  app.mount(root ?? new Node('root'))
  stop = () => app.unmount()
  return { router, deletions: deletions.calls, history: history.calls, historyParams, active: active.calls, options: options.calls, queries: () => route.query,
    state, navigate: async (query: typeof route.query, traversal = false) => {
      if (slot) {
        const { position } = window.history.state
        slot.commit(position, traversal ? position : position - 1)
      }
      await router.replace({ query })
      await nextTick()
    } }
}

test('detail, tab and equivalent filters retain the derived list and its read scope', async () => {
  const ui = setup({ model: 'alpha' })
  ui.active[0].reply({ items: [current], total: 1 })
  await flush()
  const { appliedFilters, visibleActive, submitted } = ui.state
  const original = [appliedFilters.value, visibleActive.value, submitted.value]
  for (const query of [
    { model: 'alpha', request_id: 'req_a' },
    { model: ['ignored', 'alpha'], request_id: 'req_a', tab: 'timeline' },
  ]) {
    await ui.navigate(query as LocationQuery)
    expect(appliedFilters.value === original[0] && visibleActive.value === original[1] &&
      submitted.value === original[2]).toBe(true)
  }
  expect([ui.active.length, ui.history.length]).toEqual([1, 1])
})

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

// Model browser-owned incomplete dates: the Vue value is empty, but native
// validation dispatches invalid to each field instead of submitting the form.
test.each(['开始', '结束', '两端'])('invalid %s time reveals one editable field, without sending a query', which =>
  withReturn(async () => {
    const root = new Node('root')
    const pinia = createPinia()
    const ui = setup({ model: 'saved' }, pinia, undefined, root)
    const form = root.find('form')[0]!
    const times = form.find('input').filter(node => node.props.type === 'datetime-local')
    const invalid = which === '两端' ? times : [times[which === '开始' ? 0 : 1]!]
    const panel = form.find('div').find(node => node.props.id === 'request-advanced-filters')
    const focused: Node[] = []
    Object.assign(form, { querySelector: (selector: string) => selector === ':invalid' ? invalid[0] : null })
    expect(panel?.style.display).toBe('none')
    for (const input of invalid) {
      Object.assign(input, { name: input.props.name, validity: { badInput: true }, focus() {
        expect(panel?.style.display).not.toBe('none')
        focused.push(input)
      } })
      const event = new Event('invalid', { cancelable: true })
      input.addEventListener('invalid', input.props.onInvalid as EventListener)
      input.dispatchEvent(event)
      expect(event.defaultPrevented).toBe(true)
    }
    await nextTick()
    expect(focused).toHaveLength(1)
    expect(focused[0] === invalid[0]).toBe(true)
    const hints = useToastStore(pinia).toasts
    expect(hints).toHaveLength(1)
    expect(hints[0]?.message).toContain(which === '结束' ? '结束时间' : '开始时间')
    expect(ui.queries()).toEqual({ model: 'saved' })
    expect(ui.history).toHaveLength(1)
    expect(ui.history[0].signal?.aborted).toBe(false)
  }))

test('reset clears native edits and Vue filters with just one read', () =>
  withReturn(async () => {
    const root = new Node('root')
    const ui = setup({ retried: 'true' }, createPinia(), undefined, root)
    const form = root.find('form')[0]!
    const button = form.find('button').find(node => node.label.trim() === '重置')
    expect(button?.props.type).toBe('reset')
    expect(button?.props.onClick).toBeUndefined()
    const event = new Event('reset', { cancelable: true })
    const reset = form.props.onReset as (event: Event) => void
    reset(event)
    expect(event.defaultPrevented).toBe(false)
    await nextTick()
    expect(ui.queries()).toEqual({})
    expect(ui.history).toHaveLength(2)
    expect(ui.history[0].signal?.aborted).toBe(true)
    expect(ui.historyParams[1]?.has('retried')).toBe(false)
  }))

test('a skipped local minute or unrepresentable epoch end preserves the URL and pending read', () =>
  inTimeZone('America/New_York', async () => {
    const applied = { model: 'saved', page: '2' }, pinia = createPinia()
    const ui = setup(applied, pinia)
    for (const [field, draft] of [['since', '2026-03-08T02:15'], ['until', '2026-03-08T02:15'], ['until', '1969-12-31T19:00']]) {
      ui.state.advanced.value = false
      ui.state.filters.value[field] = draft
      await ui.state.apply()
      expect(ui.queries()).toEqual(applied)
      expect([ui.history.length, ui.history[0].signal?.aborted]).toEqual([1, false])
      expect(ui.state.advanced.value).toBe(true)
      expect(ui.state.filters.value[field]).toBe(draft)
      expect(useToastStore(pinia).toasts.at(-1)?.message).toContain(field === 'since' ? '开始时间' : '结束时间')
      ui.state.filters.value[field] = ''
    }
    await ui.navigate({ until: '0' })
    ui.state.filters.value.search = '保留'
    await ui.state.apply()
    expect(ui.queries()).toEqual({ until: '0', search: '保留' })
  }))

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

test('the More disclosure stays during replace but not across identical request visits', () =>
  withReturn(async visit => {
    const root = new Node('root')
    const ui = setup({}, createPinia(), visit.slot, root)
    const menu = () => root.find('details').find(node => node.label.includes('清空请求历史')) as Node & { open?: boolean }
    menu().open = true
    Object.assign(root.find('form')[0], { querySelectorAll: () => [] })
    await ui.navigate({})
    expect(menu().open).toBe(true)
    visit.history.state.position = 3
    await ui.navigate({}, true)
    expect(!!menu().open).toBe(false)
    expect(ui.history).toHaveLength(1)
  }))

test('leaving an unconfirmed clear closes the dialog without sending DELETE', async () => {
  const ui = setup()
  const pending = ui.state.clear()
  stop?.(); stop = undefined
  useConfirm().handleConfirm()
  await pending
  expect(ui.deletions).toHaveLength(0)
})

test('a successful clear invalidates deleted rows and suggestions even after remount and a failed refresh', async () => {
  const pinia = createPinia()
  const previous = setup({}, pinia)
  const clearing = previous.state.clear()
  useConfirm().handleConfirm()
  await flush()
  stop?.(); stop = undefined
  const ui = setup({}, pinia)
  const account = { id: 'a', name: 'account' }
  ui.history[0].reply(page(1, 5))
  ui.options[0].reply({ ...opts, models: ['old'], keys: ['key'], accounts: [account] })
  ui.active[0].reply(empty)
  await flush()
  expect(ui.state.total.value).toBe(5)
  ui.state.filters.value.model = 'draft'
  const oldRefresh = refreshCurrentPage()
  previous.deletions[0].reply({ removed: 5 })
  await clearing
  expect(await oldRefresh).toBe(refreshSuperseded)
  expect(ui.history[1].signal?.aborted).toBe(true)
  expect(ui.options[1].signal?.aborted).toBe(true)
  ui.history[2].fail(new Error('unavailable'))
  ui.options[2].fail(new Error('unavailable'))
  expect(ui.active[1].signal?.aborted).toBe(true)
  ui.active[2].reply(empty)
  await flush()
  expect(ui.state.error.value).toContain('unavailable')
  expect(ui.state.displayed.value).toBeNull()
  expect(ui.state.updatedAt.value).toBe('')
  expect(ui.state.options.value).toEqual({ ...opts, accounts: [account] })
  expect(ui.state.filters.value.model).toBe('draft')
})

test.each([true, false])('a previous session cannot announce a late clear result (success: %p)', async ok => {
  const pinia = createPinia()
  const ui = setup({}, pinia)
  const pending = ui.state.clear()
  useConfirm().handleConfirm()
  await flush()
  setToken('')
  if (ok) ui.deletions[0].reply({ removed: 1 })
  else ui.deletions[0].fail(new Error('not cleared'))
  await pending
  expect(useToastStore(pinia).toasts).toHaveLength(0)
  expect(ui.history).toHaveLength(ok ? 2 : 1)
})

test.each(['active', 'history'])('a request finishing between snapshots is shown only once (%s replies first)', async first => {
  const ui = setup()
  const finished = { ...current, request_id: 'finished', result: 'success', started_at: 1 }
  const pending = { ...current, request_id: 'pending', started_at: 1 }
  const list = page(1, 64, [finished])
  const history = () => ui.history[0].reply(list)
  const active = () => ui.active[0].reply({
    total: 2, items: [{ ...finished, result: 'running' }, pending],
  })
  if (first === 'active') {
    active()
    await flush()
    expect(ui.state.visibleActive.value).toHaveLength(2)
    history()
  } else {
    history()
    await flush()
    active()
  }
  await flush()
  expect(ui.state.rows.value).toEqual(list.items)
  expect(ui.state.visibleActive.value).toEqual([pending])
  // Leaving the first page must not restore the old running copy, even if
  // the replacement active read fails and we retain the last good snapshot.
  await ui.state.turn(1)
  ui.history[1].reply(page(2, 64))
  ui.active[1].fail(new Error('unavailable'))
  await flush()
  expect(ui.state.displayed.value.page).toBe(2)
  expect(ui.state.visibleActive.value).toEqual([pending])
  expect(ui.state.activeError.value).toContain('unavailable')
  expect(ui.active).toHaveLength(2)
})

test('a slow shared active read cannot revive a completed request after leaving its page', async () => {
  const ui = setup()
  const finished = { ...current, request_id: 'done', result: 'success' }
  ui.history[0].reply(page(1, 64, [finished]))
  await flush()
  await ui.state.turn(1)
  ui.history[1].reply(page(2, 64))
  await flush()
  ui.active[0].reply({ total: 1, items: [{ ...finished, result: 'running' }] })
  await flush()
  expect(ui.state.displayed.value.page).toBe(2)
  expect(ui.state.visibleActive.value).toEqual([])
  expect(ui.active).toHaveLength(1)
})

test('clearing finished rows also supersedes the pre-clear active snapshot', async () => {
  const ui = setup()
  ui.history[0].reply(page(1, 4))
  ui.options[0].reply(opts)
  await flush()
  const clearing = ui.state.clear()
  useConfirm().handleConfirm()
  await flush()
  ui.deletions[0].reply({ removed: 5 })
  await clearing
  ui.history[1].reply(page(1, 0))
  ui.options[1].reply(opts)
  ui.active[0].reply({ total: 1, items: [{ ...current, request_id: 'already-cleared' }] })
  await flush()
  expect(ui.state.visibleActive.value).toEqual([])
  expect(ui.active[0].signal?.aborted).toBe(true)
  await ui.navigate({ model: 'm' })
  // A late cleanup from the old read must not discard the shared replacement.
  expect(ui.active).toHaveLength(2)
  const survivor = { ...current, request_id: 'still-running', model: 'm' }
  ui.active[1].reply({ total: 1, items: [survivor] })
  await flush()
  expect(ui.state.visibleActive.value).toEqual([survivor])
})

test('a search after changing time zone keeps both exact instants of a repeated minute', () =>
  inTimeZone('America/New_York', async () => {
    const raw = { since: '1793510137.500000', until: '1793513737.500001' }
    const ui = setup(raw)
    expect(ui.state.filters.value).toMatchObject({ since: '2026-11-01T01:15', until: '2026-11-01T01:15' })
    process.env.TZ = 'UTC'
    ui.state.filters.value.search = 'fixture'
    await ui.state.apply()
    expect(ui.queries()).toEqual({ ...raw, search: 'fixture' })
    expect(ui.state.filters.value).toMatchObject({ since: '2026-11-01T05:15', until: '2026-11-01T06:15' })
  }))

test('an edit that matches the new zone projection still replaces the old seconds, on that side only', () =>
  inTimeZone('America/New_York', async () => {
    const raw = { since: '1793510137.500000', until: '1793513737.500001' }
    const ui = setup(raw)
    process.env.TZ = 'UTC'
    ui.state.filters.value.until = '2026-11-01T06:15'
    ui.history[0].reply(page(1, 0))
    await flush()
    expect(ui.state.filters.value).toMatchObject({ since: '2026-11-01T05:15', until: '2026-11-01T06:15' })
    await ui.state.apply()
    expect(ui.queries()).toEqual({ since: raw.since, until: '1793513700' })
  }))

test('active rows and filter submissions use the same inclusive decimal window as stored history', async () => {
  const raw = { since: '1_0.5', until: '2_0' }
  const ui = setup(raw)
  const items = [10, 10.5, 20, 21].map(started_at => ({ ...current, request_id: String(started_at), started_at }))
  ui.active[0].reply({ items, total: items.length })
  await flush()
  expect(ui.state.visibleActive.value).toEqual(items.slice(1, 3))
  await ui.navigate({ ...raw, until: '0_0.0e-999' })
  expect(ui.state.visibleActive.value).toEqual(items.slice(1))
  ui.state.filters.value.search = 'fixture'
  await ui.state.apply()
  expect(ui.queries()).toEqual({ ...raw, until: '0_0.0e-999', search: 'fixture' })
})

test('slow requests use the same decimal threshold for the checkbox and active rows without rewriting deep links', async () => {
  const ui = setup({ min_elapsed_ms: '3_0_000' })
  const items = [null, 0, 29999.999, 30000, 30000.25].map((elapsed_ms, i) =>
    ({ ...current, request_id: String(i), elapsed_ms }))
  ui.active[0].reply({ items, total: items.length })
  await flush()
  for (const raw of ['3_0_000', '3e+4', '30000']) {
    await ui.navigate({ min_elapsed_ms: raw })
    expect(ui.state.visibleActive.value).toEqual(items.slice(3))
    expect(ui.state.slowOnly.value).toBe(true)
    ui.state.filters.value.search = 'fixture'
    await ui.state.apply()
    expect(ui.queries()).toEqual({ min_elapsed_ms: raw, search: 'fixture' })
  }
  await ui.navigate({ min_elapsed_ms: '30_000.25' })
  expect(ui.state.visibleActive.value).toEqual(items.slice(4))
  expect(ui.state.slowOnly.value).toBe(false)
  ui.state.slowOnly.value = true
  expect(ui.state.filters.value.min_elapsed_ms).toBe('30000')
  ui.state.slowOnly.value = false
  expect(ui.state.slowOnly.value).toBe(false)
  expect(ui.state.visibleActive.value).toEqual(items.slice(4))
  await ui.state.apply()
  expect(ui.historyParams.at(-1)?.has('min_elapsed_ms')).toBe(false)
  expect(ui.state.visibleActive.value).toEqual(items)
  await ui.navigate({ min_elapsed_ms: '0' })
  expect(ui.state.visibleActive.value).toEqual(items)
})

const activeAttempts = [0, 1, 2, 3].map(attempt_count =>
  ({ ...current, request_id: String(attempt_count), attempt_count }))

test('truthy retry deep links filter active rows and survive an unrelated query unchanged', async () => {
  const ui = setup({ retried: 'True' })
  ui.active[0].reply({ items: activeAttempts, total: activeAttempts.length })
  await flush()
  for (const raw of ['True', '1', 'ON', 'yEs', 'T', 'Y', 'true']) {
    await ui.navigate({ retried: raw })
    expect(ui.state.visibleActive.value).toEqual(activeAttempts.slice(2))
    expect(ui.state.retryOnly.value).toBe(true)
    expect(ui.historyParams.at(-1)?.get('retried')).toBe(raw)
    ui.state.filters.value.search = 'fixture'
    await ui.state.apply()
    expect(ui.queries()).toEqual({ retried: raw, search: 'fixture' })
  }
})

test('retry false aliases leave all attempts visible and follow the last repeated query value', async () => {
  const ui = setup({ retried: ['true', 'No'] })
  ui.active[0].reply({ items: activeAttempts, total: activeAttempts.length })
  await flush()
  for (const raw of ['0', 'fAlSe', 'No', 'OFF', 'n', 'F']) {
    await ui.navigate({ retried: ['true', raw] })
    expect(ui.state.visibleActive.value).toEqual(activeAttempts)
    expect(ui.historyParams.at(-1)?.getAll('retried')).toEqual([raw])
    expect(ui.state.retryOnly.value).toBe(false)
  }
  await ui.navigate({ retried: ['bogus', 'T'] })
  expect(ui.state.visibleActive.value).toEqual(activeAttempts.slice(2))
  expect(ui.state.retryOnly.value).toBe(true)
  expect(ui.historyParams.at(-1)?.getAll('retried')).toEqual(['T'])
})

test('retry checkbox changes stay in the draft until submitted and use a canonical value when rechecked', async () => {
  const ui = setup({ retried: 'yes' })
  ui.active[0].reply({ items: activeAttempts, total: activeAttempts.length })
  await flush()
  expect(ui.state.visibleActive.value).toEqual(activeAttempts.slice(2))
  ui.state.retryOnly.value = false
  expect(ui.state.visibleActive.value).toEqual(activeAttempts.slice(2))
  expect(ui.queries()).toEqual({ retried: 'yes' })
  await ui.state.apply()
  expect(ui.queries()).toEqual({})
  expect(ui.historyParams.at(-1)?.has('retried')).toBe(false)
  expect(ui.history[0].signal?.aborted).toBe(true)
  expect(ui.state.visibleActive.value).toEqual(activeAttempts)
  ui.state.retryOnly.value = true
  expect(ui.state.visibleActive.value).toEqual(activeAttempts)
  await ui.state.apply()
  expect(ui.queries()).toEqual({ retried: 'true' })
  expect(ui.state.visibleActive.value).toEqual(activeAttempts.slice(2))
})

test('invalid retry deep links are neither normalized nor silently turned into a broader query', async () => {
  const ui = setup({ retried: 'bogus' })
  ui.active[0].reply({ items: activeAttempts, total: activeAttempts.length })
  await flush()
  for (const raw of ['bogus', ' yes ', '', null, ['true', null]] as LocationQuery['retried'][]) {
    const invalid = Array.isArray(raw) ? raw[raw.length - 1] : raw
    await ui.navigate({ retried: raw })
    expect(ui.historyParams.at(-1)?.getAll('retried')).toEqual([invalid ?? ''])
    expect(ui.state.visibleActive.value).toEqual([])
    expect(ui.state.retryOnly.value).toBe(false)
    ui.state.filters.value.search = 'fixture'
    await ui.state.apply()
    expect(ui.historyParams.at(-1)?.getAll('retried')).toEqual([invalid ?? ''])
    ui.history.at(-1)?.reply({ detail: 'expected a boolean' }, 400)
    await flush()
    expect(ui.state.error.value).toContain('expected a boolean')
  }
  await ui.state.reset()
  expect(ui.queries()).toEqual({})
  expect(ui.state.visibleActive.value).toEqual(activeAttempts)
  await ui.navigate({ retried: 'bogus', search: '2' })
  ui.state.retryOnly.value = true
  await ui.state.apply()
  expect(ui.queries()).toEqual({ retried: 'true', search: '2' })
  expect(ui.state.visibleActive.value).toEqual(activeAttempts.slice(2, 3))
})

test('deep links use one effective value per filter for list, download, drafts and active rows', async () => {
  const selected = {
    model: 'alpha', account_id: 'a1', key_id: 'k1', protocol: 'openai', search: 'SMITH',
    since: '1_00.250000', until: '1.0025e2', min_elapsed_ms: '30_000', retried: 'Y',
  }
  const duplicates = Object.fromEntries(Object.entries(selected).map(([key, value]) => [key, ['other', value]]))
  const ui = setup(duplicates)
  const others = [
    { model: 'other' }, { account_id: 'a2' }, { key_id: 'k2' }, { protocol: 'claude' },
    { account_name: 'Eve' }, { started_at: 100.24 }, { started_at: 100.26 },
    { elapsed_ms: 29999 }, { attempt_count: 1 },
  ].map((change, i) => ({ ...current, request_id: String(i), ...change }))
  ui.active[0].reply({ items: [current, ...others], total: others.length + 1 })
  await flush()
  expect(Object.fromEntries(ui.historyParams[0])).toEqual({ ...selected, summary: 'true', page: '1', page_size: '50' })
  expect(ui.state.visibleActive.value).toEqual([current])
  expect(ui.state.slowOnly.value).toBe(true)
  expect(ui.state.filters.value).toMatchObject({ model: 'alpha', search: 'SMITH', protocol: 'openai' })
  ui.state.filters.value.search = 'Eve'
  expect(Object.fromEntries(ui.state.params())).toEqual({ ...selected, page: '1', page_size: '50' })
  await ui.state.apply()
  expect(ui.queries()).toEqual({ ...selected, search: 'Eve' })
  await ui.navigate({ result: ['failed', 'success'] })
  expect(ui.historyParams.at(-1)?.getAll('result')).toEqual(['success'])
  expect(ui.state.visibleActive.value).toEqual([])
  await ui.navigate({ model: ['bad', null], search: ['bad', ''], result: ['failed', ''] })
  expect(ui.state.appliedFilterCount.value).toBe(0)
  expect(ui.state.visibleActive.value).toHaveLength(others.length + 1)
})

test('empty, bare or invalid numeric filters cannot become an unfiltered read on load or unrelated edits', async () => {
  const ui = setup()
  ui.active[0].reply({ items: [current], total: 1 })
  await flush()
  for (const key of ['since', 'until', 'min_elapsed_ms']) {
    for (const value of [null, '', ' ', '-1', 'wrong', '0x1', '1e999', '1e-999', '-9e-900', '\uFEFF10']) {
      await ui.navigate({ [key]: ['0', value] })
      expect(ui.historyParams.at(-1)?.getAll(key)).toEqual([value ?? ''])
      expect(ui.state.params().getAll(key)).toEqual([value ?? ''])
      expect(ui.state.visibleActive.value).toEqual([])
      ui.state.filters.value.search = 'req'
      await ui.state.apply()
      expect(ui.queries()).toEqual({ [key]: value ?? '', search: 'req' })
      ui.history.at(-1)?.reply({ detail: 'expected a finite nonnegative number' }, 400)
      await flush()
      expect(ui.state.error.value).toContain('expected a finite nonnegative number')
    }
  }
  await ui.navigate({ min_elapsed_ms: null })
  ui.state.slowOnly.value = true
  ui.state.slowOnly.value = false
  await ui.state.apply()
  expect(ui.queries()).toEqual({})
  expect(ui.state.visibleActive.value).toEqual([current])
})

test('keyword links match individual fields, count Unicode code points and retain untouched spaces', async () => {
  const ui = setup({ search: 'req_a models' })
  const longName = '🌍'.repeat(257)
  const items = [current, { ...current, request_id: 'req_b', account_name: longName }]
  ui.active[0].reply({ items, total: items.length })
  await flush()
  expect(ui.state.visibleActive.value).toEqual([])
  await ui.navigate({ search: longName })
  expect(ui.state.visibleActive.value).toEqual([])
  await ui.navigate({ search: longName.slice(2) })
  expect(ui.state.visibleActive.value).toEqual(items.slice(1))
  await ui.navigate({ search: ['other', ' Smith'], model: ' alpha ' })
  ui.state.filters.value.protocol = 'openai'
  await ui.state.apply()
  expect(ui.queries()).toEqual({ search: ' Smith', model: ' alpha ', protocol: 'openai' })
  ui.state.filters.value.model = '  alpha '
  await ui.state.apply()
  expect(ui.queries()).toEqual({ search: ' Smith', model: 'alpha', protocol: 'openai' })
  expect(ui.state.visibleActive.value).toEqual([current])
})

test('the last page spelling reaches the server unchanged and valid aliases still support correction', async () => {
  const ui = setup({ page: ['1', '0_2.00'], model: ['other', 'alpha'] })
  expect(ui.historyParams[0].getAll('page')).toEqual(['0_2.00'])
  ui.history[0].reply(page(2, 75))
  await flush()
  expect(ui.state.displayed.value.page).toBe(2)
  ui.state.filters.value.model = 'draft'
  for (const raw of [null, '', '0x2', '2e0', '2.5', '0', '9223372036854775808']) {
    await ui.navigate({ page: ['2', raw], model: 'alpha' })
    expect(ui.historyParams.at(-1)?.getAll('page')).toEqual([raw ?? ''])
    ui.history.at(-1)?.reply({ detail: 'invalid page' }, 400)
    await flush()
    expect(ui.state.displayed.value.page).toBe(2)
    expect(ui.state.error.value).toContain('invalid page')
  }
  await ui.navigate({ page: ['1', '1_0'], model: 'alpha' })
  ui.history.at(-1)?.reply(page(10, 75))
  await flush()
  expect(ui.queries()).toEqual({ model: 'alpha', page: '2' })
  expect(ui.state.filters.value.model).toBe('draft')
  expect(ui.active).toHaveLength(1)
})

test('normalizing a repeated link still retries exactly once and shares the outstanding active read', async () => {
  const ui = setup({ min_elapsed_ms: ['wrong', '\u00853_0_000 '], page: '1' })
  ui.history[0].fail(new Error('interrupted'))
  await flush()
  expect(ui.state.slowOnly.value).toBe(true)
  const retry = ui.state.apply()
  await flush()
  expect(ui.queries()).toEqual({ min_elapsed_ms: '\u00853_0_000 ' })
  expect(ui.history).toHaveLength(2)
  expect(ui.active).toHaveLength(1)
  ui.history[1].reply(page(1, 0))
  ui.active[0].reply({ items: [current, { ...current, request_id: 'fast', elapsed_ms: 29999 }], total: 2 })
  await retry
  expect(ui.state.error.value).toBe('')
  expect(ui.state.visibleActive.value).toEqual([current])
})

const choices = {
  ...opts, models: ['alpha'], keys: ['k1'], key_names: { k1: 'Test' }, accounts: [{ id: 'a', name: 'Ann' }],
}

test.each([200, 204, 503])('missing first options (%i) do not imply a retention period or disabled history', status =>
  withReturn(async () => {
    const root = new Node('root')
    const ui = setup({}, createPinia(), undefined, root)
    ui.history[0].reply(page(1, 1))
    ui.active[0].reply({ items: [current], total: 1 })
    await flush()
    expect(root.label).not.toContain('保留 14 天')
    ui.options[0].reply({} as Options, status)
    await flush()
    expect(root.find('p', 'alert')[0]?.label).toContain('筛选选项加载失败')
    expect(root.label).not.toContain('请求历史采集已关闭')
    expect(root.label).not.toContain('保留 14 天')
    expect(root.label).toContain('row_0')
    expect(root.label).toContain('models/alpha')
    const retry = refreshCurrentPage()
    ui.history[1].reply(page(1, 0))
    ui.active[1].reply(empty)
    ui.options[1].reply({ ...opts, enabled: false })
    expect(await retry).toBe(true)
    expect(root.find('p', 'alert')).toHaveLength(0)
    expect(root.label).toContain('请求历史采集已关闭')
    expect(root.label).toContain('保留 3 天')
  }))

test('incomplete suggestions cannot replace any part of the last options or block newer history and live rows', async () => {
  const ui = setup()
  ui.options[0].reply(choices)
  ui.history[0].reply(page(1, 0))
  ui.active[0].reply(empty)
  await flush()
  const previous = ui.state.options.value
  ui.state.filters.value.model = 'draft'
  const broken = [
    null, {}, { ...choices, enabled: undefined }, { ...choices, enabled: 'false' },
    ...[undefined, 0, -1, 0.5, '7'].map(history_days => ({ ...choices, history_days })),
    ...[undefined, null, {}, ['good', ''], ['good', 'good'], [2]].flatMap(list =>
      [{ ...choices, models: list }, { ...choices, keys: list }]),
    ...[undefined, {}, [null], [{}], [{ id: '' }], [{ id: 'a', name: 1 }], [{ id: 'a' }, { id: 'a' }]]
      .map(accounts => ({ ...choices, accounts })),
    ...[[], 'name', { k1: {} }].map(key_names => ({ ...choices, key_names })),
  ]
  for (const value of broken) {
    const pending = refreshCurrentPage()
    ui.options.at(-1)!.reply(value as Options)
    ui.history.at(-1)!.reply(page(1, 1))
    ui.active.at(-1)!.reply({ items: [current], total: 1 })
    expect(await pending).toBe(false)
    expect(ui.state.options.value === previous).toBe(true)
    expect(ui.state.filters.value.model).toBe('draft')
    expect(ui.state.rows.value[0].request_id).toBe('row_0')
    expect(ui.state.visibleActive.value).toEqual([current])
  }
})

test.each([true, false])('failed options retain labeled suggestions (enabled: %p) until a complete refresh', enabled =>
  withReturn(async () => {
    const root = new Node('root')
    const ui = setup({}, createPinia(), undefined, root)
    ui.history[0].reply(page(1, 0))
    ui.active[0].reply(empty)
    ui.options[0].reply({ ...choices, enabled })
    await flush()
    const suggestions = () => root.find('datalist').flatMap(list => list.options)
    const old = suggestions()
    expect(old.map(node => node.value)).toEqual(['alpha', 'a', 'k1'])
    async function refresh(value: unknown, status = 200) {
      const pending = refreshCurrentPage()
      ui.history.at(-1)!.reply(page(1, 0))
      ui.active.at(-1)!.reply(empty)
      ui.options.at(-1)!.reply(value as Options, status)
      return pending
    }
    for (const status of [200, 503]) {
      expect(await refresh({}, status)).toBe(false)
      expect(root.find('p', 'alert')[0]?.label).toContain(`上次成功读取：采集${enabled ? '开启' : '关闭'}，保留 3 天`)
      expect(root.label).not.toContain('请求历史采集已关闭')
      expect(suggestions().every((node, i) => node === old[i])).toBe(true)
      expect(suggestions()).toHaveLength(3)
    }
    expect(await refresh({ ...choices, accounts: [{ id: 'a' }], key_names: undefined, extra: 1 })).toBe(true)
    expect(suggestions()[2].label).toBe('k1')
    expect(root.find('p', 'alert')).toHaveLength(0)
    expect(await refresh(opts)).toBe(true)
    expect(suggestions()).toHaveLength(0)
  }))

test('a pre-clear options read that ignores abort cannot bring back suggestions after a failed reload', async () => {
  const ui = setup()
  ui.history[0].reply(page(1, 1))
  ui.active[0].reply(empty)
  ui.options[0].reply(choices)
  await flush()
  const late = Promise.withResolvers<Options>()
  spyOn(operationsApi, 'options').mockReturnValueOnce(late.promise)
  const retry = refreshCurrentPage()
  const clearing = ui.state.clear()
  useConfirm().handleConfirm()
  await flush()
  ui.deletions[0].reply({ removed: 1 })
  await clearing
  expect(await retry).toBe(refreshSuperseded)
  ui.history.at(-1)!.reply(page(1, 0))
  ui.active.at(-1)!.reply(empty)
  ui.options.at(-1)!.reply({} as Options)
  await flush()
  late.resolve(choices)
  await flush()
  expect(ui.state.options.value).toEqual({ ...choices, models: [], keys: [] })
  expect(ui.state.optionsFailed.value).toBe(true)
})

test.each(['success', 'incomplete', 'failure'])('late options %s cannot affect another session', async mode => {
  const pinia = createPinia()
  const ui = setup({}, pinia)
  setToken('')
  if (mode === 'failure') ui.options[0].fail(new Error('offline'))
  else ui.options[0].reply(mode === 'success' ? choices : {} as Options)
  await flush()
  expect(ui.state.options.value).toBeNull()
  expect(useToastStore(pinia).toasts).toHaveLength(0)
  expect(ui.state.optionsFailed.value).toBe(false)
})

test.each([200, 204])('a missing first history page (%i) is neither empty nor exportable', async status => {
  const ui = setup()
  ui.history[0].reply({} as Page<RequestSummary>, status)
  ui.active[0].reply({ items: [current], total: 1 })
  await flush()
  expect(ui.state.displayed.value).toBeNull()
  expect(ui.state.confirmedEmpty.value).toBe(false)
  expect(ui.state.updatedAt.value).toBe('')
  expect(ui.state.error.value).toContain('历史')
  expect(ui.state.exportHint.value).not.toBe('')
  expect(ui.state.visibleActive.value).toEqual([current])
})

test('reject the entire incomplete history page before it can hide a live request or replace the last good read', async () => {
  const ui = setup()
  ui.history[0].reply(page(1, 2))
  ui.active[0].reply(empty)
  await flush()
  const original = ui.state.displayed.value
  ui.state.filters.value.model = 'draft'
  const second = { ...saved, request_id: 'second' }
  const broken = [
    null, {}, { page: 1, page_size: 50, total: 1 }, page(2, 51),
    ...[{ items: {} }, { total: -1 }, { total: 0.5 }, { total: '0' }, { total: 1 }, { page_size: 1 }].map(fields => ({ ...page(1, 0), ...fields })),
    { ...page(1, 1), items: [saved, second] },
    ...[null, saved, {}, { ...second, request_id: '' }, { ...second, started_at: null },
      { ...second, result: 'running' }, { ...second, is_stream: 'false' }, { ...second, attempt_count: -1 },
      { ...second, model: {} }, { ...second, first_byte_ms: '1' },
    ].map(row => ({ ...page(1, 2), items: [saved, row] })),
  ]
  for (const response of broken) {
    const retry = refreshCurrentPage()
    ui.history.at(-1)!.reply(response as Page<RequestSummary>)
    ui.active.at(-1)!.reply({ items: [current], total: 1 })
    ui.options.at(-1)!.reply(opts)
    expect(await retry).toBe(false)
    expect(ui.state.error.value).toContain('历史')
    expect(ui.state.displayed.value === original).toBe(true)
    expect(ui.state.previousResult.value).toBe(true)
    expect(ui.state.visibleActive.value).toEqual([current])
    expect(ui.state.filters.value.model).toBe('draft')
  }
  const recovered = refreshCurrentPage()
  const legacy = { ...saved, result: 'awaiting_delivery', model: '', account_id: '', attempt_count: 0,
    elapsed_ms: null, protocol: null, account_name: null, additional: { key: true } }
  ui.history.at(-1)!.reply(page(1, 1, [legacy]))
  ui.active.at(-1)!.reply({ items: [current], total: 1 })
  ui.options.at(-1)!.reply(opts)
  expect(await recovered).toBe(true)
  expect(ui.state.previousResult.value).toBe(false)
  expect(ui.state.rows.value).toEqual([legacy])
  expect(ui.state.visibleActive.value).toEqual([])
  expect(ui.state.filters.value.model).toBe('draft')
})

test('a partial page cannot confirm another filter, even with a previous empty result', async () => {
  const ui = setup({ model: 'alpha' })
  ui.history[0].reply(page(1, 0))
  await flush()
  await ui.navigate({ model: 'other' })
  ui.history[1].reply({ ...page(1, 0), total: 1 })
  await flush()
  expect(ui.state.sameFilters.value).toBe(false)
  expect(ui.state.confirmedEmpty.value).toBe(false)
  expect(ui.state.exportHint.value).not.toBe('')
  expect(ui.state.error.value).toContain('历史')
})

test('only a complete out-of-range response can redirect, and its corrected page must also be valid', async () => {
  const ui = setup({ page: '9223372036854775807' })
  const beyond = page(Number(ui.queries().page), 51)
  ui.history[0].reply({ ...beyond, items: [saved] })
  await flush()
  expect(ui.history).toHaveLength(1)
  expect(ui.state.error.value).toContain('历史')
  const retry = refreshCurrentPage()
  ui.history[1].reply(beyond)
  await flush()
  expect(ui.queries().page).toBe('2')
  ui.history[2].reply({ ...page(2, 51), items: [] })
  ui.active[0].reply(empty)
  ui.options[1].reply(opts)
  expect(await retry).toBe(false)
  expect(ui.state.displayed.value).toBeNull()
  expect(ui.state.error.value).toContain('历史')
})

test('a missing first active list is not a settled empty list; history and a later retry still work', async () => {
  const ui = setup()
  ui.active[0].reply(empty, 204)
  ui.history[0].reply(page(1, 2))
  await flush()
  expect(ui.state.active.value).toBeUndefined()
  expect(ui.state.activeError.value).not.toBe('')
  expect(ui.state.total.value).toBe(2)
  expect(ui.state.error.value).toBe('')
  const retry = refreshCurrentPage()
  ui.active[1].reply(empty)
  ui.history[1].fail(new Error('history offline'))
  ui.options[1].reply(opts)
  expect(await retry).toBe(false)
  expect(ui.state.active.value).toEqual([])
  expect(ui.state.activeError.value).toBe('')
  expect(ui.state.error.value).toBe('history offline')
})

test.each(['success', 'incomplete', 'failure'])('a late active %s cannot update another session', async mode => {
  const ui = setup()
  setToken('')
  if (mode === 'failure') ui.active[0].fail(new Error('offline'))
  else ui.active[0].reply(mode === 'success' ? { items: [current], total: 1 } : { items: [], total: 1 })
  await flush()
  expect(ui.state.active.value).toBeUndefined()
  expect(ui.state.activeError.value).toBe('')
})

test('a broken active list never replaces the previous snapshot, even across local filters', async () => {
  const ui = setup()
  const first = { ...current, request_id: 'before', started_at: 99 }
  const other = { ...current, request_id: 'different', account_id: 'a2' }
  ui.active[0].reply({ items: [first, other, current], total: 3 })
  ui.history[0].reply(page(1, 0))
  await flush()
  const saved = ui.state.active.value
  await ui.navigate({ since: '100.25', account_id: 'a1', search: 'eve' })
  const failures = [
    null, {}, { items: [] }, { items: null, total: 0 }, { items: [], total: 1 },
    ...[null, current, { ...other, request_id: '' }, { ...other, model: 1 },
      { ...other, started_at: null }, { ...other, account_name: {} }, { ...other, attempt_count: -1 },
      { ...other, account_id: null }, { ...other, key_id: 0 }, { ...other, requested_model: [] },
      { ...other, elapsed_ms: '5' }, { ...other, result: 'success' },
    ].map(row => ({ items: [first, current, row], total: 3 })),
  ]
  for (const [i, value] of failures.entries()) {
    const pending = refreshCurrentPage()
    ui.active[i + 1].reply(value as typeof empty)
    ui.history.at(-1)!.reply({ ...page(1, 1), items: [{ ...current, request_id: 'finished', result: 'success' }] })
    ui.options.at(-1)!.reply(opts)
    expect(await pending).toBe(false)
    expect(ui.state.activeError.value).not.toBe('')
    expect(ui.state.active.value === saved).toBe(true)
    expect(ui.state.visibleActive.value).toEqual([current])
  }
  expect(ui.active).toHaveLength(1 + failures.length)
  const retry = refreshCurrentPage()
  ui.active.at(-1)!.reply(empty)
  ui.history.at(-1)!.reply(page(1, 0))
  ui.options.at(-1)!.reply(opts)
  expect(await retry).toBe(true)
  expect(ui.state.activeError.value).toBe('')
  expect(ui.state.visibleActive.value).toEqual([])
})

test('typing in the request filter and receiving unrelated results leave live rows alone', () =>
  withReturn(async () => {
    let reads = 0
    const item = { ...current, get elapsed_ms() { reads++; return 123 } }
    const active = spyOn(operationsApi, 'active').mockResolvedValueOnce({ items: [item], total: 1 })
    const root = new Node('root')
    const ui = setup({}, createPinia(), undefined, root)
    await flush()
    expect(root.label).toContain('123ms')
    expect(reads).toBeGreaterThan(0)
    reads = 0

    const input = root.find('form')[0].find('input')[0]
    for (const letter of 'draft') {
      input.value += letter
      input.dispatchEvent(new Event('input'))
      await nextTick()
    }
    ui.options[0].reply(choices)
    await flush()
    ui.history[0].reply(page(1, 2))
    await flush()
    expect(root.label).toContain('筛选条件已修改')
    expect(root.label).toContain('row_0')
    expect(root.label).toContain('123ms')
    expect(active).toHaveBeenCalledTimes(1)
    expect(reads).toBe(0)
  }))

test('a failed read marks unchanged live rows stale; a fresh snapshot updates the same button', () =>
  withReturn(async () => {
    const root = new Node('root')
    const ui = setup({}, createPinia(), undefined, root)
    const live = () => root.find('section').find(n => n.props['aria-labelledby'] === 'active-requests-title')!
    ui.active[0].reply({ total: 1, items: [current] })
    ui.history[0].reply(page(1, 0))
    ui.options[0].reply(opts)
    await flush()
    const row = live().find('button')[0]
    expect(row.label).not.toContain('上次状态')
    const retry = refreshCurrentPage()
    ui.active[1].fail(new Error('offline'))
    ui.history[1].reply(page(1, 0))
    ui.options[1].reply(opts)
    expect(await retry).toBe(false)
    expect(row.label).toContain('上次状态')
    expect(live().find('h2')[0].label).toContain('上次读取')
    const recover = refreshCurrentPage()
    ui.active[2].reply({ total: 1, items: [{ ...current, elapsed_ms: 32000, stage: 'streaming' }] })
    ui.history[2].reply(page(1, 0))
    ui.options[2].reply(opts)
    expect(await recover).toBe(true)
    expect(live().find('button')[0] === row).toBe(true)
    expect(live().label).not.toContain('上次')
    expect(row.label).toContain('流式输出 · 32.00s')
  }))

test.each(['refresh', 'poll'])('a failed active %s labels old rows, removes completed IDs and keeps the right detail', mode =>
  withReturn(async () => {
    const root = new Node('root')
    const ui = setup({}, createPinia(), undefined, root)
    const other = { ...current, request_id: 'retired', model: 'original' }
    ui.active[0].reply({ total: 2, items: [other, current] })
    ui.history[0].reply(page(1, 0))
    ui.options[0].reply(opts)
    await flush()
    const live = () => root.find('section').find(n => n.props['aria-labelledby'] === 'active-requests-title')!
    const button = live().find('button')[1]
    if (mode === 'poll') document.dispatchEvent(new Event('visibilitychange'))
    else void refreshCurrentPage()
    ui.active[1].reply({ items: [], total: 2 })
    ui.history[1].reply({ ...page(1, 1), items: [{ ...other, result: 'success' }] })
    ui.options[1]?.reply(opts)
    await flush()
    expect(root.label).toContain('执行中状态暂不可用')
    expect(live().find('h2')[0].label).toContain('上次读取')
    expect(live().find('button')).toHaveLength(1)
    expect(live().find('button')[0] === button).toBe(true)
    expect(button.label).toContain('上次')
    const open = button.props.onClick as () => void
    open()
    await nextTick()
    expect(ui.queries().request_id).toBe(current.request_id)
    expect(ui.active).toHaveLength(2)
  }))

test.each(['refresh', 'poll'])('a %s preserves a confirmed empty page through failure and retry', mode =>
  withReturn(async () => {
    const root = new Node('root')
    const ui = setup({ model: 'saved' }, createPinia(), undefined, root)
    const loading = '正在加载请求记录'
    const zero = '当前筛选条件下暂无历史请求'
    expect(root.label).toContain(loading)
    expect(root.label).not.toContain(zero)
    ui.history[0].reply(page(1, 0))
    ui.active[0].reply(empty)
    ui.options[0].reply(opts)
    await flush()
    const hint = () => root.find('p').find(node => node.label.includes('尝试调整筛选条件'))
    const original = hint()
    expect(original).toBeDefined()
    const caption = () => root.find('p').find(p => p.props['aria-live'] === 'polite')!.label
    const before = caption()
    if (mode === 'poll') document.dispatchEvent(new Event('visibilitychange'))
    else void refreshCurrentPage()
    await nextTick()
    expect(root.label).toContain(zero)
    expect(root.label).not.toContain(loading)
    expect(caption()).toBe(before) // polling should not announce a new state twice every ten seconds
    expect(hint() === original).toBe(true)
    expect([ui.history.length, ui.active.length, ui.options.length]).toEqual([2, 2, mode === 'poll' ? 1 : 2])
    ui.history[1].fail(new Error('history offline'))
    ui.active[1].fail(new Error('active offline'))
    ui.options[1]?.reply(opts)
    await flush()
    expect(root.label).toContain('history offline')
    expect(root.label).toContain('active offline')
    expect(caption()).toContain('上次读取')
    expect(hint() === original).toBe(true)
    const retry = refreshCurrentPage()
    await nextTick()
    expect(hint() === original).toBe(true)
    ui.history[2].reply({ ...page(1, 1), items: [{ ...current, model: 'saved', result: 'success' }] })
    ui.active[2].reply(empty)
    ui.options.at(-1)!.reply(opts)
    expect(await retry).toBe(true)
    expect(root.label).not.toContain(zero)
    expect(root.label).not.toContain('offline')
    expect(root.label).toContain(current.request_id)
  }))

test.each([{ model: 'one', retried: 'true' }, { model: 'one', page: '2' }])(
  'a different query cannot claim the last empty result (%p)', query => withReturn(async () => {
    const root = new Node('root')
    const ui = setup({ model: 'one' }, createPinia(), undefined, root)
    ui.history[0].reply(page(1, 0))
    await flush()
    expect(root.label).toContain('当前筛选条件下暂无历史请求')
    await ui.navigate(query)
    expect(root.label).toContain('正在加载请求记录')
    ui.history[1].fail(new Error('offline'))
    await flush()
    expect(root.label).not.toContain('当前筛选条件下暂无历史请求')
    expect(root.label).toContain('尚未取得当前筛选的请求记录')
  }))

// Render the view and real Button: either loading or disabled would drop focus.
async function listControls() {
  const root = new Node('root')
  const ui = setup({ page: '2' }, createPinia(), undefined, root)
  ui.history[0].reply(page(2, 125))
  ui.active[0].reply(empty)
  ui.options[0].reply(opts)
  await flush()
  const button = (name: string) => root.find('button').find(b => b.label.trim() === name)!
  const click = (node: Node) => (node.props.onClick as () => void)()
  return { ...ui, button, click }
}

test.each(['刷新', '上一页', '下一页'])('history reads retain the %s button without accepting duplicate actions', name =>
  withReturn(async () => {
    const ui = await listControls()
    const button = ui.button(name)
    const refresh = ui.button('刷新')
    // Becoming visible triggers the same reads as the ten-second poll.
    document.dispatchEvent(new Event('visibilitychange'))
    await nextTick()
    expect(ui.button(name) === button).toBe(true)
    expect(button.props.disabled).toBe(false)
    expect(button.props['aria-disabled']).toBe(true)
    expect(button.props['aria-busy']).toBe(true)
    expect(refresh.find('svg')).toHaveLength(1)
    ui.click(button)
    await nextTick()
    expect(ui.queries()).toEqual({ page: '2' })
    expect([ui.history.length, ui.active.length, ui.options.length]).toEqual([2, 2, 1])
    ui.history[1].fail(new Error('offline'))
    ui.active[1].reply(empty)
    await flush()
    expect(ui.button(name) === button).toBe(true)
    expect(button.props.disabled).toBe(false)
    expect(button.props['aria-disabled']).toBeFalsy()
    expect(button.props['aria-busy']).toBe(false)
  }))

test.each(['上一页', '下一页'])('losing the focused %s target disables activation immediately but defers blur', name =>
  withReturn(async () => {
    const ui = await listControls()
    const button = ui.button(name)
    const { onFocus, onBlur } = button.props as { onFocus?(): void; onBlur?(): void }
    onFocus?.()
    document.dispatchEvent(new Event('visibilitychange'))
    ui.history[1].reply(page(2, 25))
    await flush()
    ui.history[2].reply(page(1, 25))
    ui.active[1].reply(empty)
    await flush()
    expect(ui.button(name) === button).toBe(true)
    expect(button.props.disabled).toBe(false)
    expect(button.props['aria-disabled']).toBe(true)
    expect(button.props['aria-busy']).toBe(false)
    ui.click(button)
    expect(ui.queries()).toEqual({ page: '1' })
    expect(ui.history).toHaveLength(3)
    onBlur?.()
    await nextTick()
    expect(button.props.disabled).toBe(true)
  }))

test.each(['options', 'active'])('slow %s blocks only the local refresh, not paging or a new page refresh', slow =>
  withReturn(async () => {
    const ui = await listControls()
    const refresh = ui.button('刷新')
    ui.click(refresh)
    ui.click(refresh)
    ui.history[1].reply(page(2, 100))
    if (slow === 'active') ui.options[1].reply(opts)
    else ui.active[1].reply(empty)
    await flush()
    expect(refresh.props['aria-busy']).toBe(true)
    expect(ui.button('下一页').props.disabled).toBe(true)
    expect(ui.button('上一页').props.disabled).toBe(false)
    expect(ui.button('上一页').props['aria-disabled']).toBeFalsy()
    ui.click(refresh)
    expect([ui.history.length, ui.active.length, ui.options.length]).toEqual([2, 2, 2])
    const later = refreshCurrentPage()
    expect(ui.history).toHaveLength(3)
    ui.history[2].reply(page(2, 125))
    ui.active.at(-1)?.reply(empty)
    ui.options[2].reply(opts)
    expect(await later).toBe(true)
    await nextTick()
    expect(refresh.props['aria-busy']).toBe(false)
    expect(ui.button('下一页').props.disabled).toBe(false)
  }))

function pagingFocus(ui: ReturnType<typeof setup>) {
  const events: string[] = []
  let controlsFocused = false
  ui.state.pageControls.value = {
    getBoundingClientRect: () => ({ top: 3200 - window.scrollY }),
    focus() { controlsFocused = true },
    matches: (selector: string) => selector === ':focus' && controlsFocused,
  }
  ui.state.historySection.value = {
    focus() { controlsFocused = false; events.push('focus') },
    scrollIntoView({ block }: ScrollIntoViewOptions) { events.push(String(block)) },
  }
  return { events, blur() { controlsFocused = false } }
}

test('only a successful manual turn with focus still in the pager moves to the first row', () => withReturn(async () => {
  const ui = setup()
  const focus = pagingFocus(ui)
  ui.history[0].reply(page(1, 125))
  await flush()
  await ui.state.turnPage(1)
  ui.history[1].fail(new Error('unavailable'))
  await flush()
  expect(focus.events).toEqual([])

  // Retrying the same URL does not navigate. The active GET is still pending.
  const retry = ui.state.turnPage(1)
  ui.history[2].reply(page(2, 125))
  await flush()
  expect(focus.events).toEqual(['focus', 'start'])
  ui.active[0].reply(empty)
  await retry

  await ui.state.turnPage(1)
  focus.blur()
  ui.history[3].reply(page(3, 125))
  await flush()
  expect(ui.state.displayed.value.page).toBe(3)
  expect(focus.events).toHaveLength(2)
}))

test('a turn corrected by retention moves only when the final displayed page changes', () => withReturn(async () => {
  const ui = setup({ page: '3' })
  const focus = pagingFocus(ui)
  ui.history[0].reply(page(3, 220))
  await flush()
  await ui.state.turnPage(1)
  ui.history[1].reply(page(4, 100))
  await flush()
  expect(ui.queries().page).toBe('2')
  expect(focus.events).toEqual([])
  ui.history[2].reply(page(2, 100))
  await flush()
  expect(focus.events).toEqual(['focus', 'start'])
  ui.active[0].reply(empty)
}))

test.each(['wheel', 'keydown', 'touchmove', 'offset', 'scroll'])(
  'request history retains the reader’s viewport on a corrected turn after %s', reason => withReturn(async ({ browser }) => {
    const ui = setup({ page: '3' })
    const { events } = pagingFocus(ui)
    ui.history[0].reply(page(3, 220))
    await flush()
    browser.scrollY = 2900
    await ui.state.turnPage(1)
    ui.history[1].reply(page(4, 100))
    await flush()
    if (reason === 'offset' || reason === 'scroll') browser.scrollY = 0
    if (reason !== 'offset') browser.dispatchEvent(new Event(reason))
    ui.history[2].reply(page(2, 100))
    await flush()
    expect([ui.state.displayed.value.page, ui.history.length]).toEqual([2, 3])
    expect(events).toEqual([])
    await ui.state.turnPage(-1)
    ui.history[3].reply(page(1, 100))
    await flush()
    expect(events).toEqual(['focus', 'start'])
  }),
)

test.each([true, false])('an active row disappears during a turn, pager stays anchored: %p', anchored =>
  withReturn(async ({ browser }) => {
    const ui = setup()
    const { events } = pagingFocus(ui)
    ui.history[0].reply(page(1, 125))
    await flush()
    browser.scrollY = 2500
    await ui.state.turnPage(1)
    browser.scrollY -= 140
    if (anchored) ui.state.pageControls.value.getBoundingClientRect = () => ({ top: 700 })
    browser.dispatchEvent(new Event('scroll'))
    ui.history[1].reply(page(2, 125))
    await flush()
    expect(events).toEqual(anchored ? ['focus', 'start'] : [])
  }))

test('cancelled request navigation cannot claim an unrelated later page', () => withReturn(async () => {
  const ui = setup()
  const { events } = pagingFocus(ui)
  ui.history[0].reply(page(1, 150))
  await flush()
  spyOn(ui.router, 'replace').mockResolvedValueOnce({ type: 'cancelled' } as never)
  await ui.state.turnPage(1)
  expect(ui.history).toHaveLength(1)
  await ui.navigate({ page: '3' })
  ui.history[1].reply(page(3, 150))
  await flush()
  expect(events).toEqual([])
}))

test('detail tabs preserve filters and page without reloading or following an unrelated request', async () => {
  const list = { page: '2', model: 'saved' }
  const ui = setup({ ...list, tab: 'logs' })
  ui.state.showDetail({ request_id: 'first' })
  await nextTick()
  expect(ui.queries()).toEqual({ ...list, request_id: 'first' })
  ui.state.selectedTab.value = 'logs'
  await nextTick()
  expect(ui.queries()).toEqual({ ...list, request_id: 'first', tab: 'logs' })
  ui.state.selectedTab.value = 'overview'
  await nextTick()
  expect(ui.queries()).toEqual({ ...list, request_id: 'first' })
  ui.state.selectedTab.value = 'timeline'
  await nextTick()
  ui.state.closeDetail()
  await nextTick()
  expect(ui.queries()).toEqual(list)
  expect(ui.history).toHaveLength(1)
  expect(ui.active).toHaveLength(1)
})

function exportFixture() {
  const pinia = createPinia()
  const auth = useAuthStore(pinia)
  auth.state = 'verified'
  const calls: Array<{
    query: URLSearchParams
    signal?: AbortSignal
    reply: (count?: number, total?: number) => void
    fail: (cause: Error) => void
  }> = []
  spyOn(operationsApi, 'exportRequests').mockImplementation((query, signal) =>
    new Promise((resolve, fail) => calls.push({
      query, signal, fail,
      reply(count = 0, total = 0) {
        resolve({ blob: new Blob(['[]']), count, total, truncated: count < total })
      },
    })))
  const download = spyOn(downloads, 'downloadBlob').mockImplementation(() => {})
  async function ready(query: LocationQuery = {}, slot?: ReturnType<typeof createRequestReturn>) {
    const ui = setup(query, pinia, slot)
    ui.history[0].reply(page(query.page === '2' ? 2 : 1, 64))
    await flush()
    return ui
  }
  return { auth, calls, download, ready, toast: useToastStore(pinia), pinia }
}

test('all ten unsubmitted filters block export without changing the active query', async () => {
  const { ready, calls } = exportFixture()
  const { state, queries } = await ready()
  for (const [key, value] of Object.entries({
    model: 'alpha', search: 'alpha', account_id: 'A', key_id: 'K', protocol: 'openai',
    result: 'failed', retried: 'true', min_elapsed_ms: '30000', since: '2026-11-04T00:00', until: '2026-11-05T00:00',
  })) {
    const original = state.filters.value[key]
    state.filters.value[key] = value
    state.exportRows()
    expect(calls).toHaveLength(0)
    state.filters.value[key] = original
    expect(state.exportHint.value).toBe('')
  }
  expect(queries()).toEqual({})
})

test('a new query cannot export until the displayed scope matches, including after a failed read', async () => {
  const { ready, calls, download, toast } = exportFixture()
  const ui = await ready({ model: 'alpha' })
  ui.state.filters.value.model = ''
  await ui.state.apply()
  ui.state.exportRows()
  expect(calls).toHaveLength(0)
  ui.history[1].fail(new Error('retry'))
  await flush()
  ui.state.exportRows()
  expect(calls).toHaveLength(0)
  ui.state.apply()
  await flush()
  ui.history[2].reply(page(1, 0))
  await flush()
  const exporting = ui.state.exportRows()
  expect(calls).toHaveLength(1)
  expect(calls[0].query.has('model')).toBe(false)
  calls[0].reply()
  await exporting
  expect(download).toHaveBeenCalledTimes(1)
  expect(toast.toasts.at(-1)?.message).toContain('0 / 0')
})

test('exact instants, numeric aliases and untouched spaces survive export after a timezone change', () =>
  inTimeZone('America/New_York', async () => {
    const { ready, calls } = exportFixture()
    const raw = { since: '1793510137.500000', until: '1793513737.500001', retried: 'Y', min_elapsed_ms: '3e4', model: 'alpha', search: ' Smith' }
    const ui = await ready({ ...raw, model: ['other', 'alpha'] })
    process.env.TZ = 'UTC'
    ui.state.filters.value.model = ' alpha '
    const exporting = ui.state.exportRows()
    expect(Object.fromEntries(calls[0].query)).toEqual({ ...raw, page: '1', page_size: '50' })
    calls[0].reply()
    await exporting
    ui.state.filters.value.until = '2026-11-01T06:15'
    ui.state.exportRows()
    expect(calls).toHaveLength(1)
  }))

test('a partial native time input with an empty model must not export all rows', async () => {
  const { ready, calls } = exportFixture()
  const { state } = await ready()
  state.filtersForm.value = invalidDates('since')
  state.exportRows()
  expect(calls).toHaveLength(0)
  expect(state.advanced.value).toBe(true)
})

test('the same session can leave and return without restarting a download or changing its filters', async () => {
  const { ready, calls, download, toast } = exportFixture()
  const first = await ready({ model: 'one' })
  const original = first.state.exportRows()
  first.state.exportRows()
  stop?.()
  const next = await ready({ model: 'two' })
  next.state.exportRows()
  expect(calls).toHaveLength(1)
  expect(calls[0].query.get('model')).toBe('one')
  expect(calls[0].signal?.aborted).toBe(false)
  calls[0].reply(1, 64)
  await original
  expect(download).toHaveBeenCalledTimes(1)
  expect(toast.toasts.at(-1)?.type).toBe('warning')
  const retry = next.state.exportRows()
  expect(calls[1].query.get('model')).toBe('two')
  calls[1].fail(new Error('already exporting'))
  await retry
  expect(download).toHaveBeenCalledTimes(1)
  expect(toast.toasts.at(-1)?.message).toBe('already exporting')
  expect(next.state.exportHint.value).toBe('')
})

test.each([true, false])('logout cancels an export and its late receipt cannot release the next one (%p)', async ok => {
  const { ready, calls, auth, download, toast } = exportFixture()
  const initial = await ready()
  const expired = initial.state.exportRows()
  stop?.()
  auth.logout()
  expect(calls[0].signal?.aborted).toBe(true)
  auth.state = 'verified'
  const ui = await ready()
  const current = ui.state.exportRows()
  if (ok) calls[0].reply()
  else calls[0].fail(new Error('stale error'))
  await expired
  ui.state.exportRows()
  expect(calls).toHaveLength(2)
  expect(download).not.toHaveBeenCalled()
  expect(toast.toasts).toHaveLength(0)
  calls[1].reply()
  await current
  expect(download).toHaveBeenCalledTimes(1)
})

// Model completed router transitions, including the destination already being
// current when Vue unmounts the outgoing view. No browser state holds a draft.
async function withReturn(check: (visit: ReturnType<typeof returnFixture>) => Promise<void>) {
  const visit = returnFixture()
  const restoreGlobals = installGlobals({ window: visit.browser, document: new EventTarget() })
  try {
    await check(visit)
  } finally {
    stop?.(); stop = undefined
    restoreGlobals()
  }
}

function returnFixture() {
  const history = { state: { position: 1, current: '', forward: '' } }
  const slot = createRequestReturn()
  const { calls, ready, pinia } = exportFixture()
  const stops: number[] = []
  const browser = Object.assign(new EventTarget(), {
    history, location: { protocol: 'https:' }, setTimeout, scrollY: 0,
    matchMedia: () => Object.assign(new EventTarget(), { matches: true }),
    scrollTo({ top }: { top: number }) { this.scrollY = top; stops.push(top) },
  })
  return {
    browser, stops, history, calls, slot, system: useSystemStore(pinia),
    back(query: LocationQuery = {}) {
      history.state = { current: stringifyQuery(query), position: 1, forward: '/accounts' }
      slot.commit(1, 1)
      return setup(query, pinia, slot)
    },
    async enter(query: LocationQuery = {}, position = 1, forward = '/accounts', traversal = !!forward) {
      slot.commit(position, traversal ? position : position - 1)
      history.state = { current: stringifyQuery(query), position, forward }
      return ready(query, slot)
    },
    leave(position = 2) {
      history.state = { current: '/accounts', position, forward: '' }
      stop?.(); stop = undefined
      expect(history.state).toEqual({ current: '/accounts', position, forward: '' })
    },
  }
}

test('Back restores ten edited controls but lists, active rows and downloads still follow the submitted scope', () =>
  withReturn(async visit => {
    const query = { model: ['ignored', 'alpha'], since: '100.25', retried: 'Y', min_elapsed_ms: '3e4', key_id: 'k1' }
    const { state } = await visit.enter(query)
    const draft = { model: 'draft', account_id: 'other', key_id: 'k2', search: 'new', protocol: 'claude',
      result: 'failed', since: '', until: '2026-11-05T00:00', retried: undefined, min_elapsed_ms: undefined }
    Object.assign(state.filters.value, draft)
    state.advanced.value = state.autoRefresh.value = false
    state.showDetail({ request_id: 'req_a' }, true)
    const detail = { ...query, request_id: 'req_a' }
    visit.history.state.current = stringifyQuery(detail)
    await nextTick()
    visit.leave()
    const back = await visit.enter(detail)
    expect([back.state.advanced.value, back.state.autoRefresh.value]).toEqual([false, false])
    expect(back.state.filters.value).toEqual(draft)
    expect(back.historyParams).toHaveLength(1)
    expect(Object.fromEntries(back.historyParams[0])).toEqual({
      ...query, model: 'alpha', summary: 'true', page: '1', page_size: '50',
    })
    back.active[0].reply({ items: [current], total: 1 })
    await flush()
    expect(back.state.visibleActive.value).toEqual([current])
    back.state.exportRows()
    expect(visit.calls).toHaveLength(0)
    const focusRow = mock()
    back.state.historyResults.value = { focusRow }
    back.state.closeDetail()
    visit.history.state.current = stringifyQuery(query)
    await nextTick()
    expect(focusRow.mock.calls).toEqual([['req_a']])
  }))

test.each(['different path', 'different position', 'fresh branch', 'new session', 'missing position'])(
  'no draft or synthetic focus crosses a %s', reason => withReturn(async visit => {
    const query = { request_id: 'req_a' }
    const first = await visit.enter(query)
    first.state.filters.value.search = 'draft'
    first.state.autoRefresh.value = false
    visit.leave()
    if (reason === 'new session') setToken('')
    const next = await visit.enter(reason === 'different path' ? { ...query, model: 'blue' } : query,
      reason === 'different position' ? 3 : reason === 'missing position' ? NaN : 1, reason === 'fresh branch' ? '' : '/accounts')
    expect(next.state.filters.value.search).toBe('')
    expect(next.state.autoRefresh.value).toBe(true)
    const focusRow = mock()
    next.state.historyResults.value = { focusRow }
    next.state.closeDetail()
    await nextTick()
    expect(focusRow).not.toHaveBeenCalled()
  }))

test('a new link further ahead never borrows or discards the original Back destination', () =>
  withReturn(async visit => {
    const first = await visit.enter()
    first.state.filters.value.search = 'draft'
    visit.leave()
    const later = await visit.enter({}, 3, '')
    expect(later.state.filters.value.search).toBe('')
    visit.leave(2)
    const back = await visit.enter()
    expect(back.state.filters.value.search).toBe('draft')
    back.state.filters.value.search = 'revised'
    visit.leave()
    expect((await visit.enter()).state.filters.value.search).toBe('revised')
  }))

function invalidDates(...fields: string[]) {
  const inputs = fields.map(name => ({ name, validity: { badInput: true }, focus: mock() }))
  return {
    querySelector: (q: string) => q === ':invalid' ? inputs[0] : null,
    querySelectorAll: (q: string) => q === ':invalid' ? inputs : [],
  }
}

test.each(['since', 'until', 'both'])(
  'Back keeps the exact applied bound for partial %p, but honors an explicit clear on the other side', mode =>
    inTimeZone('UTC', () => withReturn(async visit => {
      const fields = mode === 'both' ? ['since', 'until'] : [mode]
      const raw = { since: '1793510137.500000', until: '1793513737.500001' }
      const first = await visit.enter(raw)
      Object.assign(first.state.filters.value, { since: '', until: '', search: 'draft' })
      first.state.filtersForm.value = invalidDates(...fields)
      visit.leave()
      process.env.TZ = 'America/New_York'
      const { state, history, queries } = await visit.enter(raw)
      expect(state.exportHint.value).toContain('未能恢复')
      state.exportRows()
      expect(visit.calls).toHaveLength(0)
      const expected: LocationQuery = { search: 'draft' }
      for (const key of ['since', 'until'] as const) {
        if (fields.includes(key)) expected[key] = raw[key]
        expect(state.filters.value[key]).toBe(fields.includes(key) ? '2026-11-01T01:15' : '')
      }
      await state.apply()
      expect(queries()).toEqual(expected)
      expect(state.exportHint.value).toContain('未能恢复')
      history.at(-1)!.reply(page(1, 0))
      await flush()
      expect(state.exportHint.value).toBe('')
    })))

test('a native minute-step error is still an editable draft on Back', () =>
  withReturn(async visit => {
    const raw = { since: '1793510137.500000' }
    const first = await visit.enter(raw)
    const draft = '2026-11-14T13:11:24'
    first.state.filters.value.since = draft
    first.state.filtersForm.value = invalidDates('since')
    visit.leave()
    const { state } = await visit.enter(raw)
    expect(state.filters.value.since).toBe(draft)
    expect(state.exportHint.value).toContain('未能恢复')
    state.exportRows()
    expect(visit.calls).toHaveLength(0)
  }))

test.each(['partial time', 'large draft', 'large URL'])('%s on exit blocks export until explicit review, even across another trip',
  reason => withReturn(async visit => {
    const query = reason === 'large URL' ? { extra: 'x'.repeat(8193) } : {}
    const first = await visit.enter(query)
    if (reason === 'partial time') first.state.filtersForm.value = invalidDates('since')
    if (reason === 'large draft') first.state.filters.value.search = '🌍'.repeat(4097)
    visit.leave()
    const back = await visit.enter(query)
    expect(back.state.exportHint.value).toContain('未能恢复')
    back.state.exportRows()
    visit.leave()
    const { state, history, active } = await visit.enter(query)
    state.exportRows()
    expect(visit.calls).toHaveLength(0)
    const reset = state.reset()
    await nextTick()
    history.at(-1)?.reply(page(1, 50))
    active[0].reply(empty)
    await reset
    expect(state.exportHint.value).toBe('')
  }))

test('Back reprojects only untouched bounds; a draft colliding with the new local minute still blocks export', () =>
  inTimeZone('UTC', () => withReturn(async visit => {
    const query = { since: '1793510137.500000', until: '1793513737.500001' }
    const first = await visit.enter(query)
    first.state.filters.value.since = '2026-11-01T01:15'
    visit.leave()
    process.env.TZ = 'America/New_York'
    const { state } = await visit.enter(query)
    expect(state.filters.value).toMatchObject({ since: '2026-11-01T01:15', until: '2026-11-01T01:15' })
    state.exportRows()
    expect(visit.calls).toHaveLength(0)
    expect(state.params().get('until')).toBe(query.until)
    await state.apply()
    expect(state.params().get('since')).toBe('1793510100')
    expect(state.params().get('until')).toBe(query.until)
  })))

test.each(['offline', 'short page'])('a failed confirmation never unlocks an earlier successful result for export: %s', mode =>
  withReturn(async visit => {
    const first = await visit.enter()
    first.state.filters.value.model = 'x'.repeat(8193)
    visit.leave()
    const ui = await visit.enter()
    const failed = ui.state.apply()
    await nextTick()
    if (mode === 'offline') ui.history[1].fail(new Error('offline'))
    else ui.history[1].reply({ ...page(1, 1), items: [] })
    ui.active[0].reply(empty)
    await failed
    ui.state.exportRows()
    expect(visit.calls).toHaveLength(0)
    ui.state.filters.value.model = 'alpha'
    await ui.state.apply()
    ui.state.exportRows()
    expect(visit.calls).toHaveLength(0)
    ui.history[2].reply(page(1, 3))
    await flush()
    expect(ui.state.exportHint.value).toBe('')
    expect(ui.state.params().get('model')).toBe('alpha')
  }))

test.each(['detail', 'identical URL', 'different scope'])('direct Back swaps controls on the reused request view: %s', reason =>
  withReturn(async visit => {
    const firstQuery = reason === 'different scope' ? { model: ['old', 'alpha'], since: '1793510137.500000' } : {}
    const first = await visit.enter(firstQuery)
    const detail = { ...firstQuery, request_id: 'req_a' }
    first.state.filters.value.search = 'draft A'
    first.state.autoRefresh.value = false
    first.state.advanced.value = true
    first.state.showDetail({ request_id: 'req_a' }, true)
    visit.history.state.current = stringifyQuery(detail)
    await nextTick()
    visit.leave()

    const later = reason === 'identical URL' ? detail : {}
    const ui = await visit.enter({ ...later }, 3, '')
    ui.state.filters.value.model = 'draft B'
    const focusRow = mock()
    ui.state.historyResults.value = { focusRow }
    const jump = async (position: number) => {
      const query = position === 1 ? detail : later
      visit.history.state = { position, current: stringifyQuery(query), forward: position === 1 ? '/accounts' : '' }
      await ui.navigate({ ...query }, true)
    }

    await jump(1)
    expect(ui.state.filters.value.search).toBe('draft A')
    expect([ui.state.autoRefresh.value, ui.state.advanced.value]).toEqual([false, true])
    if (reason === 'different scope') {
      expect(ui.historyParams[1].getAll('model')).toEqual(['alpha'])
      expect(ui.historyParams[1].get('since')).toBe('1793510137.500000')
      expect(ui.historyParams[1].has('search')).toBe(false)
    }
    ui.state.exportRows()
    ui.state.filters.value.search = 'revised'
    await jump(3)
    expect([ui.state.filters.value.model, ui.state.filters.value.search]).toEqual(['draft B', ''])
    expect([ui.state.autoRefresh.value, ui.state.advanced.value]).toEqual([true, false])
    ui.state.exportRows()
    expect(focusRow).not.toHaveBeenCalled()
    await jump(1)
    expect(ui.state.filters.value.search).toBe('revised')
    expect(ui.history).toHaveLength(reason === 'different scope' ? 4 : 1)
    if (reason === 'different scope') {
      expect(ui.history.slice(1).map(r => r.signal?.aborted)).toEqual([true, true, false])
      ui.history[3].reply(page(1, 30))
      await flush()
    }
    ui.state.exportRows()
    expect(visit.calls).toHaveLength(0)
    expect([ui.options.length, ui.active.length]).toEqual([1, 1])
    ui.state.closeDetail()
    visit.history.state.current = stringifyQuery(firstQuery)
    await nextTick()
    expect(focusRow.mock.calls).toEqual([['req_a']])
  }))

test.each(['partial', 'oversize', 'long address'])('a %s review survives direct traversal in both directions', reason =>
  withReturn(async visit => {
    const query = reason === 'long address' ? { other: 'y'.repeat(8200) } : {}
    const first = await visit.enter(query)
    if (reason === 'partial') first.state.filtersForm.value = invalidDates('since')
    if (reason === 'oversize') first.state.filters.value.model = 'x'.repeat(8200)
    visit.leave()
    const ui = await visit.enter({}, 3, '')
    ui.state.filtersForm.value = invalidDates('since')
    visit.history.state = { position: 1, current: stringifyQuery(query), forward: '/accounts' }
    await ui.navigate({ ...query }, true)
    ui.state.filtersForm.value = undefined
    expect(ui.state.exportHint.value).toContain('未能恢复')
    ui.state.exportRows()
    visit.history.state = { position: 3, current: '', forward: '' }
    await ui.navigate({}, true)
    expect(ui.state.exportHint.value).toContain('未能恢复')
    ui.state.exportRows()
    expect(visit.calls).toHaveLength(0)
    expect(ui.history).toHaveLength(1)
  }))

test.each(['new session', 'new branch', 'other URL'])('a reused view refuses a displaced draft: %s', reason =>
  withReturn(async visit => {
    const first = await visit.enter()
    first.state.filters.value.search = 'first'
    visit.leave()
    const ui = await visit.enter({}, 3, '')
    ui.state.filters.value.search = 'later'
    visit.history.state = { position: 1, current: '', forward: '/accounts' }
    await ui.navigate({}, true)
    expect(ui.state.filters.value.search).toBe('first')
    if (reason === 'new session') setToken('')
    const query = reason === 'other URL' ? { request_id: 'another' } : {}
    visit.history.state = { position: reason === 'new branch' ? 2 : 3, current: stringifyQuery(query), forward: '' }
    await ui.navigate(query)
    if (reason === 'new branch') {
      visit.history.state.position++
      await ui.navigate({})
    }
    expect(ui.state.filters.value.search).toBe('')
  }))

test('switching entries does not retarget an in-flight export or let its receipt unlock draft filters', () =>
  withReturn(async visit => {
    const first = await visit.enter()
    first.state.filters.value.model = 'draft A'
    visit.leave()
    const ui = await visit.enter({ model: 'submitted' }, 3, '')
    const exporting = ui.state.exportRows()
    visit.history.state = { position: 1, current: '', forward: '/accounts' }
    await ui.navigate({}, true)
    ui.history[1].reply(page(1, 50))
    visit.calls[0].reply()
    await exporting
    await flush()
    ui.state.exportRows()
    expect(visit.calls).toHaveLength(1)
    expect(visit.calls[0].query.getAll('model')).toEqual(['submitted'])
    expect(ui.state.filters.value.model).toBe('draft A')
  }))

test.each(['push', 'Forward'])('one step to the same position and URL: %s', method =>
  withReturn(async visit => {
    const ui = await visit.enter({ model: 'alpha' })
    ui.state.filters.value.search = 'older'
    visit.history.state = { position: 2, current: '', forward: '' }
    await ui.navigate({})
    ui.state.filters.value.search = 'later'
    ui.state.autoRefresh.value = false
    visit.history.state = { position: 1, current: 'model=alpha', forward: '/requests' }
    await ui.navigate({ model: 'alpha' }, true)
    expect(ui.state.filters.value.search).toBe('older')
    visit.history.state = { position: 2, current: '', forward: '' }
    await ui.navigate({}, method === 'Forward')
    expect(ui.state.filters.value.search).toBe(method === 'Forward' ? 'later' : '')
    expect(ui.state.autoRefresh.value).toBe(method === 'push')
  }))

test.each(['partial date', 'oversized draft', 'draft', 'submitted'])('nested request exits keep the older %s independent of a later visit', reason =>
  withReturn(async visit => {
    const query = { model: ['ignored', 'alpha'], since: '1793510137.500000', key_id: 'k1', retried: 'YES' }
    const first = await visit.enter(query)
    first.state.autoRefresh.value = false
    if (reason === 'partial date') first.state.filtersForm.value = invalidDates('since')
    if (reason === 'oversized draft') first.state.filters.value.model = 'X'.repeat(8193)
    if (reason === 'draft') first.state.filters.value.model = 'draft A'
    visit.leave(2)

    const second = await visit.enter(query, 3, '')
    second.state.filters.value.model = 'draft B'
    visit.leave(4)
    const later = await visit.enter(query, 3)
    expect(later.state.filters.value.model).toBe('draft B')
    later.state.exportRows()
    later.state.filters.value.model = 'revised B'
    visit.leave(2)
    const back = await visit.enter(query, 1)
    expect(back.state.autoRefresh.value).toBe(false)
    expect(back.state.filters.value.model).toBe(reason === 'draft' ? 'draft A' : 'alpha')
    expect(back.historyParams[0].getAll('model')).toEqual(['alpha'])
    expect(back.historyParams[0].get('since')).toBe(query.since)
    if (reason === 'submitted') {
      const download = back.state.exportRows()
      expect(visit.calls[0].query.get('since')).toBe(query.since)
      expect(visit.calls[0].query.getAll('model')).toEqual(['alpha'])
      visit.calls[0].reply()
      await download
    } else {
      if (reason !== 'draft') expect(back.state.exportHint.value).toContain('未能恢复')
      back.state.exportRows()
      expect(visit.calls).toHaveLength(0)
    }
    visit.leave(2)
    const forward = await visit.enter(query, 3, '', true)
    expect(forward.state.filters.value.model).toBe('revised B')
    expect(forward.state.autoRefresh.value).toBe(true)
    expect(forward.state.exportHint.value).toContain('已修改')
  }))

test('a fifth exit evicts the oldest request draft, not its export protection', () =>
  withReturn(async visit => {
    for (let i = 1; i <= 9; i += 2) {
      const view = await visit.enter({}, i, '')
      view.state.filters.value.search = 'draft ' + i
      visit.leave(i + 1)
    }
    for (let i = 9; i >= 3; i -= 2) {
      const returned = await visit.enter({}, i)
      expect(returned.state.filters.value.search).toBe('draft ' + i)
      visit.leave(i - 1)
    }
    const oldest = await visit.enter()
    expect(oldest.state.filters.value.search).toBe('')
    expect(oldest.state.autoRefresh.value).toBe(false)
    expect(oldest.state.exportHint.value).toContain('未能恢复')
    oldest.state.exportRows()
    expect(visit.calls).toHaveLength(0)
    const reset = oldest.state.reset()
    await nextTick()
    oldest.history.at(-1)?.reply(page(1, 8))
    oldest.active[0].reply(empty)
    await reset
    expect(oldest.state.exportHint.value).toBe('')
  }))

test('a new branch through unrelated screens forgets displaced drafts but preserves the earlier entry', () =>
  withReturn(async visit => {
    const first = await visit.enter()
    first.state.filters.value.search = 'kept'
    visit.leave(2)
    const second = await visit.enter({}, 4, '')
    second.state.filters.value.search = 'gone'
    visit.leave(2)
    visit.slot.commit(3, 2)
    const fresh = await visit.enter({}, 4, '/accounts')
    expect(fresh.state.filters.value.search).toBe('')
    visit.leave(2)
    expect((await visit.enter()).state.filters.value.search).toBe('kept')
  }))

test('an accepted empty list renders with the final hint, not another loading placeholder', async () => {
  const { state, history } = setup()
  const frames: boolean[] = []
  const unwatch = watch(state.displayed, () => frames.push(state.loading.value), { flush: 'post' })
  history[0].reply(page(1, 0))
  await flush()
  unwatch()
  expect(frames).toEqual([false])
})

test('a cold Back restores only the submitted page without waiting for options or exporting its draft', () =>
  withReturn(async visit => {
    const query = { model: 'alpha' }
    const first = await visit.enter(query)
    first.state.filters.value.model = 'draft'
    visit.browser.scrollY = 720
    visit.leave()
    visit.browser.scrollY = 0
    const ui = visit.back(query)
    await nextTick()
    expect(visit.stops).toEqual([])
    expect(ui.historyParams[0].get('model')).toBe('alpha')
    expect(ui.state.filters.value.model).toBe('draft')
    ui.history[0].reply(page(1, 64))
    await flush()
    expect(visit.stops).toEqual([720])
    ui.state.exportRows()
    expect(visit.calls).toHaveLength(0)
    ui.options[0].reply(opts)
    ui.active[0].reply(empty)
    await flush()
    expect(visit.stops).toEqual([720])
    expect(ui.history).toHaveLength(1)
  }))

test.each(['same', 'model', 'page'])('direct %s jump waits for matching results and keeps the other position', kind =>
  withReturn(async visit => {
    const first = await visit.enter()
    first.state.filters.value.search = 'draft'
    visit.browser.scrollY = 850
    visit.leave()
    visit.browser.scrollY = 0
    const next = kind === 'model' ? { model: 'alpha' } : kind === 'page' ? { page: '2' } : {}
    const ui = await visit.enter(next, 3, '')
    visit.browser.scrollY = 123
    visit.history.state = { position: 1, current: '', forward: '/accounts' }
    await ui.navigate({}, true)
    if (kind !== 'same') {
      expect(visit.browser.scrollY).toBe(0)
      ui.history.at(-1)?.reply(page(1, 75))
      await flush()
    }
    expect(visit.browser.scrollY).toBe(850)
    expect(ui.state.filters.value.search).toBe('draft')
    visit.history.state = { position: 3, current: stringifyQuery(next), forward: '' }
    await ui.navigate(next, true)
    if (kind !== 'same') {
      ui.history.at(-1)?.reply(page(kind === 'page' ? 2 : 1, 75))
      await flush()
    }
    expect(visit.browser.scrollY).toBe(123)
    expect(ui.state.filters.value.search).toBe('')
    expect(ui.history).toHaveLength(kind === 'same' ? 1 : 3)
  }))

test('rapid Forward preserves a pending Back, not the short placeholder', () =>
  withReturn(async visit => {
    await visit.enter()
    visit.browser.scrollY = 800
    visit.leave()
    visit.browser.scrollY = 0
    const early = visit.back()
    await nextTick()
    visit.leave()
    expect(early.history[0].signal?.aborted).toBe(true)
    await visit.enter()
    expect(visit.stops).toEqual([800])
  }))

test.each(['wheel', 'input', 'scroll', 'filters', 'detail', 'failure', 'session', 'clear', 'correction'])(
  'do not scroll a late or superseded list after %s', reason => withReturn(async visit => {
    const query = reason === 'correction' ? { page: '2' } : {}
    await visit.enter(query)
    visit.browser.scrollY = 800
    visit.leave()
    visit.browser.scrollY = 0
    const ui = visit.back(query)
    await nextTick()
    if (reason === 'session') setToken('')
    if (reason === 'clear') visit.system.historyGeneration++
    if (reason === 'filters') {
      visit.history.state.current = 'model=new'
      await ui.navigate({ model: 'new' })
    }
    if (reason === 'detail') {
      visit.history.state.current = 'request_id=opened'
      ui.state.showDetail({ request_id: 'opened' })
    }
    if (reason === 'failure') {
      ui.history[0].fail(new Error('offline'))
      await flush()
      void ui.state.load()
    }
    if (reason === 'correction') {
      visit.history.state.current = 'page=1'
      ui.history[0].reply(page(2, 9))
      await flush()
      expect(ui.historyParams[1].get('page')).toBe('1')
    }
    if (['wheel', 'input', 'scroll'].includes(reason)) {
      if (reason === 'scroll') visit.browser.scrollY = 90
      visit.browser.dispatchEvent(new Event(reason))
      visit.browser.scrollY = 0
    }
    await nextTick()
    ui.history.at(-1)?.reply(page(1, 9))
    await flush()
    expect(visit.stops).toEqual([])
  }))

test('a pending page turn must not save the previous page offset for its destination', () =>
  withReturn(async visit => {
    const ui = await visit.enter()
    visit.browser.scrollY = 800
    visit.history.state.current = 'page=2'
    await ui.navigate({ page: '2' })
    visit.leave()
    visit.browser.scrollY = 0
    const back = visit.back({ page: '2' })
    back.history[0].reply(page(2, 80))
    await flush()
    expect(visit.stops).toEqual([])
  }))

const running = { items: [current], total: 1 }
async function fromActive(visit: ReturnType<typeof returnFixture>, model = 'alpha', end = false, historyTop = end ? -20 : 250) {
  const query = { model }
  const first = await visit.enter(query)
  first.active[0].reply(running)
  await flush()
  first.state.filters.value.search = 'draft'
  // Keep the active panel in view except at the end of a long list.
  first.state.historySection.value = { getBoundingClientRect: () => ({ top: historyTop }) }
  Object.assign(visit.browser, { scrollY: 1250, innerHeight: 880 })
  Object.assign(document, { documentElement: { scrollHeight: 1250 + 880 + (end ? 0 : 1) } })
  visit.leave()
  visit.browser.scrollY = 0
  return visit.back(query)
}

test.each(['history', 'active', 'snapshot', 'empty', 'finished', 'rapid', 'filtered', 'end'])(
  'return once with the active section and matching page: %s', kind => withReturn(async visit => {
    const model = kind === 'filtered' ? 'other' : 'alpha'
    let ui = await fromActive(visit, model, kind === 'end')
    const list = page(1, 75, kind === 'finished' ? [saved] : [])
    if (kind === 'active') ui.active[0].reply(running)
    else if (kind === 'snapshot') ui.state.displayed.value = { ...list, scope: ui.state.submitted.value.scope }
    else ui.history[0].reply(list)
    await flush()
    expect(visit.stops).toEqual(['filtered', 'end'].includes(kind) ? [1250] : [])
    if (kind === 'rapid') {
      visit.leave()
      expect(ui.active[0].signal?.aborted).toBe(true)
      ui = visit.back({ model })
      ui.history[0].reply(list)
      await flush()
      expect(visit.stops).toEqual([])
    }
    if (kind === 'active') ui.history[0].reply(list)
    else ui.active[0].reply(kind === 'empty' ? empty : running)
    await flush()
    expect(visit.stops).toEqual([1250])
    expect(ui.state.visibleActive.value).toEqual(['empty', 'finished', 'filtered'].includes(kind) ? [] : [current])
    expect(ui.state.filters.value.search).toBe('draft')
    ui.state.exportRows()
    expect(visit.calls).toHaveLength(0)
    if (kind === 'snapshot') ui.history[0].reply(list)
    ui.options[0].reply(opts)
    await flush()
    expect(visit.stops).toEqual([1250])
    expect([ui.history.length, ui.options.length, ui.active.length]).toEqual([1, 1, 1])
  }))

test.each(['active failure', 'incomplete failure', 'history failure', 'snapshot failure', 'wheel', 'edit', 'focusin', 'blur', 'entry', 'clear', 'session', 'leave', 'detail'])(
  'do not reclaim scroll while waiting for active after %s', kind => withReturn(async visit => {
    const ui = await fromActive(visit)
    if (kind === 'snapshot failure') {
      ui.state.displayed.value = { ...page(1, 65), scope: ui.state.submitted.value.scope }
      await nextTick()
    }
    if (kind === 'history failure' || kind === 'snapshot failure') ui.history[0].fail(new Error('offline'))
    else ui.history[0].reply(page(1, 75))
    await flush()
    if (kind === 'entry') visit.history.state.position++
    if (kind === 'clear') visit.system.historyGeneration++
    if (kind === 'session') setToken('')
    if (kind === 'leave') visit.leave()
    if (kind === 'detail') ui.state.showDetail(current, true)
    if (kind === 'focusin') Object.assign(document, { activeElement: { closest: (s: string) => s === 'main' } })
    if (['wheel', 'edit', 'focusin', 'blur'].includes(kind)) visit.browser.dispatchEvent(new Event(kind === 'edit' ? 'input' : kind))
    if (kind === 'active failure') ui.active[0].fail(new Error('offline'))
    else if (kind === 'incomplete failure') ui.active[0].reply({ items: [], total: 1 })
    else ui.active[0].reply(running)
    await flush()
    if (kind.includes('failure')) {
      const retry = ui.state.load()
      ui.history[1].reply(page(1, 75))
      ui.active[1].reply(running)
      await retry
    }
    expect(visit.stops).toEqual([])
  }))

test.each(['snapshot', 'history', 'active first', 'empty', 'failure', 'rapid', 'detail'])(
  'restore within history without waiting for an offscreen active panel: %s', kind => withReturn(async visit => {
    const first = await visit.enter()
    first.active[0].reply(running)
    await flush()
    const query = kind === 'detail' ? { request_id: 'row_41' } : {}
    if (kind === 'detail') {
      first.state.showDetail({ request_id: 'row_41' }, true)
      visit.history.state.current = stringifyQuery(query)
      await nextTick()
    }
    // Screen position of the section, not its absolute document offset.
    first.state.historySection.value = { getBoundingClientRect: () => ({ top: -2000.5 }) }
    Object.assign(visit.browser, { scrollY: 2850, innerHeight: 880 })
    Object.assign(document, { documentElement: { scrollHeight: 4050 } })
    visit.leave()
    visit.browser.scrollY = 0
    let ui = kind === 'detail' ? await visit.enter({}, 3, '') : visit.back(query)
    if (kind === 'rapid') {
      await nextTick()
      visit.leave()
      expect(ui.history[0].signal?.aborted).toBe(true)
      ui = visit.back(query)
    }
    const focusRow = mock(() => true)
    const measure = mock(() => ({ top: (kind === 'active first' ? 900.5 : 600.5) - visit.browser.scrollY }))
    ui.state.historySection.value = { getBoundingClientRect: measure }
    ui.state.historyResults.value = { focusRow }
    if (kind === 'detail') {
      // A direct traversal reuses the already rendered history under the dialog.
      visit.history.state = { current: stringifyQuery(query), position: 1, forward: '/accounts' }
      await ui.navigate(query, true)
    }
    if (kind === 'snapshot') ui.state.displayed.value = { ...page(1, 50), scope: ui.state.submitted.value.scope }
    if (kind === 'active first') ui.active[0].reply(running)
    if (kind !== 'snapshot' && kind !== 'detail') ui.history[0].reply(page(1, 50))
    await flush()
    const expected = kind === 'active first' ? 2901 : 2601
    expect(visit.stops).toEqual([expected])
    if (kind === 'detail') {
      ui.state.closeDetail()
      visit.history.state.current = ''
      await nextTick()
      expect(focusRow.mock.calls).toEqual([['row_41']])
    }
    visit.browser.scrollY = 2200
    visit.browser.dispatchEvent(new Event('scroll'))
    if (kind === 'failure') ui.active[0].fail(new Error('offline'))
    else if (kind !== 'active first') ui.active[0].reply(kind === 'empty' ? empty : running)
    if (kind === 'snapshot') ui.history[0].reply(page(1, 50))
    ui.options[0].reply(opts)
    await flush()
    expect(visit.browser.scrollY).toBe(2200)
    expect(visit.stops).toEqual([expected])
    expect(measure).toHaveBeenCalledTimes(1)
    expect([ui.history.length, ui.options.length, ui.active.length]).toEqual([1, 1, 1])
  }))

test.each(['focusin', 'wheel', 'wrong entry', 'clear', 'failure'])(
  'cancel deep history restoration before measuring the returned list: %s', reason => withReturn(async visit => {
    const ui = await fromActive(visit, 'alpha', false, -20)
    const measure = mock(() => ({ top: 500 }))
    ui.state.historySection.value = { getBoundingClientRect: measure }
    if (reason === 'wrong entry') visit.history.state.position++
    if (reason === 'clear') visit.system.historyGeneration++
    if (reason === 'focusin') Object.assign(document, { activeElement: { closest: () => ({}) } })
    if (reason === 'focusin' || reason === 'wheel') visit.browser.dispatchEvent(new Event(reason))
    if (reason === 'failure') ui.history[0].fail(new Error('offline'))
    else ui.history[0].reply(page(1, 50))
    ui.active[0].reply(running)
    await flush()
    expect(measure).not.toHaveBeenCalled()
    expect(visit.stops).toEqual([])
  }))

test('two visits to one URL reuse rows but have independent offsets as the active panel comes and goes', () =>
  withReturn(async visit => {
    const first = await visit.enter()
    first.active[0].reply(empty)
    await flush()
    Object.assign(visit.browser, { innerHeight: 880 })
    Object.assign(document, { documentElement: { scrollHeight: 4050 } })
    first.state.historySection.value = { getBoundingClientRect: () => ({ top: -1800 }) }
    visit.browser.scrollY = 2300
    visit.leave()
    visit.browser.scrollY = 0
    const ui = await visit.enter({}, 3, '')
    ui.active[0].reply(running)
    await flush()
    ui.state.historySection.value = { getBoundingClientRect: () => ({ top: (ui.state.activeSection.value ? 700 : 500) - visit.browser.scrollY }) }
    visit.browser.scrollY = 1600
    const displayed = ui.state.displayed.value
    visit.history.state = { current: '', position: 1, forward: '/accounts' }
    await ui.navigate({}, true)
    expect(visit.browser.scrollY).toBe(2500)
    expect(ui.state.displayed.value).toBe(displayed)
    expect(ui.history).toHaveLength(1)
    ui.state.active.value = []
    await nextTick()
    visit.history.state = { current: '', position: 3, forward: '' }
    await ui.navigate({}, true)
    expect(visit.browser.scrollY).toBe(1400)
    expect(ui.state.displayed.value).toBe(displayed)
    expect([ui.history.length, ui.options.length, ui.active.length]).toEqual([1, 1, 1])
  }))

function historyTable(scrollLeft = 0) {
  return Object.assign(new EventTarget(), { scrollLeft })
}

test.each(['deep', 'top', 'snapshot', 'rapid', 'rtl', 'cards', 'empty'])(
  'restore a table offset once on the matching request history visit: %s', kind => withReturn(async visit => {
    const first = await visit.enter()
    const left = kind === 'rtl' ? -29.5 : 101
    first.state.historyResults.value = { table: historyTable(left) }
    first.state.historySection.value = { getBoundingClientRect: () => ({ top: -2000.5 }) }
    visit.browser.scrollY = kind === 'top' || kind === 'rapid' ? 0 : 2700
    const top = visit.browser.scrollY
    visit.leave()
    visit.browser.scrollY = 0
    if (kind === 'rapid') {
      const ui = visit.back()
      await nextTick()
      visit.leave()
      expect(ui.history[0].signal?.aborted).toBe(true)
    }
    const ui = visit.back()
    const table = historyTable()
    ui.state.historySection.value = { getBoundingClientRect: () => ({ top: 500.5 }) }
    ui.state.historyResults.value = { table: kind === 'cards' || kind === 'empty' ? undefined : table }
    if (kind === 'snapshot') {
      ui.state.displayed.value = { ...page(1, 50), scope: ui.state.submitted.value.scope }
      await nextTick()
      expect(table.scrollLeft).toBe(left)
      table.scrollLeft = 15
    }
    ui.history[0].reply(page(1, kind === 'empty' ? 0 : 50))
    await flush()
    expect(table.scrollLeft).toBe(kind === 'snapshot' ? 15 : ['cards', 'empty'].includes(kind) ? 0 : left)
    expect(visit.stops).toEqual(top ? [2501] : [])
    ui.state.historyResults.value = { table }
    table.scrollLeft = 7
    ui.active[0].reply(running)
    ui.options[0].reply(opts)
    await flush()
    expect(table.scrollLeft).toBe(7)
  }))

test.each(['moved', 'back to zero', 'focus', 'session', 'clear', 'failure', 'filters', 'pending page'])(
  'do not apply a delayed table offset after %s', kind => withReturn(async visit => {
    const first = await visit.enter()
    first.state.historyResults.value = { table: historyTable(82) }
    first.active[0].reply(running)
    await flush()
    const query = kind === 'pending page' ? { page: '2' } : {}
    if (kind === 'pending page') {
      visit.history.state.current = stringifyQuery(query)
      await first.navigate(query)
    }
    visit.browser.scrollY = 330
    visit.leave()
    visit.browser.scrollY = 0
    const ui = visit.back(query)
    const table = historyTable()
    ui.state.historyResults.value = { table }
    if (kind === 'failure') {
      ui.history[0].fail(new Error('offline'))
      await flush()
      void ui.state.load()
    }
    if (kind === 'filters') {
      visit.history.state.current = 'model=new'
      await ui.navigate({ model: 'new' })
    }
    if (kind === 'session') setToken('')
    if (kind === 'clear') visit.system.historyGeneration++
    await nextTick()
    ui.history.at(-1)?.reply(page(Number(query.page ?? 1), 75))
    await flush()
    expect(table.scrollLeft).toBe(0)
    if (kind === 'focus') {
      Object.assign(document, { activeElement: { closest: () => ({}) } })
      visit.browser.dispatchEvent(new Event('focusin'))
    }
    if (kind === 'moved') table.scrollLeft = 57
    if (kind === 'back to zero') {
      table.scrollLeft = 57
      table.dispatchEvent(new Event('scroll'))
      table.scrollLeft = 0
    }
    ui.active.at(-1)?.reply(running)
    await flush()
    expect(table.scrollLeft).toBe(kind === 'moved' ? 57 : 0)
    expect(visit.stops).toEqual([])
  }))

test.each([0, 71])('direct traversals keep two offsets for the same table, including %i', left =>
  withReturn(async visit => {
    const first = await visit.enter()
    first.state.historyResults.value = { table: historyTable(left) }
    visit.leave()
    const ui = await visit.enter({}, 3, '')
    const table = historyTable(35)
    ui.state.historyResults.value = { table }
    for (const position of [1, 3, 1, 3]) {
      visit.history.state = { position, current: '', forward: position === 1 ? '/accounts' : '' }
      await ui.navigate({}, true)
      expect(table.scrollLeft).toBe(position === 1 ? left : 35)
    }
    expect([ui.history.length, ui.options.length, ui.active.length]).toEqual([1, 1, 1])
    expect(visit.stops).toEqual([])
  }))

async function coldDetail(visit: ReturnType<typeof returnFixture>, list: LocationQuery = { model: 'alpha' }) {
  const first = await visit.enter(list)
  const detail = { ...list, request_id: 'req_a' }
  first.state.filters.value.search = 'draft'
  first.state.showDetail({ request_id: 'req_a' }, true)
  visit.history.state.current = stringifyQuery(detail)
  await nextTick()
  visit.leave()
  const back = visit.back(detail)
  const focus = mock()
  const anchor = mock()
  back.state.historySection.value = { focus: anchor, matches: () => anchor.mock.calls.length === 1 }
  // Like the real component, a button is focusable only after its row appears.
  back.state.historyResults.value = {
    focusRow(id: string) {
      if (!back.state.rows.value.some((row: RequestSummary) => row.request_id === id)) return false
      focus(id)
      return true
    },
  }
  await nextTick()
  const close = async () => {
    back.state.closeDetail()
    visit.history.state.current = stringifyQuery(list)
    await nextTick()
  }
  return { ...back, focus, anchor, close, list }
}

test.each([800, 0])('delayed focus compares against its registration offset at %i', end =>
  withReturn(async visit => {
    const ui = await coldDetail(visit)
    visit.browser.scrollY = 800
    await ui.close()
    visit.browser.scrollY = end
    ui.history[0].reply(page(1, 50, [saved]))
    await flush()
    expect(ui.focus.mock.calls).toEqual(end === 800 ? [['req_a']] : [])
  }))

test.each(['first', 'second', 'tab', 'closing panel', 'stale scope', 'stale page'])('return focus once after the cold list renders: %s', kind =>
  withReturn(async visit => {
    const number = kind === 'second' ? 2 : 1
    const ui = await coldDetail(visit, { model: 'alpha', page: String(number) })
    if (kind === 'tab') {
      ui.state.selectedTab.value = 'timeline'
      visit.history.state.current = stringifyQuery({ ...ui.list, request_id: 'req_a', tab: 'timeline' })
      await nextTick()
    }
    if (kind === 'stale scope' || kind === 'stale page') {
      ui.state.displayed.value = {
        ...page(kind === 'stale page' ? 2 : 1, 70, [saved]),
        scope: kind === 'stale page' ? ui.state.submitted.value.scope : '{}',
      }
    }
    if (kind === 'closing panel') Object.assign(document, { activeElement: { closest: () => ({}) } })
    await ui.close()
    expect(ui.anchor.mock.calls).toEqual([[{ preventScroll: true }]])
    expect(ui.focus).not.toHaveBeenCalled()
    expect(ui.historyParams).toHaveLength(1)
    expect(ui.historyParams[0].get('model')).toBe('alpha')
    expect(ui.historyParams[0].has('search')).toBe(false)
    const result = page(number, 70, [saved])
    ui.history[0].reply(result)
    await flush()
    expect(ui.focus.mock.calls).toEqual([['req_a']])
    expect(ui.state.filters.value.search).toBe('draft')
    ui.state.exportRows()
    expect(visit.calls).toHaveLength(0)
    ui.options[0].reply(opts)
    ui.active[0].reply(empty)
    void ui.state.load()
    ui.history[1].reply(result)
    await flush()
    expect(ui.focus).toHaveBeenCalledTimes(1)
    expect(visit.stops).toEqual([])
  }))

test.each(['wheel', 'touchstart', 'pointerdown', 'click', 'input', 'keydown', 'scroll', 'focusin', 'focused', 'blur', 'lost focus',
  'clear', 'earlier clear', 'session', 'failure', 'retry', 'entry', 'path', 'same URL', 'other model', 'other page',
  'new detail', 'unmounted'])('a returned dialog cannot claim focus after %s', reason =>
  withReturn(async visit => {
    const ui = await coldDetail(visit)
    if (reason === 'focused') Object.assign(document, { activeElement: { closest: () => null } })
    if (reason === 'earlier clear') visit.system.historyGeneration++
    await ui.close()
    if (reason === 'session') setToken('')
    if (reason === 'clear') visit.system.historyGeneration++
    if (reason === 'lost focus') ui.state.historySection.value.matches = () => false
    if (reason === 'entry') visit.history.state.position++
    if (reason === 'path') visit.history.state.current = 'changed'
    if (reason === 'unmounted') visit.leave()
    if (reason === 'failure') {
      ui.history[0].fail(new Error('offline'))
      await flush()
      void ui.state.load()
    }
    if (reason === 'retry') void ui.state.load()
    if (['same URL', 'other model', 'other page', 'new detail'].includes(reason)) {
      const query = { ...ui.list }
      if (reason === 'same URL') visit.history.state.position++
      if (reason === 'other model') query.model = 'beta'
      if (reason === 'other page') query.page = '2'
      if (reason === 'new detail') query.request_id = 'other'
      visit.history.state.current = stringifyQuery(query)
      await ui.navigate(query, true)
    }
    if (reason === 'scroll') visit.browser.scrollY = 8
    if (['wheel', 'touchstart', 'pointerdown', 'click', 'input', 'keydown', 'scroll', 'focusin', 'blur'].includes(reason))
      visit.browser.dispatchEvent(new Event(reason))
    visit.browser.scrollY = 0
    await nextTick()
    ui.history.at(-1)?.reply(page(reason === 'other page' ? 2 : 1, 70, [saved]))
    await flush()
    expect(ui.focus).not.toHaveBeenCalled()
  }))

test.each(['right', 'left', 'zoom', 'partial', 'visible', 'clipped', 'covered', 'below', 'other', 'replaced', 'unfocused',
  'blur', 'wheel', 'touchmove', 'focusin', 'scroll', 'offset', 'new visit', 'new filter', 'dialog', 'failure'])(
  'a wider refresh keeps only the same visible action in view: %s', kind => withReturn(async visit => {
    const ui = await visit.enter()
    const { state } = ui
    const { browser } = visit
    Object.assign(browser, { innerHeight: 800, scrollY: kind === 'new visit' ? 0 : 3000 })
    let rendered = false
    const release = watch(state.displayed, () => {
      rendered = true
      if (kind === 'replaced') Object.assign(document, { activeElement: { ...button } })
    }, { flush: 'post' })

    const table = Object.assign(historyTable(), {
      offsetWidth: kind === 'zoom' ? 800 : 1000,
      getBoundingClientRect: () => ({ top: -2400, left: 100, right: 1100, width: 1000 }),
      contains: (element: unknown) => element === button,
    })
    const button = {
      id: 'history-row_41', tagName: 'BUTTON',
      matches: (selector: string) => selector === ':focus' && kind !== 'unfocused',
      contains: (element: unknown) => element === button,
      getBoundingClientRect: mock(() => {
        const top = kind === 'below' ? 850 : 340
        const left = rendered
          ? kind === 'left' ? 0 : kind === 'partial' ? 1060 : kind === 'visible' ? 960 : 1120
          : kind === 'clipped' ? 1040 : 1000
        return { top, bottom: top + 28, height: 28, left, right: left + 80, width: 80 }
      }),
    }
    Object.assign(document, {
      activeElement: kind === 'other' ? { id: 'search' } : button,
      elementFromPoint: (_x: number, y: number) => y < 800 && kind !== 'covered' ? button : null,
    })
    state.historyResults.value = { table, rowPrefix: 'history-' }
    state.historySection.value = { getBoundingClientRect: table.getBoundingClientRect }
    document.dispatchEvent(new Event('visibilitychange'))
    if (kind === 'scroll') {
      table.scrollLeft = 16
      table.dispatchEvent(new Event('scroll'))
      table.scrollLeft = 0
    }
    if (kind === 'offset') table.scrollLeft = 14
    if (['wheel', 'touchmove', 'blur', 'focusin'].includes(kind)) browser.dispatchEvent(new Event(kind))
    if (kind === 'dialog') await ui.navigate({ request_id: 'row_41' })
    if (kind === 'new visit') {
      visit.history.state.position++
      await ui.navigate({}, true)
    }
    if (kind === 'new filter') await ui.navigate({ model: 'beta' })
    if (kind === 'failure') ui.history[1].reply({ detail: 'failed' }, 503)
    else ui.history.at(-1)!.reply(page(1, 64, [{ ...saved, model: 'wider' }]))
    await flush()
    release()
    const expected: Record<string, number> = { right: 104, left: -104, zoom: 84, partial: 44, offset: 14 }
    expect(table.scrollLeft).toBe(expected[kind] ?? 0)
    expect(browser.scrollY).toBe(kind === 'new visit' ? 0 : 3000)
    expect(visit.stops).toEqual([])
    expect(button.getBoundingClientRect.mock.calls.length).toBeLessThanOrEqual(kind === 'other' ? 0 : 2)
  }))

test.each(['replaced', 'empty', 'retained', 'moved focus', 'dialog', 'hidden', 'page', 'filter', 'failure', 'short page'])(
  'refresh of a focused history row: %s', kind => withReturn(async () => {
    const root = new Node('root')
    const ui = setup({}, createPinia(), undefined, root)
    const first = { ...current, result: 'success' }
    const other = { ...first, request_id: 'req_ab' }
    ui.active[0].reply(empty)
    ui.history[0].reply(page(1, 51, [first]))
    ui.options[0].reply(opts)
    await flush()

    const section = root.find('section').find(n => n.props['aria-labelledby'] === 'finished-requests-title')!
    const button = section.find('button').find(n => String(n.props.id).endsWith('-req_a'))!
    Object.assign(document, { activeElement: { id: button.props.id } })
    // A post-patch fallback is too late: the old Tab stop has already gone.
    const focus = mock(() => section.find('button').includes(button))
    Object.assign(section, { focus })

    if (kind === 'page') await ui.navigate({ page: '2' })
    else if (kind === 'filter') await ui.navigate({ retried: 'true' })
    else document.dispatchEvent(new Event('visibilitychange'))
    if (kind === 'moved focus') Object.assign(document, { activeElement: { id: 'filter' } })
    if (kind === 'dialog') await ui.navigate({ request_id: first.request_id })
    if (kind === 'hidden') Object.assign(document, { hidden: true })
    ui.active[1].reply(empty)
    if (kind === 'failure') ui.history[1].reply({ detail: 'retry' }, 503)
    else if (kind === 'short page') ui.history[1].reply({ ...page(1, 51), items: [other] })
    else if (kind === 'empty') ui.history[1].reply(page(1, 0))
    else ui.history[1].reply(page(kind === 'page' ? 2 : 1, 51, kind === 'retained' ? [other, first] : [other]))
    await flush()

    if (kind === 'replaced' || kind === 'empty') {
      expect(focus.mock.calls).toEqual([[{ preventScroll: true }]])
      expect(focus.mock.results[0].value).toBe(true)
      expect(section.find('button')).not.toContain(button)
      expect(section.props.tabindex).toBe('-1')
      expect(section.props.class).toContain('focus:[overflow-anchor:none]')
    } else expect(focus).not.toHaveBeenCalled()
    if (kind === 'retained' || kind === 'failure' || kind === 'short page') expect(section.find('button')).toContain(button)
    if (kind === 'failure' || kind === 'short page') {
      expect(section.label).toContain('当前显示上次读取')
      expect(root.label).not.toContain('本次读取')
    }
    expect([ui.history.length, ui.active.length, ui.options.length]).toEqual([2, 2, 1])
  }))

test.each(['finished', 'last', 'unchanged'])('refresh of a focused live request: %s', kind =>
  withReturn(async () => {
    const root = new Node('root')
    const ui = setup({}, createPinia(), undefined, root)
    const other = { ...current, request_id: 'req_ab' }
    const items = kind === 'last' ? [current] : [current, other]
    ui.history[0].reply(page(1, 0))
    ui.active[0].reply({ items, total: items.length })
    ui.options[0].reply(opts)
    await flush()

    const region = (title: string) => root.find('section').find(n => n.props['aria-labelledby'] === title)!
    const live = region('active-requests-title')
    const button = live.find('button').find(n => String(n.props.id).endsWith('-req_a'))!
    const calls: unknown[] = []
    for (const section of [live, region('finished-requests-title')]) {
      Object.assign(section, { focus(this: Node, options: FocusOptions) {
        calls.push([section.props['aria-labelledby'], options])
        Object.assign(document, { activeElement: this })
      } })
    }
    Object.assign(document, { activeElement: { id: button.props.id } })
    document.dispatchEvent(new Event('visibilitychange'))
    // The two reads can straddle completion. Do not focus the same ID in history.
    ui.history[1].reply(kind === 'unchanged' ? page(1, 0)
      : { ...page(1, 1), items: [{ ...current, result: 'success' }] })
    await flush()
    const released = ['finished-requests-title', { preventScroll: true }]
    const handoff = ['active-requests-title', { preventScroll: true }]
    expect(calls).toEqual(kind === 'unchanged' ? [] : [kind === 'last' ? released : handoff])
    ui.active[1].reply(kind === 'unchanged' ? { items, total: items.length } : empty)
    await flush()
    expect(calls).toEqual(kind === 'unchanged' ? [] : kind === 'last' ? [released] : [handoff, released])
    expect([ui.history.length, ui.active.length, ui.options.length]).toEqual([2, 2, 1])
  }))

test.each(['history', 'empty', 'active', 'last active'])('poll removes the %s opener: offer the dialog a non-action section', kind =>
  withReturn(async visit => {
    const root = new Node('root')
    const ui = setup({}, createPinia(), visit.slot, root)
    const live = kind.includes('active')
    const other = { ...current, request_id: 'other' }
    const finished = { ...current, result: 'success' }
    ui.active[0].reply({ items: live ? [current, other] : [other], total: live ? 2 : 1 })
    ui.history[0].reply({ ...page(1, live ? 0 : 1), items: live ? [] : [finished] })
    ui.options[0].reply(opts)
    await flush()
    const open = root.find('button').find(b => String(b.props.id).endsWith('-req_a'))!
    const detail = root.find('request-detail')[0]
    const click = open.props.onClick as () => void
    click()
    visit.history.state.current = stringifyQuery(ui.queries())
    await nextTick()
    expect(detail.props['request-id']).toBe('req_a')
    expect(detail.props['focus-owner']).toBe(1)

    document.dispatchEvent(new Event('visibilitychange'))
    ui.active[1].reply(kind === 'last active' ? empty : { items: [other], total: 1 })
    const result = live ? finished : { ...finished, request_id: 'new' }
    ui.history[1].reply(kind === 'empty' ? page(1, 0) : { ...page(1, 1), items: [result] })
    await flush()
    const close = detail.props.onClose as () => void
    close()
    visit.history.state.current = ''
    await nextTick()
    expect(ui.queries()).toEqual({})
    expect([ui.history.length, ui.active.length, ui.options.length]).toEqual([2, 2, 1])
    const title = kind === 'active' ? 'active-requests-title' : 'finished-requests-title'
    const target = root.find('section').find(node => node.props['aria-labelledby'] === title)!
    expect(target.props.tabindex).toBe('-1')
    const focus = mock()
    Object.assign(target, { focus })
    const fallback = detail.props['fallback-focus'] as () => void
    fallback?.()
    expect(focus.mock.calls).toEqual([[{ preventScroll: true }]])
  }))

test('only locally opened details have a DOM opener owned by this entry', () =>
  withReturn(async visit => {
    const ui = await visit.enter()
    const detail = { request_id: 'req_a' }
    for (const row of [false, true]) {
      ui.state.showDetail(detail, row)
      visit.history.state.current = stringifyQuery(detail)
      await nextTick()
      expect(ui.state.detailFocusOwner.value).toBe(1)
      if (!row) {
        ui.state.closeDetail()
        visit.history.state.current = ''
        await nextTick()
        expect(ui.state.detailFocusOwner.value).toBe(1)
      }
    }
    visit.leave()
    const later = await visit.enter({}, 3, '')
    visit.history.state = { position: 1, current: stringifyQuery(detail), forward: '/accounts' }
    await later.navigate(detail, true)
    expect(later.state.detailFocusOwner.value).toBeUndefined()
    later.state.closeDetail()
    visit.history.state.current = ''
    await nextTick()
    expect(later.state.detailFocusOwner.value).toBe(1)
  }))

test.each(['removed', 'new generation', 'stale opener'])('no focus handoff for a %s request', reason =>
  withReturn(async visit => {
    const ui = await visit.enter()
    const detail = { request_id: 'req_a' }
    if (reason === 'stale opener') ui.state.displayed.value = { ...page(1, 70, [saved]), scope: 'other' }
    ui.state.showDetail(detail, true)
    visit.history.state.current = stringifyQuery(detail)
    await nextTick()
    visit.leave()
    if (reason === 'new generation') visit.system.historyGeneration++
    const back = visit.back(detail)
    const anchor = mock(), focus = mock()
    back.state.historySection.value = { focus: anchor, matches: () => true }
    back.state.historyResults.value = { focusRow: focus }
    back.history[0].reply(page(1, reason === 'removed' ? 0 : 1, [saved]))
    await flush()
    back.state.closeDetail()
    visit.history.state.current = ''
    await nextTick()
    expect(anchor).toHaveBeenCalledTimes(reason === 'removed' ? 1 : 0)
    if (reason !== 'removed') expect(focus).not.toHaveBeenCalled()
    focus.mockClear()
    void back.state.load()
    back.history[1].reply(page(1, 70, [saved]))
    await flush()
    expect(focus).not.toHaveBeenCalled()
  }))

async function reopenedActive(visit: ReturnType<typeof returnFixture>, linked = false) {
  const list = { model: 'alpha' }
  const detail = { ...list, request_id: current.request_id }
  const first = await visit.enter(linked ? detail : list)
  first.active[0].reply(running)
  await flush()
  first.state.filters.value.search = 'draft'
  if (!linked) first.state.showDetail(current)
  visit.history.state.current = stringifyQuery(detail)
  Object.assign(visit.browser, { scrollY: 1250, innerHeight: 880 })
  Object.assign(document, { documentElement: { scrollHeight: 4200 } })
  await nextTick()
  visit.leave()
  visit.browser.scrollY = 0
  const back = visit.back(detail)
  const anchor = mock(), historyFocus = mock(), reveal = mock()
  const button = {
    focus: mock(() => { Object.assign(document, { activeElement: button }) }),
    scrollIntoView: reveal,
  }
  back.state.historySection.value = { focus: anchor, matches: () => anchor.mock.calls.length === 1 }
  back.state.historyResults.value = { focusRow: historyFocus }
  Object.assign(document, {
    getElementById: (id: string) => id.endsWith('-active-' + current.request_id) &&
      back.state.activeSection.value && back.state.visibleActive.value.some((item: RequestSummary) => item.request_id === current.request_id)
      ? button : null,
  })
  const close = async () => {
    back.state.closeDetail()
    visit.history.state.current = stringifyQuery(list)
    await nextTick()
  }
  return { ...back, close, anchor, historyFocus, reveal, focus: button.focus }
}

test.each(['ready', 'late', 'history pending', 'snapshot', 'tab', 'reordered'])(
  'the returning active button owns focus once, independently of the history table: %s', kind =>
    withReturn(async visit => {
      const ui = await reopenedActive(visit)
      if (kind === 'snapshot') ui.state.displayed.value = { ...page(1, 60), scope: ui.state.submitted.value.scope }
      else if (kind !== 'history pending') ui.history[0].reply(page(1, 60))
      if (kind === 'ready') ui.active[0].reply(running)
      if (kind === 'tab') {
        ui.state.selectedTab.value = 'timeline'
        visit.history.state.current = stringifyQuery({ ...ui.queries(), tab: 'timeline' })
      }
      await flush()
      await ui.close()
      expect(ui.anchor).toHaveBeenCalledTimes(kind === 'ready' ? 0 : 1)
      expect(ui.focus).toHaveBeenCalledTimes(kind === 'ready' ? 1 : 0)
      if (kind !== 'ready') {
        const items = kind === 'reordered' ? [{ ...current, request_id: 'next' }, current] : [current]
        ui.active[0].reply({ items, total: items.length })
        await flush()
      }
      expect(ui.focus.mock.calls).toEqual([[{ preventScroll: true }]])
      expect(ui.reveal.mock.calls).toEqual([[{ block: 'nearest', inline: 'nearest' }]])
      if (kind === 'snapshot' || kind === 'history pending') ui.history[0].reply(page(1, 60))
      ui.options[0].reply(opts)
      await flush()
      expect(ui.historyFocus).not.toHaveBeenCalled()
      expect(ui.focus).toHaveBeenCalledTimes(1)
      expect(visit.stops).toEqual([])
      expect([ui.history.length, ui.active.length, ui.options.length]).toEqual([1, 1, 1])
      expect(ui.state.filters.value.search).toBe('draft')
      ui.state.exportRows()
      expect(visit.calls).toHaveLength(0)
    }))

test.each(['link', 'finished', 'filtered', 'gone', 'session', 'cleared', 'failed', 'refresh', 'entry',
  'new query', 'rerouted', 'wheel', 'blur', 'input', 'focusin', 'scroll', 'unmount'])(
  'a returned active detail cannot claim another button or a later response: %s', reason =>
    withReturn(async visit => {
      const ui = await reopenedActive(visit, reason === 'link')
      ui.history[0].reply(page(1, 60, reason === 'finished' ? [saved] : []))
      await flush()
      await ui.close()
      if (reason === 'session') setToken('')
      if (reason === 'cleared') visit.system.historyGeneration++
      if (reason === 'entry') visit.history.state.position++
      if (reason === 'unmount') visit.leave()
      if (reason === 'refresh') void ui.state.load()
      if (reason === 'new query' || reason === 'rerouted') {
        const query = reason === 'new query' ? { model: 'alpha', page: '2' } : { model: 'alpha', request_id: 'other' }
        visit.history.state.current = stringifyQuery(query)
        await ui.navigate(query)
      }
      if (reason === 'scroll') visit.browser.scrollY = 8
      visit.browser.dispatchEvent(new Event(reason))
      visit.browser.scrollY = 0
      if (reason === 'failed') ui.active[0].fail(new Error('offline'))
      else if (reason === 'filtered') ui.active[0].reply({ total: 1, items: [{ ...current, model: 'other' }] })
      else if (reason === 'gone') ui.active[0].reply({ total: 1, items: [{ ...current, request_id: 'other' }] })
      else ui.active[0].reply(running)
      await flush()
      if (['failed', 'filtered', 'gone', 'finished'].includes(reason)) void ui.state.load()
      ui.history[1]?.reply(page(1, 60))
      ui.active[1]?.reply(running)
      await flush()
      expect(ui.focus).not.toHaveBeenCalled()
      expect(ui.historyFocus).not.toHaveBeenCalled()
      expect(ui.reveal).not.toHaveBeenCalled()
      if (reason === 'link') expect(ui.anchor).not.toHaveBeenCalled()
    }))

test.each(['same', 'request', 'filter', 'clear', 'session', 'branch', 'capacity'])(
  'detail log position follows only this history entry: %s', reason => withReturn(async visit => {
    const route = { request_id: 'req_a', tab: 'logs', model: 'm' }
    const { state } = await visit.enter(route)
    const logs = { page: 2, top: 680 }
    state.detail.value = { logPosition: () => logs }
    visit.leave()
    if (reason === 'clear') visit.system.historyGeneration++
    if (reason === 'session') setToken('')
    if (reason === 'capacity') {
      for (let n = 3; n <= 6; n++) {
        await visit.enter(route, n, '')
        visit.leave(n + 1)
      }
    }
    const target = reason === 'request' ? { ...route, request_id: 'req_b' }
      : reason === 'filter' ? { ...route, model: 'other' } : route
    const back = await visit.enter(target, 1, reason === 'branch' ? '' : '/logs')
    expect(back.state.logVisit.value).toEqual(reason === 'same' ? logs : { page: 1, top: 0 })
    expect(back.state.needsReview.value).toBe(reason === 'capacity')
    expect(back.historyParams).toHaveLength(1)
  }))

test('direct jumps between identical URLs capture the outgoing pane before changing visit, without reading the list', () =>
  withReturn(async visit => {
    const route = { request_id: 'req_a', tab: 'logs', model: 'm' }
    const ui = await visit.enter(route)
    const first = { page: 2, top: 680 }, second = { page: 3, top: 239 }
    let visible = first
    ui.state.detail.value = { logPosition: () => visible }
    const jump = async (position: number, query = route) => {
      visit.history.state = { current: stringifyQuery(query), position, forward: '/logs' }
      await ui.navigate({ ...query }, true)
      return ui.state.logVisit.value
    }
    expect(await jump(3)).toEqual({ page: 1, top: 0 })
    visible = second
    expect(await jump(1)).toEqual(first)
    visible = first
    expect(await jump(1, { ...route, tab: 'timeline' })).toBe(first)
    expect(await jump(3)).toEqual(second)
    expect(ui.historyParams).toHaveLength(1)
    expect(await jump(3, { ...route, model: 'other' })).toEqual({ page: 1, top: 0 })
    expect(ui.historyParams).toHaveLength(2)
  }))

test.each(['cards', 'table', 'start', 'end', 'preview', 'rapid', 'exact budget', 'full draft',
  'missing', 'reused id', 'detached', 'duplicate', 'changed query', 'clear', 'session', 'wheel', 'focusin'])(
  'deep history returns follow the request at the header, not a row number: %s', kind => withReturn(async visit => {
    const first = await visit.enter()
    const draft = 'x'.repeat(kind === 'full draft' ? 8192 : kind === 'exact budget' ? 8192 - 'row_22'.length : 5)
    first.state.filters.value.search = draft
    Object.assign(visit.browser, { scrollY: 2250, innerHeight: 844 })
    let returning = false
    const edge = () => returning ? 80 : 77
    const clip = kind === 'start' ? 0 : kind === 'end' ? 99.75 : 25
    const measures = mock((id: string) => {
      const index = Number(id.slice('list-row_'.length))
      const height = returning ? 60 : 100
      const top = returning ? 650.25 + (index + 7) * height : edge() - clip + (index - 22) * height
      return { top, height, bottom: top + height }
    })
    Object.assign(document, {
      querySelector: () => ({ getBoundingClientRect: () => ({ bottom: edge() }) }),
      getElementById: (id: string) => {
        const box = { getBoundingClientRect: () => measures(id) }
        return (returning ? kind === 'table' : kind !== 'table')
          ? { closest: () => box, getBoundingClientRect() { throw new Error('measure the row, not the action') } }
          : { ...box, closest: () => null }
      },
    })
    first.state.historyResults.value = { rowPrefix: 'list-' }
    first.state.historySection.value = { getBoundingClientRect: () => ({ top: -1500 }), contains: () => true }
    visit.leave()
    expect(measures.mock.calls.length).toBeLessThanOrEqual(6)
    measures.mockClear()
    returning = true
    visit.browser.scrollY = 0
    if (kind === 'rapid') {
      visit.back()
      await nextTick()
      visit.leave()
    }
    const back = visit.back(kind === 'changed query' ? { model: 'other' } : {})
    back.state.historyResults.value = { rowPrefix: 'list-' }
    back.state.historySection.value = { getBoundingClientRect: () => ({ top: 530 }), contains: () => kind !== 'detached' }
    const list = page(1, 71)
    list.items = [...Array.from({ length: 7 }, (_, i) => ({ ...saved, request_id: 'new_' + i })), ...list.items.slice(0, 43)]
    if (kind === 'missing') list.items[29].request_id = 'different'
    if (kind === 'reused id') list.items[29].started_at++
    if (kind === 'duplicate') list.items[28] = list.items[29]
    if (kind === 'clear') visit.system.historyGeneration++
    if (kind === 'session') setToken('')
    if (kind === 'focusin') Object.assign(document, { activeElement: { closest: () => ({}) } })
    if (kind === 'wheel' || kind === 'focusin') visit.browser.dispatchEvent(new Event(kind))
    if (kind === 'preview') {
      back.state.displayed.value = { ...list, scope: back.state.submitted.value.scope }
      await nextTick()
      expect(visit.stops).toEqual([2325.25])
      visit.browser.scrollY = 400
      visit.browser.dispatchEvent(new Event('scroll'))
    }
    await nextTick()
    back.history.at(-1)?.reply(kind === 'preview' ? page(1, 80) : list)
    await flush()
    if (['clear', 'session', 'wheel', 'focusin', 'duplicate', 'changed query'].includes(kind)) {
      expect(visit.stops).toEqual([])
      expect(measures).not.toHaveBeenCalled()
      return
    }
    expect(back.state.filters.value.search).toBe(draft)
    expect(back.state.needsReview.value).toBe(false)
    if (['missing', 'reused id', 'detached', 'full draft'].includes(kind)) {
      expect(visit.stops).toEqual([2030])
      expect(measures).not.toHaveBeenCalled()
    } else {
      expect(visit.stops).toEqual([kind === 'start' ? 2311 : kind === 'end' ? 2370 : 2325.25])
      expect(measures.mock.calls).toEqual([['list-row_22']])
    }
    if (kind === 'preview') expect(visit.browser.scrollY).toBe(400)
    expect(back.history).toHaveLength(1)
  }))

test.each(['added', 'finished above', 'filtered', 'gap', 'stale', 'removed', 'completed', 'reused id',
  'hidden', 'full draft', 'exact budget', 'touchstart', 'wheel', 'focusin', 'input', 'changed query'])(
  'return to the same running request only while it remains visible: %s', kind => withReturn(async visit => {
    const query = { model: 'alpha' }
    const first = await visit.enter(query)
    const id = 'live-17'
    const rows = Array.from({ length: 32 }, (_, n) => ({ ...current, request_id: 'live-' + n }))
    const other = { ...current, model: 'other' }
    const items = kind === 'filtered'
      ? rows.flatMap(row => [row, { ...other, request_id: row.request_id + '-other' }])
      : rows
    first.active[0].reply({ items, total: items.length })
    await flush()
    const space = 8192 - stringifyQuery(query).length - query.model.length
    const draft = 'x'.repeat(kind === 'full draft' ? space : kind === 'exact budget' ? space - id.length : 8)
    first.state.filters.value.search = draft
    if (kind === 'stale') first.state.activeError.value = 'offline'
    first.state.historySection.value = { getBoundingClientRect: () => ({ top: 1250 }) }
    Object.assign(visit.browser, { scrollY: 1600, innerHeight: 844 })
    let returning = false
    const edge = () => returning ? 72 : 77
    const measure = mock((index: number) => {
      const height = returning ? 90 : 60
      const top = returning ? 1960 + (index - 21) * 102 : edge() - (kind === 'gap' ? -6 : 15) + (index - 17) * 72
      return { top, height, bottom: top + height }
    })
    function render(ui: typeof first, list: RequestSummary[]) {
      const buttons = list.map(({ request_id }, i) => ({
        id: ui.state.activePrefix + request_id,
        getBoundingClientRect: () => measure(i),
      }))
      Object.assign(ui.state.activeSection.value, {
        getElementsByTagName: () => buttons,
        contains: (button: typeof buttons[number]) => buttons.includes(button),
      })
      Object.assign(document, {
        querySelector: () => ({ getBoundingClientRect: () => ({ bottom: edge() }) }),
        getElementById: (key: string) => buttons.find(b => b.id === key),
      })
    }
    render(first, rows)
    visit.leave()
    expect(measure.mock.calls.length).toBeLessThanOrEqual(6)
    measure.mockClear()
    returning = true
    visit.browser.scrollY = 0
    const changed = kind === 'changed query'
    const back = visit.back(changed ? { model: 'other' } : query)
    const latest = kind === 'finished above' ? rows.slice(4) : [
      ...rows.slice(0, 4).map(r => ({ ...r, request_id: 'new-' + r.request_id })), ...rows,
    ]
    const item = latest.find(r => r.request_id === id)!
    if (kind === 'reused id') item.started_at++
    if (kind === 'hidden') item.model = 'other'
    if (kind === 'removed') latest.splice(21, 1)
    if (kind === 'focusin') Object.assign(document, { activeElement: { closest: () => ({}) } })
    const cancelled = ['wheel', 'touchstart', 'input', 'focusin'].includes(kind)
    if (cancelled) visit.browser.dispatchEvent(new Event(kind))
    back.active[0].reply({ items: latest, total: latest.length })
    await flush()
    expect(visit.stops).toEqual([])
    if (!changed) render(back, back.state.visibleActive.value)
    back.history[0].reply(page(1, 51, kind === 'completed' ? [{ ...saved, request_id: id }] : []))
    await flush()
    const found = ['added', 'finished above', 'filtered', 'exact budget'].includes(kind)
    const target = 1960 + (kind === 'finished above' ? -8 * 102 : 0) - 72 + 90 / 4
    expect(visit.stops).toEqual(cancelled || changed ? [] : [found ? target : 1600])
    expect(measure.mock.calls.length).toBe(found ? 1 : 0)
    if (!changed) expect(back.state.filters.value.search).toBe(draft)
    expect([back.active.length, back.history.length, back.options.length]).toEqual([1, 1, 1])
  }))

test.each([0, 21, 22])('a log bookmark never displaces a request draft with %i characters left', spare =>
  withReturn(async visit => {
    const query = { request_id: 'req_a', tab: 'logs' }
    const { state } = await visit.enter(query)
    const draft = 'x'.repeat(8192 - stringifyQuery(query).length - spare)
    state.filters.value.search = draft
    const plain = { page: 2, top: 345 }
    const logs = { ...plain, reading: { mark: 'a'.repeat(22), offset: -7 } }
    state.detail.value = { logPosition: () => logs }
    visit.leave()
    const back = await visit.enter(query)
    expect(back.state.filters.value.search).toBe(draft)
    expect(back.state.needsReview.value).toBe(false)
    expect(back.state.logVisit.value).toEqual(spare < 22 ? plain : logs)
  }))
