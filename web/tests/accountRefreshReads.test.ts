import { afterEach, expect, mock, spyOn, test } from 'bun:test'
import { plugin } from 'bun'
import { createPinia } from 'pinia'
import { createRenderer, defineComponent, h, isReactive, nextTick, reactive } from 'vue'
import { compileScript, parse } from 'vue/compiler-sfc'
import { createMemoryHistory, createRouter } from 'vue-router'
import { refreshCurrentPage, refreshSuperseded } from '../src/composables/usePageRefresh.ts'
import { getToken, setToken } from '../src/api/client.ts'
import { useConfirm } from '../src/composables/useConfirm.ts'
import { useSystemStore } from '../src/stores/system.ts'
import { useToastStore } from '../src/stores/toast.ts'
import { useAccountsStore } from '../src/stores/accounts.ts'
import { createQuotaReturn, quotaReturnKey } from '../src/components/accounts/quotaReturn.ts'
import { createDetailReturn, detailReturnKey } from '../src/components/accounts/detailReturn.ts'
import { createDirectoryFilters, directoryFiltersKey } from '../src/components/accounts/directoryFilters.ts'
import { Node, renderer as tableRenderer } from './dashboardRenderer.ts'

plugin({ name: 'account-refresh-tests', setup(build) {
  build.onLoad({ filter: /.*/, namespace: 'account-refresh' }, async ({ path }) => {
    const filename = `${import.meta.dir}/../src/${path.replace('?render', '')}.vue`
    const { descriptor } = parse(await Bun.file(filename).text(), { filename })
    return { contents: compileScript(descriptor, { id: 'account-refresh', inlineTemplate: path.endsWith('?render') }).content, loader: 'ts' }
  })
  build.onResolve({ filter: /\.vue$/ }, ({ path, importer }) => {
    if (importer.startsWith('account-refresh:')) return { path, namespace: 'account-refresh-child' }
  })
  build.onResolve({ filter: /^\.\// }, ({ path, importer }) => {
    if (importer.startsWith('account-refresh:')) {
      const filename = importer.slice('account-refresh:'.length)
      return { path: new URL(path, `file://${import.meta.dir}/../src/${filename}`).pathname }
    }
  })
  build.onLoad({ filter: /.*/, namespace: 'account-refresh-child' }, ({ path }) => ({
    contents: path.endsWith('/Modal.vue')
      ? 'export default { inheritAttrs: false, render() { return this.$slots.default?.() } }'
      : 'export default { render() { return null } }',
    loader: 'js',
  }))
} })

const { default: Dashboard } = await import('account-refresh:views/DashboardView')
const { default: Accounts } = await import('account-refresh:views/AccountsView')
const { default: Table } = await import('account-refresh:components/accounts/AccountTable')
const { default: Row } = await import('account-refresh:components/accounts/AccountRow')
const renderer = createRenderer<object, object>({
  createElement: () => ({}), createText: () => ({}), createComment: () => ({}),
  insert() {}, remove() {}, setText() {}, setElementText() {}, patchProp() {},
  parentNode: () => null, nextSibling: () => null,
})
const account = (id: string) => ({ id, name: id, email: null, created_at: '', auth_user: '0', enabled: true })
const rotation = { enabled: true, mode: '', accounts: {} }

async function mount(
  view: typeof Table, props: object = { accounts: [account('A'), account('B')], activeId: 'A' },
  url = '/accounts', layout?: {
    pinia: ReturnType<typeof createPinia>; filters: ReturnType<typeof createDirectoryFilters>
    detail?: ReturnType<typeof createDetailReturn>; quota?: ReturnType<typeof createQuotaReturn>
  },
) {
  let vm!: ReturnType<typeof view.setup>
  const router = createRouter({ history: createMemoryHistory(), routes: [
    { name: 'accounts', path: '/accounts', component: {} }, { name: 'requests', path: '/requests', component: {} },
  ] })
  await router.push(url)
  const pinia = layout?.pinia ?? createPinia()
  if (view === Table && !layout) useAccountsStore(pinia).accounts = (props as { accounts: ReturnType<typeof account>[] }).accounts
  const child = defineComponent({
    setup() {
      vm = view.setup(reactive(props), { expose() {}, emit() {} })
      return () => null
    },
  })
  const app = renderer.createApp({ render: () => router.currentRoute.value.name === 'requests' ? null : h(child) })
    .use(pinia).use(router)
  if (layout) app.provide(directoryFiltersKey, layout.filters)
  if (layout?.detail) app.provide(detailReturnKey, layout.detail)
  if (layout?.quota) app.provide(quotaReturnKey, layout.quota)
  app.mount({})
  return { vm, router, stop: () => app.unmount() }
}

afterEach(() => mock.restore())

test.each(['switch', 'reset'] as const)('dashboard %s refreshes with exactly one rotation summary and no full rotation report', async (action) => {
  const requests: string[] = []
  spyOn(globalThis, 'fetch').mockImplementation(async (url, init) => {
    const path = String(url)
    requests.push(`${init?.method ?? 'GET'} ${path}`)
    if (path === '/rotation/next') return Response.json({ ok: true, account: account('B') })
    if (path === '/rotation/clear-cooldown') return Response.json({ ok: true, accounts: {} })
    if (path === '/api/accounts') return Response.json([account('A')])
    if (path === '/api/accounts/active') return Response.json(account('A'))
    return Response.json(rotation)
  })
  const { vm, stop } = await mount(Dashboard)
  try {
    await (action === 'switch' ? vm.handleQuickSwitch() : vm.handleQuickResetCooldown())
    expect(requests).toEqual([
      action === 'switch' ? 'POST /rotation/next' : 'POST /rotation/clear-cooldown',
      'GET /api/accounts', 'GET /api/accounts/active', 'GET /rotation/summary',
    ])
  } finally { stop() }
})

test('accounts switch still refreshes the full report once after either success or failure', async () => {
  const requests: string[] = []
  let fail = false
  spyOn(globalThis, 'fetch').mockImplementation(async (url, init) => {
    const path = String(url)
    requests.push(`${init?.method ?? 'GET'} ${path}`)
    if (path === '/rotation/next') return fail ? Response.json({ detail: 'test failure' }, { status: 500 }) :
      Response.json({ ok: true, account: account('B') })
    if (path === '/api/accounts') return Response.json([account('A')])
    if (path === '/api/accounts/active') return Response.json(account('A'))
    return Response.json(rotation)
  })
  const { vm, stop } = await mount(Accounts)
  try {
    await vm.handleForceNext()
    fail = true
    await vm.handleForceNext()
    expect(requests).toEqual(Array(2).fill([
      'POST /rotation/next', 'GET /api/accounts', 'GET /api/accounts/active', 'GET /rotation',
    ]).flat())
  } finally { stop() }
})

function recentRow(request_id: string, account_id = 'A') {
  return { request_id, account_id, model: 'M', started_at: 1, result: 'success', status_code: 200,
    elapsed_ms: 3, is_stream: false, attempt_count: 1 }
}

function recentPage(items: object[], total = items.length) {
  return { items, total, page: 1, page_size: 5 }
}

async function renderRecent() {
  const { default: RenderedTable } = await import('account-refresh:components/accounts/AccountTable?render')
  const router = createRouter({ history: createMemoryHistory(), routes: [
    { path: '/accounts', component: {} }, { path: '/requests', component: {} },
  ] })
  await router.push('/accounts?account_id=A')
  const pinia = createPinia(), accounts = [account('A')]
  useAccountsStore(pinia).accounts = accounts
  const root = new Node('root')
  const app = tableRenderer.createApp(RenderedTable, { accounts, activeId: 'A' }).use(pinia).use(router)
  app.mount(root)
  return { root, app }
}

test('recent request links distinguish generation from delivery using the history list labels', async () => {
  const items = [
    { result: 'success', delivery_state: 'awaiting_delivery' },
    { result: 'awaiting_delivery' },
    { result: 'cancelled', delivery_state: 'broken' },
    { result: 'success', delivery_state: 'delivered' },
    { result: 'error', delivery_state: null },
  ].map((outcome, i) => ({ ...recentRow('r' + i), ...outcome }))
  const reads = spyOn(globalThis, 'fetch').mockImplementation(async () => Response.json(recentPage(items)))
  const { root, app } = await renderRecent()
  try {
    await Bun.sleep(0)
    const links = root.find('a').filter(link => String(link.props.href).includes('request_id='))
    expect(links.map(link => link.props.href)).toEqual(items.map(row => '/requests?request_id=' + row.request_id))
    expect(links.map(link => link.label)).toEqual(
      ['生成成功 · 等待交付', '等待交付', '已取消 · 交付中断', '成功', '失败']
        .map(label => 'M' + label + ' · 3ms · ' + new Date(1000).toLocaleString()),
    )
    expect(reads).toHaveBeenCalledTimes(1)
  } finally { app.unmount() }
})

test('refresh recent calls in place, retaining the last result during one read and on failure', async () => {
  const { calls, requests, data, hold } = poolFixture()
  const row = { ...recentRow('r'), delivery_state: 'awaiting_delivery' }
  data['/api/requests'] = recentPage([row])
  const { root, app } = await renderRecent()
  try {
    await Bun.sleep(0)
    const control = () => root.find('button').find(node => node.props['aria-label'] === '刷新最近调用')
    const link = () => root.find('a').find(node => node.props.href === '/requests?request_id=r')
    const button = control(), before = link()
    expect(before?.label).toContain('等待交付')
    expect(root.label).toContain('不会自动更新')
    expect(button).toBeDefined()
    const click = button!.props.onClick as () => void
    const slow = hold('/api/requests')
    click()
    await nextTick()
    click()
    expect(calls).toHaveLength(2)
    expect(link()).toBe(before)
    expect(button!.props['aria-disabled']).toBe(true)
    expect(button!.props.disabled).toBeFalsy()
    slow.resolve(Response.json({}, { status: 503 }))
    await Bun.sleep(0)
    expect(link()).toBe(before)
    expect(root.label).toContain('刷新失败，仍显示上次读取的结果')
    expect(control()).toBe(button)
    expect(button!.props['aria-disabled']).toBe(false)
    data['/api/requests'] = {}
    click()
    await Bun.sleep(0)
    expect(link()).toBe(before)
    expect(root.label).toContain('刷新失败，仍显示上次读取的结果')
    data['/api/requests'] = recentPage([{ ...row, delivery_state: 'broken' }])
    click()
    await Bun.sleep(0)
    expect(link()).toBe(before)
    expect(link()?.label).toContain('交付中断')
    expect(root.label).not.toContain('刷新失败')
    data['/api/requests'] = recentPage([])
    click()
    await Bun.sleep(0)
    expect(link()).toBeUndefined()
    expect(root.label).toContain('暂无保留期内的请求')
    expect(requests.mock.calls.map(([url]) => String(url))).toEqual(Array(5).fill('/api/requests?account_id=A&page_size=5&summary=true'))
  } finally { app.unmount() }
})

const sample = recentRow('r')
test.each([
  ['wrong account', recentPage([sample, recentRow('b', 'B')])],
  ['wrong page', { ...recentPage([sample]), page: 2 }],
  ['wrong size', { ...recentPage([sample]), page_size: 50 }],
  ['no count', { items: [] }],
  ['false empty', recentPage([], 1)],
  ['short page', recentPage([sample], 7)],
  ['too many', recentPage([sample], 0)],
  ['duplicate', recentPage([sample, sample])],
  ['incomplete row', recentPage([{ request_id: 'r', account_id: 'A' }])],
  ['null row', { ...recentPage([sample]), items: [null] }],
  ['active', recentPage([{ ...sample, result: 'running' }])],
] as const)('reject an incomplete recent read before changing the links: %s', async (_, invalid) => {
  const { data, calls } = poolFixture()
  data['/api/requests'] = invalid
  const { vm, stop } = await mount(Table, undefined, '/accounts?account_id=A')
  try {
    await Bun.sleep(0)
    expect(vm.recentError.value).toContain('加载失败')
    expect(vm.recentRequests.value).toBeUndefined()
    const rows = Array.from({ length: 5 }, (_, i) => recentRow('r' + i))
    data['/api/requests'] = recentPage(rows, 301)
    await vm.refreshRecent()
    expect(vm.recentRequests.value).toEqual(rows)
    const saved = vm.recentRequests.value
    data['/api/requests'] = invalid
    await vm.refreshRecent()
    expect(vm.recentRequests.value).toBe(saved)
    expect(vm.recentError.value).toContain('刷新失败')
    data['/api/requests'] = recentPage([{ ...sample, model: '', elapsed_ms: null, delivery_state: null, extra: 1 }])
    await vm.refreshRecent()
    expect(vm.recentError.value).toBe('')
    expect(vm.recentRequests.value).toHaveLength(1)
    expect(calls).toHaveLength(4)
  } finally { stop() }
})

test('a confirmed empty recent page survives a refresh and failure, but never claims to be fresh', async () => {
  const { data, hold, calls } = poolFixture()
  data['/api/requests'] = recentPage([])
  const { root, app } = await renderRecent()
  try {
    await Bun.sleep(0)
    const refresh = root.find('button').find(node => node.props['aria-label'] === '刷新最近调用')!
    const click = refresh.props.onClick as () => Promise<void>
    expect(root.label).toContain('暂无保留期内的请求')
    const late = hold('/api/requests')
    const reading = click()
    await nextTick()
    expect(root.label).toContain('上次读取时没有')
    expect(root.label).not.toContain('暂无保留期内的请求')
    late.resolve(Response.json({}, { status: 503 }))
    await reading
    expect(root.label).toContain('上次读取时没有')
    expect(root.label).toContain('刷新失败')
    expect(refresh.props['aria-disabled']).toBe(false)
    data['/api/requests'] = recentPage([sample])
    await click()
    expect(root.label).not.toContain('上次读取时没有')
    expect(root.label).not.toContain('刷新失败')
    expect(calls).toHaveLength(3)
  } finally { app.unmount() }
})

test('never retain a previous account’s links or empty status after switching accounts and failing', async () => {
  const { data, fail } = poolFixture()
  data['/api/requests'] = recentPage([sample])
  const { vm, stop } = await mount(Table, undefined, '/accounts?account_id=A')
  try {
    await Bun.sleep(0)
    expect(vm.recentRequests.value).toEqual([sample])
    fail.add('/api/requests')
    vm.openDetails('B')
    await Bun.sleep(0)
    expect(vm.recentRequests.value).toBeUndefined()
    expect(vm.recentError.value).toContain('加载失败')
    fail.clear()
    data['/api/requests'] = recentPage([])
    await vm.refreshRecent()
    expect(vm.recentRequests.value).toEqual([])
    vm.openDetails('A')
    data['/api/requests'] = recentPage([recentRow('wrong', 'B')])
    await Bun.sleep(0)
    expect(vm.recentRequests.value).toBeUndefined()
    expect(vm.recentError.value).toContain('加载失败')
  } finally { stop() }
})

test.each(['clear', 'replace', 'close', 'session'])('a manual recent read cannot outlive its detail: %s', async mode => {
  const { data, hold, calls } = poolFixture()
  const token = getToken()
  data['/api/requests'] = recentPage([recentRow('before')])
  const { vm, stop } = await mount(Table, undefined, '/accounts?account_id=A')
  try {
    await Bun.sleep(0)
    const late = hold('/api/requests')
    const read = vm.refreshRecent()
    expect(late.signal?.aborted).toBe(false)
    data['/api/requests'] = recentPage([recentRow('after')])
    if (mode === 'clear') vm.systemStore.historyGeneration++
    if (mode === 'replace') vm.accountsStore.accounts = [{ ...account('A'), created_at: 'replacement' }]
    if (mode === 'close') vm.closeDetails()
    if (mode === 'session') setToken(token)
    await Bun.sleep(0)
    if (mode !== 'session') expect(late.signal?.aborted).toBe(true)
    late.resolve(Response.json(recentPage([recentRow('late')])))
    await read
    if (mode === 'session') await vm.refreshRecent()
    expect(calls).toHaveLength(mode === 'clear' ? 3 : 2)
    expect(vm.recentRequests.value).toEqual(mode === 'clear' ? [recentRow('after')] : undefined)
    expect(vm.recentError.value).toBe('')
    expect(vm.recentLoading.value).toBe(false)
  } finally { stop() }
})

test('an A → B → A detail transition cancels old recent-request reads and ignores their late responses', async () => {
  const calls: { account: string | null; signal: AbortSignal | null | undefined; respond: (id: string) => void }[] = []
  spyOn(globalThis, 'fetch').mockImplementation((url, init) => new Promise<Response>((resolve) => {
    const target = new URL(String(url), 'http://localhost')
    expect(target.pathname).toBe('/api/requests')
    expect(target.searchParams.get('summary')).toBe('true')
    expect(target.searchParams.get('page_size')).toBe('5')
    calls.push({
      account: target.searchParams.get('account_id'),
      signal: init?.signal,
      respond: id => resolve(Response.json(recentPage([recentRow(id, target.searchParams.get('account_id')!)]))),
    })
  }))
  const { vm, stop } = await mount(Table)
  try {
    vm.detailsId.value = 'A'
    await nextTick()
    vm.detailsId.value = 'B'
    await nextTick()
    vm.detailsId.value = 'A'
    await nextTick()
    expect(calls.map(call => call.account)).toEqual(['A', 'B', 'A'])
    calls[0]!.respond('stale-A')
    calls[1]!.respond('stale-B')
    await Bun.sleep(0)
    expect(vm.recentRequests.value).toBeUndefined()
    expect(calls.map(call => call.signal?.aborted)).toEqual([true, true, false])
    calls[2]!.respond('current-A')
    await Bun.sleep(0)
    expect(vm.recentRequests.value).toEqual([recentRow('current-A')])
    vm.detailsId.value = 'B'
    await nextTick()
  } finally { stop() }
  expect(calls[3]!.signal?.aborted).toBe(true)
  calls[3]!.respond('after-unmount')
  await Bun.sleep(0)
  expect(vm.recentRequests.value).toBeUndefined()
})

test.each(['displayed', 'pending', 'reload failed', 'delete failed'])('recent calls when history is cleared: %s', async state => {
  const deletion = Promise.withResolvers<Response>()
  const old = Promise.withResolvers<Response>()
  const fresh = Promise.withResolvers<Response>()
  const reads: (AbortSignal | null | undefined)[] = []
  const page = (request_id: string) => Response.json(recentPage([recentRow(request_id)]))
  const unavailable = Response.json({}, { status: 503 })
  spyOn(globalThis, 'fetch').mockImplementation((_url, init) => {
    if (init?.method === 'DELETE') return deletion.promise
    reads.push(init?.signal)
    return reads.length === 1 ? old.promise : fresh.promise
  })
  const { vm, stop } = await mount(Table)
  try {
    // The user opens account details while the history page's DELETE is in flight.
    const cleared = vm.systemStore.clearRequestHistory()
    vm.detailsId.value = 'A'
    await nextTick()
    if (state !== 'pending') {
      old.resolve(page('old'))
      await Bun.sleep(0)
      expect(vm.recentRequests.value).toEqual([recentRow('old')])
    }
    if (state === 'delete failed') {
      deletion.resolve(unavailable)
      await expect(cleared).rejects.toMatchObject({ status: 503 })
      expect(vm.recentRequests.value).toEqual([recentRow('old')])
      expect(reads).toHaveLength(1)
      return
    }
    deletion.resolve(Response.json({ removed: 1 }))
    expect(await cleared).toBe(true)
    await nextTick()
    expect(vm.recentRequests.value).toBeUndefined()
    expect(reads).toHaveLength(2)
    fresh.resolve(state === 'reload failed' ? unavailable : page('new'))
    await Bun.sleep(0)
    if (state === 'pending') {
      expect(reads[0]?.aborted).toBe(true)
      old.resolve(page('old'))
      await Bun.sleep(0)
    }
    expect(vm.recentRequests.value).toEqual(state === 'reload failed' ? undefined : [recentRow('new')])
    expect(Boolean(vm.recentError.value)).toBe(state === 'reload failed')
  } finally { stop() }
})

const snapshotRequest = { request_id: '1'.repeat(32), name: 'latest', expected_account_ids: [] }
const emptyStats = {
  since: 1, until: 2, interval_seconds: 3600, history_enabled: true, history_days: 14,
  active: 0, accounts: {}, models: {}, keys: {}, series: [],
  totals: { requests: 0, success: 0, errors: 0, rate_limited: 0, prompt_tokens: 0, completion_tokens: 0, total_tokens: 0 },
}
const movePath = '/api/accounts/move/checked'
const groupRevision = 'a'.repeat(32)
const moved = { id: 'A', revision: groupRevision, group: 'latest', ok: true }

function poolFixture() {
  const calls: string[] = []
  const gates = new Map<string, { signal?: AbortSignal | null; promise: Promise<Response> }>()
  const fail = new Set<string>()
  const preset = { id: 'preset_' + snapshotRequest.request_id, name: 'latest', description: '', action: 'snapshot',
    account_ids: [], target_groups: [], target_tiers: [], is_system: false }
  const directory = ['/api/accounts/presets/list', '/api/accounts/groups/list'] as const
  const pool = ['/api/accounts', '/api/accounts/active', '/rotation'] as const
  const data: Record<string, unknown> = {
    [pool[0]]: [account('B')], [pool[1]]: account('B'), '/rotation': rotation, '/rotation/summary': rotation,
    [directory[0]]: [preset], [directory[1]]: ['latest'], '/api/accounts/presets/snapshot/once': preset,
    [movePath]: moved, '/api/requests/stats': emptyStats, '/rotation/next': { account: account('B') },
  }
  const requests = spyOn(globalThis, 'fetch').mockImplementation(async (url, init) => {
    const path = new URL(String(url), 'http://localhost').pathname
    calls.push(path)
    const gate = gates.get(path)
    if (gate) {
      gate.signal = init?.signal
      gates.delete(path)
      return gate.promise
    }
    if (fail.has(path)) return Response.json({}, { status: 503 })
    if (!(path in data)) throw new Error('Unexpected read: ' + path)
    return Response.json(data[path])
  })
  function hold(path: string) {
    const deferred = Promise.withResolvers<Response>()
    const gate = { ...deferred, release: () => deferred.resolve(Response.json(data[path])), signal: null as AbortSignal | null | undefined }
    gates.set(path, gate)
    return gate
  }
  return { calls, directory, pool, hold, fail, preset, data, requests }
}

const quotaTables = {
  model_requests: { m: 1 }, model_cooldowns: { m: 8 }, model_rate_limited: { m: 2 },
  model_drip_mode: { m: true }, today_models: { m: { success: 1, configured_quota: 10 } },
}

test('quota comparisons skip deep proxies but still track field replacement, removal and instance eviction', async () => {
  const { data, pool } = poolFixture()
  const store = useAccountsStore(createPinia())
  const stats = quotaTables
  data[pool[2]] = { ...rotation, accounts: { B: stats } }
  expect(await store.fetchAll()).toBe(true)
  const report = store.rotationAccounts.B
  expect(isReactive(report)).toBe(true)
  for (const key of Object.keys(stats) as (keyof typeof stats)[]) expect(isReactive(report[key])).toBe(false)
  expect(isReactive(report.today_models!.m)).toBe(false)
  const original = store.accountRows[0]
  report.model_requests = { other: 7 }
  expect(store.accountRows[0]).not.toBe(original)
  expect(store.accountRows[0].model_requests).toEqual({ other: 7 })
  delete report.model_requests
  expect(store.accountRows[0].model_requests).toBeUndefined()
  delete store.rotationAccounts.B
  expect(store.accountRows[0].today_models).toBeUndefined()
})

test('equal full reports reuse rows; a late single quota change follows its account through reordering', async () => {
  const { data, pool, hold } = poolFixture()
  const store = useAccountsStore(createPinia())
  const a = { ...account('A'), group: 'one' }, b = { ...account('B'), group: 'one' }
  const stats = quotaTables
  data[pool[0]] = [a, b]
  data[pool[2]] = { ...rotation, accounts: { A: stats, B: stats } }
  expect(await store.fetchAll()).toBe(true)
  const original = store.accountRows
  expect(await store.fetchAll()).toBe(true)
  expect(store.accountRows).toBe(original)
  const changed = { ...stats, today_models: { m: { ...stats.today_models.m, configured_quota: 20 } } }
  data[pool[0]] = [b, a]
  data[pool[2]] = { ...rotation, accounts: { A: changed, B: stats } }
  const report = hold(pool[2])
  const pending = store.fetchAll()
  await nextTick()
  expect(store.accountRows).toBe(original)
  report.release()
  expect(await pending).toBe(true)
  expect(store.accountRows[0]).toBe(original[1])
  expect(store.accountRows[1]).not.toBe(original[0])
  expect(store.accountRows[1].today_models!.m.configured_quota).toBe(20)
  expect(original[0].today_models!.m.configured_quota).toBe(10)

  data[pool[0]] = [b, { ...a, group: 'two' }]
  for (const fields of [{ ...changed, model_cooldowns: {}, today_models: {} }, {}]) {
    data[pool[2]] = { ...rotation, accounts: { A: fields, B: stats } }
    expect(await store.fetchAll()).toBe(true)
    expect(store.accountRows[0]).toBe(original[1])
    expect(store.accountRows[1].group).toBe('two')
    expect(store.accountRows[1].today_models).toEqual(fields.today_models)
    expect(store.accountRows[1].model_cooldowns).toEqual(fields.model_cooldowns)
  }
})

test('the directory only reuses rows from the last displayed pool, including an empty pool', async () => {
  const { data, pool, hold } = poolFixture()
  const store = useAccountsStore(createPinia())
  async function read(...ids: string[]) {
    data[pool[0]] = ids.map(account)
    if (ids.length) data[pool[1]] = account(ids[0])
    else hold(pool[1]).resolve(Response.json({ detail: '没有活跃账号' }, { status: 404 }))
    expect(await store.fetchAll()).toBe(true)
    return store.accountRows
  }
  const first = await read('A', 'B', 'C')
  expect(await read('A', 'B', 'C')).toBe(first)
  const pair = await read('C', 'A')
  expect(pair[0]).toBe(first[2])
  expect(pair[1]).toBe(first[0])
  const restored = await read('B', 'A', 'C')
  expect(restored[0]).not.toBe(first[1])
  expect(restored[1]).toBe(pair[1])
  expect(restored[2]).toBe(pair[0])
  expect(await read()).toEqual([])
  const fresh = await read('B', 'A', 'C')
  expect(fresh).toEqual(restored)
  fresh.forEach((row, i) => expect(row).not.toBe(restored[i]))
})

test.each(['', 'missing'])('directory distinguishes unread data from an empty result (keyword "%s")', async keyword => {
  const { default: Directory } = await import('account-refresh:components/accounts/AccountTable?render')
  const { calls, hold, pool } = poolFixture()
  const router = createRouter({ history: createMemoryHistory(), routes: [{ path: '/accounts', component: {} }] })
  await router.push('/accounts')
  const filters = createDirectoryFilters()
  filters.searchKeyword.value = keyword
  const root = new Node('root'), pinia = createPinia(), store = useAccountsStore(pinia)
  const app = tableRenderer.createApp({ render: () => h(Directory, { accounts: store.accountRows, activeId: '' }) })
    .use(pinia).use(router).provide(directoryFiltersKey, filters)
  app.mount(root)
  try {
    const first = hold(pool[0])
    const pending = store.fetchAll('join')
    const joined = store.fetchAll('join')
    await nextTick()
    expect(root.label).toContain('正在加载账号')
    expect(root.label).not.toMatch(/凭据池为空|未找到匹配|0 \/ 0/)
    first.resolve(Response.json({}, { status: 503 }))
    expect(await Promise.all([pending, joined])).toEqual([false, false])
    expect(calls).toEqual([...pool])
    expect(root.label).toContain('账号列表加载失败')
    expect(root.label).not.toMatch(/凭据池为空|未找到匹配|0 \/ 0/)
    const retry = hold(pool[0])
    const loaded = store.fetchAll()
    retry.resolve(Response.json(keyword ? [account('B')] : []))
    await loaded
    expect(root.label).toContain(keyword ? '未找到匹配的账号' : '凭据池为空')
    expect(root.label).toContain(keyword ? '显示 0 / 1' : '显示 0 / 0')
    expect(root.label).not.toContain('加载失败')
    expect(filters.searchKeyword.value).toBe(keyword)
  } finally { app.unmount() }
})

for (const [status, payload] of [[204, null], [206, []], [200, null], [200, {}], [200, [null]], [200, [{ id: ' ' }]]] as const) {
  test(`unusable account list (${status} ${JSON.stringify(payload)}) cannot replace the previous rows`, async () => {
    const { hold, pool } = poolFixture()
    const store = useAccountsStore(createPinia())
    expect(await store.fetchAll()).toBe(true)
    const rows = store.accounts
    const gate = hold(pool[0])
    const read = store.fetchAll()
    gate.resolve(status === 204 ? new Response(null, { status }) : Response.json(payload, { status }))
    expect(await read).toBe(false)
    expect(store.accounts).toBe(rows)
    expect(store.listReady).toBe(false)
    expect(store.listNotice).toContain('上次读取')
  })
}

test('a late account list cannot mark the next view or session as known', async () => {
  const { hold, pool } = poolFixture()
  const store = useAccountsStore(createPinia())
  const original = hold(pool[0])
  const full = store.fetchAll()
  const current = hold(pool[0])
  const summary = store.fetchDashboard()
  original.release()
  expect(await full).toBeUndefined()
  expect(store.loading).toBe(true)
  expect(store.listNotice).toContain('正在加载')
  setToken(getToken())
  store.syncReadSession()
  current.release()
  expect(await summary).toBeUndefined()
  expect(store.loading).toBe(false)
  expect(store.listNotice).toContain('正在加载')
  expect(store.accounts).toEqual([])
})

function directoryFixture(pinia = createPinia()) {
  const layout = { pinia, filters: createDirectoryFilters() }
  const rows = [
    { ...account('A'), group: 'North', enabled: false },
    { ...account('B'), group: 'South', enabled: false },
    { ...account('C'), group: 'North', enabled: true },
  ]
  const open = async () => {
    const view = await mount(Accounts, undefined, '/accounts', layout)
    const store = view.vm.accountsStore
    store.accounts = rows.map(row => ({ ...row }))
    const table = await mount(Table, {
      get accounts() { return view.vm.filteredAccounts.value },
      activeId: '',
    }, '/accounts', layout)
    return { view: view.vm, table: table.vm, close() { table.stop(); view.stop() } }
  }
  return { pinia, rows, open }
}

test('a return restores current filters, not a batch, action dialog or old list', async () => {
  const { rows, open } = directoryFixture()
  const original = await open()
  try {
    original.view.selectedGroupKey.value = 'group:North'
    original.table.searchKeyword.value = ' a '
    original.table.setStatusFilter('disabled')
    original.table.toggleBatchMode()
    original.table.selectVisible()
    original.table.previewBatch('enable')
    expect(original.table.batchPreview.value.members.map((row: { id: string }) => row.id)).toEqual(['A'])
    original.view.snapshotModalOpen.value = true
    original.view.snapshotName.value = 'temporary'
  } finally { original.close() }

  // The row moved while the directory was unmounted.
  rows[0]!.group = 'South'
  const { view, table, close } = await open()
  try {
    expect(view.selectedGroupKey.value).toBe('group:North')
    expect(view.filteredAccounts.value.map((row: { id: string }) => row.id)).toEqual(['C'])
    expect(table.searchKeyword.value).toBe(' a ')
    expect(table.statusFilter.value).toBe('disabled')
    expect(table.filteredAccounts.value).toEqual([])
    expect(table.batchMode.value).toBe(false)
    expect(table.selectedIds.size).toBe(0)
    expect(table.batchPreview.value).toBeUndefined()
    expect(view.snapshotModalOpen.value).toBe(false)
    expect(view.snapshotName.value).toBe('')
    table.clearFilters()
  } finally { close() }
  const cleared = await open()
  try {
    expect(cleared.table.searchKeyword.value).toBe('')
    expect(cleared.table.statusFilter.value).toBe('all')
  } finally { cleared.close() }
})

test('a new layout starts unfiltered even with the same Pinia and token value', async () => {
  const { pinia, open } = directoryFixture()
  const before = await open()
  try {
    before.view.selectedGroupKey.value = 'group:North'
    before.table.searchKeyword.value = 'previous'
    before.table.setStatusFilter('expired')
  } finally { before.close() }
  setToken(getToken())
  useAccountsStore(pinia).syncReadSession()
  const after = await directoryFixture(pinia).open()
  try {
    expect(after.view.selectedGroupKey.value).toBe('all')
    expect(after.table.searchKeyword.value).toBe('')
    expect(after.table.statusFilter.value).toBe('all')
    expect(after.table.filteredAccounts.value).toHaveLength(3)
  } finally { after.close() }
})

test('moving a row out of the selected group keeps its live detail and does not refetch recent calls', async () => {
  const { calls, data } = poolFixture()
  data['/api/requests'] = recentPage([recentRow('kept')])
  const props = reactive({ accounts: [account('A'), account('B')], activeId: 'A' })
  const { vm, router, stop } = await mount(Table, props)
  try {
    vm.detailsId.value = 'A'
    await Bun.sleep(0)
    const moved = { ...account('A'), group: 'Moved' }
    vm.accountsStore.accounts = [moved, account('B')]
    props.accounts = [account('B')]
    await nextTick()
    expect(vm.detailAccount.value).toMatchObject(moved)
    expect(vm.recentRequests.value).toEqual([recentRow('kept')])
    vm.closeDetails()
    await nextTick()
    props.accounts = [moved, account('B')]
    await nextTick()
    expect(vm.detailAccount.value).toBeNull()
    expect(calls).toEqual(['/api/requests'])
    expect(router.currentRoute.value.fullPath).toBe('/accounts')
  } finally { stop() }
})

test.each(['displayed', 'error', 'late', 'late error', 'created', 'legacy', 'lost instance', 'partial'])(
  'the open detail belongs to an account instance, not just its reusable ID: %s', async mode => {
    const { calls, data, hold, fail } = poolFixture()
    const original = { ...account('A'), created_at: 'first', edit_instance: mode === 'legacy' ? undefined : 'a'.repeat(32) }
    const replacement = {
      ...original,
      created_at: mode === 'created' || mode === 'legacy' ? 'second' : original.created_at,
      edit_instance: mode === 'created' || mode === 'legacy' ? original.edit_instance :
        mode === 'lost instance' ? undefined : 'b'.repeat(32),
    }
    const pending = mode.startsWith('late') ? hold('/api/requests') : undefined
    const linked = mode === 'late error' || mode === 'legacy' || mode === 'displayed'
    data['/api/requests'] = recentPage([recentRow('old')])
    if (mode === 'error') fail.add('/api/requests')
    const { vm, router, stop } = await mount(Table, { accounts: [original], activeId: 'A' },
      linked ? '/accounts?x=1&account_id=A&x=2#keep' : '/accounts?x=1&x=2#keep')
    try {
      if (!linked) vm.openDetails('A')
      await Bun.sleep(0)
      if (pending) expect(pending.signal?.aborted).toBe(false)
      else if (mode === 'error') expect(vm.recentError.value).not.toBe('')
      else expect(vm.recentRequests.value).toEqual([recentRow('old')])
      data['/api/accounts'] = [replacement]
      data['/api/accounts/active'] = replacement
      if (mode === 'partial') fail.add('/rotation')
      expect(await vm.accountsStore.fetchAll()).toBe(mode !== 'partial')
      await Bun.sleep(0)
      expect(vm.detailAccount.value).toBeNull()
      expect(vm.recentRequests.value).toBeUndefined()
      expect(vm.recentError.value).toBe('')
      expect(vm.recentLoading.value).toBe(false)
      expect(vm.toast.toasts.at(-1)?.type).toBe('warning')
      expect(router.currentRoute.value.fullPath).toBe('/accounts?x=1&x=2#keep')
      if (pending) expect(pending.signal?.aborted).toBe(true)
      expect(calls.filter(path => path === '/api/requests')).toHaveLength(1)

      // An explicit reopen gets a new read. Resolve the old one last.
      fail.clear()
      data['/api/requests'] = recentPage([recentRow('fresh')])
      vm.openDetails('A')
      await Bun.sleep(0)
      pending?.resolve(Response.json(recentPage([recentRow('late')]), { status: mode === 'late error' ? 503 : 200 }))
      await Bun.sleep(0)
      expect(vm.detailAccount.value.created_at).toBe(replacement.created_at)
      expect(vm.detailAccount.value.edit_instance).toBe(replacement.edit_instance)
      expect(vm.recentRequests.value).toEqual([recentRow('fresh')])
      expect(vm.recentError.value).toBe('')
      expect(calls.filter(path => path === '/api/requests')).toHaveLength(2)
    } finally { stop() }
  },
)

test.each([false, true])('metadata edits keep the current instance and recent read (pending=%p)', async pending => {
  const { calls, data, hold, fail } = poolFixture()
  const original = { ...account('A'), edit_instance: 'a'.repeat(32), created_at: 'first' }
  const recent = pending ? hold('/api/requests') : undefined
  data['/api/requests'] = recentPage([recentRow('kept')])
  const { vm, router, stop } = await mount(Table, { accounts: [original], activeId: '' }, '/accounts?account_id=A')
  try {
    await Bun.sleep(0)
    fail.add('/api/accounts')
    expect(await vm.accountsStore.fetchAll()).toBe(false)
    expect(vm.detailAccount.value).toMatchObject(original)
    fail.clear()
    const changed = { ...original, name: 'renamed', notes: 'updated', group: 'new', name_edit: 'b'.repeat(32) }
    data['/api/accounts'] = [account('B'), changed]
    expect(await vm.accountsStore.fetchAll()).toBe(true)
    expect(vm.detailAccount.value).toMatchObject(changed)
    if (recent) {
      expect(recent.signal?.aborted).toBe(false)
      recent.release()
      await Bun.sleep(0)
    }
    expect(vm.recentRequests.value).toEqual([recentRow('kept')])
    expect(calls.filter(path => path === '/api/requests')).toHaveLength(1)
    expect(router.currentRoute.value.fullPath).toBe('/accounts?account_id=A')
  } finally { stop() }
})

test.each([true, false])('removing the last account retires the detail even if the ID reappears (link=%p)', async linked => {
  const { calls, hold } = poolFixture()
  const recent = hold('/api/requests')
  const props = reactive({ accounts: [account('A')], activeId: 'A' })
  const { vm, router, stop } = await mount(Table, props, linked ? '/accounts?account_id=A&x=1#keep' : '/accounts?x=1#keep')
  try {
    if (!linked) vm.detailsId.value = 'A'
    await nextTick()
    vm.accountsStore.accounts = props.accounts = []
    await Bun.sleep(0)
    expect(recent.signal?.aborted).toBe(true)
    expect(router.currentRoute.value.fullPath).toBe('/accounts?x=1#keep')
    vm.accountsStore.accounts = props.accounts = [account('A')]
    recent.resolve(Response.json(recentPage([recentRow('late')])))
    await Bun.sleep(0)
    expect(vm.detailAccount.value).toBeNull()
    expect(vm.recentRequests.value).toBeUndefined()
    expect(calls).toEqual(['/api/requests'])
  } finally { stop() }
})

test.each([true, false])('a missing deep link waits for a successful list, not a failed read (empty=%p)', async empty => {
  const rows = empty ? [] : [account('B')]
  const { calls, data, fail } = poolFixture()
  const url = '/accounts?x=1&account_id=A&x=2#keep'
  const props = reactive({ accounts: [] as ReturnType<typeof account>[], activeId: '' })
  const { vm, router, stop } = await mount(Table, props, url)
  try {
    fail.add('/api/accounts')
    expect(await vm.accountsStore.fetchAll()).toBe(false)
    expect(router.currentRoute.value.fullPath).toBe(url)
    fail.clear()
    fail.add('/rotation')
    data['/api/accounts'] = rows
    expect(await vm.accountsStore.fetchAll()).toBe(false)
    props.accounts = rows
    await Bun.sleep(0)
    expect(router.currentRoute.value.fullPath).toBe('/accounts?x=1&x=2#keep')
    expect(vm.toast.toasts.at(-1)?.type).toBe('warning')
    expect(calls).not.toContain('/api/requests')
  } finally { stop() }
})

test('a late error from the previous detail cannot end the current loading indicator', async () => {
  const { hold } = poolFixture()
  const { vm, stop } = await mount(Table)
  try {
    const first = hold('/api/requests')
    vm.detailsId.value = 'A'
    await nextTick()
    const second = hold('/api/requests')
    vm.detailsId.value = 'B'
    await nextTick()
    first.resolve(Response.json({}, { status: 503 }))
    await Bun.sleep(0)
    expect(vm.recentLoading.value).toBe(true)
    expect(vm.recentError.value).toBe('')
    second.resolve(Response.json(recentPage([])))
    await Bun.sleep(0)
    expect(vm.recentLoading.value).toBe(false)
    expect(vm.recentError.value).toBe('')
  } finally { stop() }
})

test('deep links use the last account_id, preserve the fragment, and work outside the active group', async () => {
  const { calls, data } = poolFixture()
  data['/api/requests'] = recentPage([])
  const { vm, router, stop } = await mount(Table, { accounts: [account('B')], activeId: 'B' })
  try {
    vm.accountsStore.accounts = [account('A'), account('B')]
    await router.push('/accounts?account_id=B&account_id=A&x=3#keep')
    expect(vm.detailAccount.value?.id).toBe('A')
    await router.push('/accounts?account_id=A&account_id')
    expect(vm.detailAccount.value).toBeNull()
    await router.push('/accounts?account_id=B&x=3#keep')
    vm.closeDetails()
    await Bun.sleep(0)
    expect(router.currentRoute.value.fullPath).toBe('/accounts?x=3#keep')
    expect(calls).toEqual(['/api/requests', '/api/requests'])
  } finally { stop() }
})

test('choosing a row supersedes a pending missing link; the delayed URL cleanup cannot close the new detail', async () => {
  const { calls, data } = poolFixture()
  data['/api/requests'] = recentPage([])
  const { vm, router, stop } = await mount(Table, undefined, '/accounts?account_id=missing&x=3#keep')
  try {
    const gate = Promise.withResolvers<void>()
    router.beforeEach(() => gate.promise)
    vm.openDetails('A')
    await nextTick()
    expect(vm.detailAccount.value?.id).toBe('A')
    gate.resolve()
    await Bun.sleep(0)
    expect(vm.detailAccount.value?.id).toBe('A')
    expect(router.currentRoute.value.fullPath).toBe('/accounts?x=3#keep')
    expect(calls).toEqual(['/api/requests'])
  } finally { stop() }
})

test('account page refresh includes both directories, waits for them, and reports partial failure without clearing data', async () => {
  const { calls, directory, pool, hold, fail, preset } = poolFixture()
  const { vm, stop } = await mount(Accounts)
  try {
    const groups = hold(directory[1])
    let finished = false
    const refreshing = refreshCurrentPage().finally(() => { finished = true })
    await Bun.sleep(0)
    groups.resolve(Response.json(['latest']))
    expect(finished).toBe(false)
    expect(await refreshing).toBe(true)
    expect(calls.sort()).toEqual([...pool, ...directory].sort())
    const store = vm.accountsStore
    for (const path of directory) {
      fail.add(path)
      expect(await refreshCurrentPage()).toBe(false)
      expect([store.presets, store.groups]).toEqual([[preset], ['latest']])
      expect([store.presetState, store.groupState]).toEqual(path === directory[0] ? ['error', 'ready'] : ['ready', 'error'])
      fail.clear()
    }
    expect(await refreshCurrentPage()).toBe(true)
    expect([store.presetState, store.groupState]).toEqual(['ready', 'ready'])
  } finally { stop() }
})

test.each(['presets', 'groups'])('late %s poll cannot undo the authoritative read after a write', async kind => {
  const { directory, hold, preset } = poolFixture()
  const { vm, stop } = await mount(Accounts)
  try {
    const store = vm.accountsStore
    const old = hold(directory[kind === 'presets' ? 0 : 1])
    const poll = kind === 'presets' ? store.fetchPresets() : store.fetchGroups()
    if (kind === 'presets') await store.createSnapshotPreset(snapshotRequest)
    else {
      store.listReady = true
      expect(await store.updateAccountGroup('A', 'latest', groupRevision)).toEqual(moved)
    }
    old.resolve(Response.json([]))
    await poll
    expect(store[kind]).toEqual(kind === 'presets' ? [preset] : ['latest'])
    expect(old.signal?.aborted).toBe(true)
  } finally { stop() }
})

test('overlapping account refreshes share all five GETs; a write supersedes just its affected read', async () => {
  const { calls, directory, pool, hold, preset } = poolFixture()
  const { vm, stop } = await mount(Accounts)
  try {
    const held = [...pool, ...directory].map(hold)
    const a = refreshCurrentPage()
    const b = refreshCurrentPage()
    const reads = calls.slice()
    const saved = vm.accountsStore.createSnapshotPreset(snapshotRequest)
    await Bun.sleep(0)
    held.forEach(gate => gate.release())
    await saved
    expect(await Promise.all([a, b])).toEqual([refreshSuperseded, refreshSuperseded])
    expect(reads.sort()).toEqual([...pool, ...directory].sort())
    expect(held.map(gate => gate.signal?.aborted)).toEqual([false, false, false, true, false])
    expect(vm.accountsStore.presets).toEqual([preset])
  } finally { stop() }
})

test('new login cannot join or accept directory results from an earlier session', async () => {
  const { directory, hold, preset } = poolFixture()
  const { vm, stop } = await mount(Accounts)
  try {
    const store = vm.accountsStore
    const old = hold(directory[0])
    const first = store.fetchPresets()
    setToken(getToken())
    const second = store.fetchPresets()
    old.resolve(Response.json([]))
    await Promise.all([first, second])
    expect(old.signal?.aborted).toBe(true)
    expect(store.presets).toEqual([preset])
  } finally { stop() }
})

test('overlapping dashboard refreshes share a read, but the post-switch refresh replaces all three old account GETs', async () => {
  const { calls, pool, hold } = poolFixture()
  const { vm, stop } = await mount(Dashboard)
  try {
    const dashboard = [pool[0], pool[1], '/rotation/summary', '/api/requests/stats']
    const held = dashboard.map(hold)
    const a = refreshCurrentPage()
    const b = refreshCurrentPage()
    const reads = calls.slice()
    await vm.handleQuickSwitch()
    held.forEach(gate => gate.release())
    expect(await Promise.all([a, b])).toEqual([refreshSuperseded, refreshSuperseded])
    expect(reads.sort()).toEqual(dashboard.slice().sort())
    expect(held.map(gate => gate.signal?.aborted)).toEqual([true, true, true, false])
    expect(vm.accountsStore.accounts).toEqual([account('B')])
    expect(calls.slice(reads.length)).toEqual(['/rotation/next', ...dashboard.slice(0, 3)])
  } finally { stop() }
})

// Real AccountsView setup and polling. Keep Pinia alive while the route is
// unmounted, as the authenticated layout does. Record, don't wait for, timers.
async function withDirectoryVisits(check: (ui: {
  store: ReturnType<typeof useAccountsStore>
  revisit: () => Promise<number[]>
  visible: () => Promise<void>
}) => Promise<void>) {
  const layout = { pinia: createPinia(), filters: createDirectoryFilters() }
  const store = useAccountsStore(layout.pinia)
  const original = ['window', 'document'].map(key => [key, Object.getOwnPropertyDescriptor(globalThis, key)] as const)
  const doc = Object.assign(new EventTarget(), { hidden: false })
  const delays: number[] = []
  const window = {
    location: { protocol: 'https:' },
    setTimeout(fn: () => void, ms: number) {
      delays.push(ms)
      return setTimeout(fn, 60000) // No real 1 ms callback at the simulated deadline.
    },
  }
  let close: (() => void) | undefined
  async function revisit() {
    close?.()
    delays.length = 0
    close = (await mount(Accounts, undefined, '/accounts', layout)).stop
    await Bun.sleep(0)
    return [...delays].sort((a, b) => a - b)
  }
  async function visible() {
    doc.hidden = true
    doc.dispatchEvent(new Event('visibilitychange'))
    doc.hidden = false
    doc.dispatchEvent(new Event('visibilitychange'))
    await Bun.sleep(0)
  }
  try {
    Object.defineProperty(globalThis, 'window', { configurable: true, value: window })
    Object.defineProperty(globalThis, 'document', { configurable: true, value: doc })
    await check({ store, revisit, visible })
  } finally {
    close?.()
    for (const [key, descriptor] of original) {
      if (descriptor) Object.defineProperty(globalThis, key, descriptor)
      else Reflect.deleteProperty(globalThis, key)
    }
  }
}

test('revisits reuse even empty directories only until each original deadline; explicit checks bypass both', async () => {
  const { calls, data, directory, pool } = poolFixture()
  directory.forEach(path => { data[path] = [] })
  const clock = spyOn(performance, 'now').mockReturnValue(0)
  spyOn(Date, 'now').mockReturnValue(1000)
  await withDirectoryVisits(async ({ revisit, store, visible }) => {
    const all = [...pool, ...directory].sort()
    expect(await revisit()).toEqual([8000, 60000, 60000])
    expect(calls.splice(0).sort()).toEqual(all)
    clock.mockReturnValue(4000)
    expect(await revisit()).toEqual([4000, 56000, 56000])
    expect(calls).toEqual([])
    await store.fetchGroups('fresh')
    expect(calls.splice(0)).toEqual([directory[1]])
    clock.mockReturnValue(59999)
    expect(await revisit()).toEqual([1, 4001, 8000])
    expect(calls.splice(0).sort()).toEqual([...pool].sort())
    clock.mockReturnValue(60000)
    expect(await revisit()).toEqual([4000, 7999, 60000])
    expect(calls.splice(0)).toEqual([directory[0]])
    expect(await refreshCurrentPage()).toBe(true)
    expect(calls.splice(0).sort()).toEqual(all)
    await visible()
    expect(calls.splice(0).sort()).toEqual(all)
  })
})

test.each(['presets', 'groups'])('only failed %s retry; rapid revisits share the retry in flight', async kind => {
  const { calls, directory, fail, hold, preset } = poolFixture()
  spyOn(performance, 'now').mockReturnValue(0)
  spyOn(Date, 'now').mockReturnValue(1000)
  await withDirectoryVisits(async ({ revisit, store }) => {
    await revisit()
    const path = directory[kind === 'presets' ? 0 : 1]
    fail.add(path)
    expect(await refreshCurrentPage()).toBe(false)
    expect([store.presets, store.groups]).toEqual([[preset], ['latest']])
    calls.length = 0
    fail.clear()
    const retry = hold(path)
    try {
      await revisit()
      await revisit()
      expect(calls).toEqual([path])
      expect(retry.signal?.aborted).toBe(false)
    } finally { retry.release() }
    await Bun.sleep(0)
    expect([store.presetState, store.groupState]).toEqual(['ready', 'ready'])
    await revisit()
    expect(calls).toEqual([path])
  })
})

test.each([{}, null, [42], ['A', null]].map(body => ({ body })))(
  'an invalid groups payload %p keeps last good labels and retries on return', async ({ body }) => {
    const { calls, directory, data } = poolFixture()
    await withDirectoryVisits(async ({ revisit, store }) => {
      await revisit()
      data[directory[1]] = body
      expect(await refreshCurrentPage()).toBe(false)
      expect(store.groupState).toBe('error')
      expect(store.groups).toEqual(['latest'])
      data[directory[1]] = ['fresh']
      calls.length = 0
      await revisit()
      expect(calls).toEqual([directory[1]])
      expect(store.groups).toEqual(['fresh'])
    })
  },
)

test('re-login never defers either directory, even after two successful empty responses', async () => {
  const { calls, directory, data } = poolFixture()
  await withDirectoryVisits(async ({ revisit, store }) => {
    await revisit()
    directory.forEach(path => { data[path] = [] })
    await refreshCurrentPage()
    calls.length = 0
    setToken(getToken())
    store.syncReadSession()
    expect([store.presetState, store.groupState]).toEqual(['loading', 'loading'])
    await revisit()
    expect(calls.filter(path => path.endsWith('/list')).sort()).toEqual([...directory].sort())
  })
})

test.each([true, false])('an uncertain snapshot invalidates a pre-write directory (pending=%p) without replay', async pending => {
  const { calls, hold, directory, fail, preset } = poolFixture()
  const save = '/api/accounts/presets/snapshot/once'
  await withDirectoryVisits(async ({ revisit, store }) => {
    await revisit()
    calls.length = 0
    const delayed = pending ? hold(directory[0]) : undefined
    const read = delayed && store.fetchPresets()
    fail.add(save)
    expect(await store.createSnapshotPreset(snapshotRequest)).toBeNull()
    expect(calls.splice(0)).toEqual(pending ? [directory[0], save] : [save])
    delayed?.resolve(Response.json([]))
    expect(await read).toBeUndefined()
    expect(store.presets).toEqual([preset])
    await revisit()
    expect(calls).toEqual([directory[0]])
  })
})

test.each(['import-cookies', 'probe-import', 'import-bundle'])('%s checks groups after a write and never reuses the pre-write poll', async action => {
  const { calls, hold, directory, data, pool } = poolFixture()
  const path = '/api/accounts/' + action
  data[path] = { cookie_count: 1, imported_count: 1, auth_user: '0' }
  await withDirectoryVisits(async ({ revisit, store }) => {
    await revisit()
    const old = hold(directory[1])
    const prior = store.fetchGroups()
    data[directory[1]] = ['after']
    calls.length = 0
    try {
      const saved = action === 'import-bundle' ? store.importBundle({}) :
        action === 'import-cookies' ? store.importCookies({ cookies: '' }) : store.probeAndImport({ cookies: '' })
      expect(await saved).toBe(true)
      expect(calls.splice(0).sort()).toEqual([path, ...pool, directory[1]].sort())
    } finally { old.resolve(Response.json(['before'])) }
    expect(await prior).toBeUndefined()
    expect(store.groups).toEqual(['after'])
    await revisit()
    expect(calls).toEqual([])
  })
})

test('partial HTTP successes cannot become reusable directories or acknowledge an uncertain write', async () => {
  const { calls, directory, hold } = poolFixture()
  await withDirectoryVisits(async ({ revisit, store }) => {
    await revisit()
    const partial = hold(directory[1])
    const check = store.fetchGroups()
    partial.resolve(Response.json(['incomplete'], { status: 206 }))
    expect(await check).toBe(false)
    expect(store.groups).toEqual(['latest'])
    const receipt = hold('/api/accounts/presets/snapshot/once')
    const save = store.createSnapshotPreset(snapshotRequest)
    receipt.resolve(new Response(null, { status: 204 }))
    expect(await save).toBeNull()
    calls.length = 0
    await revisit()
    expect(calls.sort()).toEqual([...directory].sort())
  })
})

test('an old import failure cannot refresh the new session or release another import', async () => {
  const { calls, directory, pool, hold } = poolFixture()
  const path = '/api/accounts/import-bundle'
  await withDirectoryVisits(async ({ revisit, store }) => {
    await revisit()
    const old = hold(path)
    const previous = store.importBundle({})
    setToken(getToken())
    store.syncReadSession()
    expect(store.importing).toBe(false)
    await revisit()
    const latest = hold(path)
    const next = store.importBundle({})
    calls.length = 0
    old.resolve(Response.json({}, { status: 503 }))
    expect(await previous).toBe(false)
    expect(store.importing).toBe(true)
    expect(calls).toEqual([])
    latest.resolve(Response.json({}, { status: 503 }))
    expect(await next).toBe(false)
    expect(store.importing).toBe(false)
    expect(calls.sort()).toEqual([...pool, directory[1]].sort())
  })
})

test('losing a snapshot receipt during the first list read cannot leave it loading or leak old rows', async () => {
  const { directory, hold, fail, calls } = poolFixture()
  await withDirectoryVisits(async ({ revisit, store }) => {
    const old = hold(directory[0])
    await revisit()
    fail.add('/api/accounts/presets/snapshot/once')
    try {
      expect(await store.createSnapshotPreset(snapshotRequest)).toBeNull()
      expect(old.signal?.aborted).toBe(true)
      expect(store.presetState).toBe('error')
      calls.length = 0
      await revisit()
      expect(calls).toEqual([directory[0]])
    } finally { old.resolve(Response.json([])) }
    await Bun.sleep(0)
    expect(store.presetState).toBe('ready')
    expect(store.presets).toHaveLength(1)
  })
})

test.each([-1, 60000])('a wall clock jump of %i ms cannot extend directory timing across sleep', async elapsed => {
  const { calls, directory } = poolFixture()
  spyOn(performance, 'now').mockReturnValue(1000)
  const wall = spyOn(Date, 'now').mockReturnValue(5000)
  await withDirectoryVisits(async ({ revisit }) => {
    await revisit()
    calls.length = 0
    wall.mockReturnValue(5000 + elapsed)
    await revisit()
    expect(calls.filter(path => path.endsWith('/list')).sort()).toEqual([...directory].sort())
  })
})

test('short revisits use the original successful pool check deadline, not a new interval', async () => {
  spyOn(Date, 'now').mockReturnValue(1000)
  const { calls, hold } = poolFixture()
  const now = spyOn(performance, 'now').mockReturnValue(1000)
  const { vm, stop } = await mount(Accounts)
  try {
    const store = vm.accountsStore
    expect(store.initialPoolDelay('full', 8000)).toBe(0)
    expect(await store.fetchAll('join')).toBe(true)
    now.mockReturnValue(2000)
    const oldSummary = hold('/rotation/summary')
    const inFlight = store.fetchDashboard('join')
    expect(store.initialPoolDelay('full', 8000)).toBe(0)
    oldSummary.release()
    expect(await inFlight).toBe(true)
    expect(store.initialPoolDelay('full', 8000)).toBe(7000)
    expect(store.initialPoolDelay('dashboard', 10000)).toBe(10000)
    now.mockReturnValue(8999)
    expect(store.initialPoolDelay('full', 8000)).toBe(1)
    now.mockReturnValue(9000)
    expect(store.initialPoolDelay('full', 8000)).toBe(0)
    expect(store.initialPoolDelay('dashboard', 10000)).toBe(3000)
    expect(calls).toHaveLength(6)
    // Explicit refresh issues real requests even when its initial delay would be nonzero.
    await refreshCurrentPage()
    expect(calls).toHaveLength(11)
  } finally { stop() }
})

test('a new session does not defer polling or render saved account and rotation data', async () => {
  const { hold, directory } = poolFixture()
  const { vm, stop } = await mount(Accounts)
  const oldToken = getToken()
  try {
    const store = vm.accountsStore
    await refreshCurrentPage()
    expect(store.initialPoolDelay('full', 8000)).toBeGreaterThan(0)
    expect(store.accounts).toEqual([account('B')])
    expect(store.groups).toEqual(['latest'])
    expect(vm.systemStore.rotation).toEqual(rotation)
    await vm.systemStore.fetchStats()
    expect(vm.systemStore.stats).toEqual(emptyStats)
    const slow = hold(directory[1])
    const oldStats = hold('/api/requests/stats')
    const prior = store.fetchGroups()
    const statsRead = vm.systemStore.fetchStats()
    setToken(oldToken) // Reusing the same string still creates a different session generation.
    expect(store.initialPoolDelay('full', 8000)).toBe(0)
    store.syncReadSession()
    expect([store.accounts, store.groups, store.presets, store.activeAccount, vm.systemStore.rotation, vm.systemStore.stats]).toEqual([
      [], [], [], null, null, null,
    ])
    slow.release()
    oldStats.release()
    await prior
    await statsRead
    expect(oldStats.signal?.aborted).toBe(true)
    expect(vm.systemStore.stats).toBeNull()
    expect(store.groups).toEqual([])
    expect(await refreshCurrentPage()).toBe(true)
    expect(store.accounts).toEqual([account('B')])
    expect(store.groups).toEqual(['latest'])
  } finally { setToken(oldToken); stop() }
})

test('failed pool checks and writes do not extend older snapshot timing', async () => {
  const { fail, pool } = poolFixture()
  const { vm, stop } = await mount(Accounts)
  try {
    const store = vm.accountsStore
    await store.fetchDashboard('join')
    await store.fetchAll('join')
    expect(store.initialPoolDelay('full', 8000)).toBeGreaterThan(0)
    fail.add('/rotation/summary')
    expect(await store.fetchDashboard('join')).toBe(false)
    expect(store.initialPoolDelay('full', 8000)).toBe(0)
    expect(store.initialPoolDelay('dashboard', 10000)).toBe(0)
    fail.clear()
    expect(await store.fetchAll()).toBe(true)
    expect(store.initialPoolDelay('full', 8000)).toBeGreaterThan(0)
    fail.add(pool[2])
    // A write must attempt reconciliation immediately. A failed read after
    // the write does not renew either success deadline.
    await vm.handleForceNext()
    expect(store.initialPoolDelay('full', 8000)).toBe(0)
    expect(store.initialPoolDelay('dashboard', 10000)).toBe(0)
  } finally { stop() }
})

test.each(['/rotation', '/rotation/summary'])('an unconfirmed %s never extends a warm revisit', async path => {
  const { calls, data, hold, pool } = poolFixture()
  const pinia = createPinia(), store = useAccountsStore(pinia), system = useSystemStore(pinia)
  const read = path === '/rotation' ? store.fetchAll : store.fetchDashboard
  const report = { accounts: { B: { session_expired: true, requests: 9, model_requests: { kept: 9 } } } }
  data[pool[2]] = report
  data['/rotation/summary'] = { accounts: { B: { session_expired: true } } }
  for (const res of [new Response(null, { status: 204 }), new Response('  '), Response.json({ accounts: [] }),
    Response.json(rotation, { status: 206 }), Response.json({ detail: 'unavailable' }, { status: 503 })]) {
    const gate = hold(path)
    calls.length = 0
    const pending = read('join'), joined = read('join')
    gate.resolve(res)
    expect(await Promise.all([pending, joined])).toEqual([false, false])
    expect(calls).toEqual([pool[0], pool[1], path])
    expect(system.rotationError).toBeTruthy()
    if (res.status === 503) expect(system.rotationError).toBe('unavailable')
    expect([store.poolHealth.ready, store.sidebarReady]).toEqual([null, null])
    expect(store.initialPoolDelay('full', 8000)).toBe(0)
    expect(store.initialPoolDelay('dashboard', 10000)).toBe(0)
    if (res.status !== 204) {
      expect(store.poolHealth.expired).toBe(1)
      expect(store.accountRows[0].requests).toBe(9)
    }
    expect(await store.fetchAll('join')).toBe(true)
    expect(await store.fetchDashboard('join')).toBe(true)
    expect(system.rotationError).toBeNull()
    expect(store.initialPoolDelay('full', 8000)).toBeGreaterThan(0)
    expect(store.initialPoolDelay('dashboard', 10000)).toBeGreaterThan(0)
  }
})

test('a late malformed full report can invalidate detail only, not the newer summary or its deadline', async () => {
  const { hold, data } = poolFixture()
  const pinia = createPinia(), store = useAccountsStore(pinia), system = useSystemStore(pinia)
  data['/rotation'] = { accounts: { B: { requests: 7 } } }
  expect(await store.fetchAll('join')).toBe(true)
  const gate = hold('/rotation')
  const detail = system.fetchRotation()
  data['/rotation/summary'] = { accounts: { B: { availability: 'partial' } } }
  expect(await store.fetchDashboard('join')).toBe(true)
  gate.resolve(Response.json({ accounts: null }))
  expect(await detail).toBe(false)
  expect(store.accountRows[0].requests).toBe(7)
  expect(store.quotaUnconfirmed).toBe(true)
  expect(store.poolHealth.limited).toBe(1)
  expect(system.rotationError).toBeNull()
  expect(useToastStore(pinia).toasts).toEqual([])
  expect(store.initialPoolDelay('full', 8000)).toBe(0)
  expect(store.initialPoolDelay('dashboard', 10000)).toBeGreaterThan(0)
  expect(await store.fetchAll('join')).toBe(true)
  expect(store.quotaUnconfirmed).toBe(false)
})

test.each(['/rotation', '/rotation/summary'])('discard an invalid %s held behind an obsolete list', async path => {
  const { hold, data } = poolFixture()
  const pinia = createPinia(), store = useAccountsStore(pinia), system = useSystemStore(pinia)
  const list = hold('/api/accounts')
  data[path] = {}
  const prior = path === '/rotation' ? store.fetchAll() : store.fetchDashboard()
  await Bun.sleep(0)
  expect(system.rotationError).toBeNull()
  data['/rotation'] = { accounts: { B: { requests: 3 } } }
  expect(await store.fetchAll()).toBe(true)
  list.release()
  expect(await prior).toBeUndefined()
  expect(system.rotationError).toBeNull()
  expect(store.quotaUnconfirmed).toBe(false)
  expect(store.accountRows[0].requests).toBe(3)
  expect(useToastStore(pinia).toasts).toEqual([])
})

test('a warm account revisit combines current dashboard health and metadata with retained quota details', async () => {
  const { calls, data, fail } = poolFixture()
  const { vm, stop } = await mount(Accounts)
  try {
    const store = vm.accountsStore
    const listed = { ...account('B'), group: 'first', tier: 'Free', last_used: null }
    const details = { ...listed, last_used: '2026-12-01', availability: 'ready', model_requests: { test: 17 } }
    data['/api/accounts'] = [listed]
    data['/rotation'] = { ...rotation, accounts: { B: details } }
    expect(await store.fetchAll('join')).toBe(true)
    const original = store.accountRows[0]
    const changed = { ...listed, enabled: false, group: 'second', tier: 'Pro', email: 'changed@example.test' }
    data['/api/accounts'] = [changed]
    data['/rotation/summary'] = { ...rotation, accounts: { B: { enabled: false, availability: 'disabled' } } }
    expect(await store.fetchDashboard('join')).toBe(true)
    expect(store.initialPoolDelay('full', 8000)).toBeGreaterThan(0)
    expect(calls).toHaveLength(6)
    expect(store.poolHealth.disabled).toBe(1)
    expect(vm.enabledCount.value).toBe(0)
    const row = store.accountRows[0]
    expect(row).toMatchObject({ ...changed, availability: 'disabled', last_used: details.last_used })
    expect(row.model_requests).toBe(original.model_requests)
    expect(await store.fetchDashboard('join')).toBe(true)
    expect(store.accountRows[0]).toBe(row)
    fail.add('/rotation')
    expect(await store.fetchAll('join')).toBe(false)
    expect(store.initialPoolDelay('full', 8000)).toBe(0)
    expect(store.accountRows[0]).toBe(row)
    fail.clear()
    fail.add('/api/accounts')
    data['/rotation'] = { ...rotation, accounts: { B: { ...listed, model_requests: { test: 20 } } } }
    expect(await store.fetchAll('join')).toBe(false)
    expect(store.initialPoolDelay('full', 8000)).toBe(0)
    expect(vm.enabledCount.value).toBe(1)
    expect(store.accountRows[0].enabled).toBe(true)
    expect(store.accountRows[0].group).toBe('second')
    fail.clear()
    data['/rotation'] = { ...rotation, accounts: { B: { ...changed, model_requests: { test: 20 } } } }
    expect(await store.fetchAll('join')).toBe(true)
    expect(store.accountRows[0].model_requests).toEqual({ test: 20 })
    expect(store.accountRows[0].availability).toBeUndefined()
  } finally { stop() }
})

test.each(['/rotation', '/rotation/summary'])('a failed %s cannot undo newer list flags or erase runtime detail', async path => {
  const { fail, data } = poolFixture()
  const { vm, stop } = await mount(Accounts)
  try {
    const store = vm.accountsStore
    const full = { enabled: true, verification_required: false, session_expired: true, model_requests: { test: 1 } }
    data['/rotation'] = { ...rotation, accounts: { B: full } }
    expect(await store.fetchAll('join')).toBe(true)
    fail.add(path)
    data['/api/accounts'] = [{ ...account('B'), enabled: false, verification_required: true }]
    const read = path === '/rotation' ? store.fetchAll : store.fetchDashboard
    expect(await read('join')).toBe(false)
    expect(vm.systemStore.rotationError).not.toBeNull()
    expect(store.accountRows[0]).toMatchObject({ ...full, enabled: false, verification_required: true })
    expect(store.poolHealth.verification).toBe(1)
    expect(vm.enabledCount.value).toBe(0)
    expect(vm.systemStore.rotation.accounts.B).toEqual(full)
    expect(store.initialPoolDelay('full', 8000)).toBe(0)
    expect(store.initialPoolDelay('dashboard', 10000)).toBe(0)
    fail.clear()
    data['/api/accounts'] = [account('B')]
    data['/rotation/summary'] = { ...rotation, accounts: { B: full } }
    expect(await read('join')).toBe(true)
    expect(vm.systemStore.rotationError).toBeNull()
    expect(vm.enabledCount.value).toBe(1)
    expect(store.poolHealth.expired).toBe(1)
  } finally { stop() }
})

async function usageFixture() {
  const fixture = poolFixture()
  const { data } = fixture
  const original = { ...account('A'), created_at: 'first', edit_instance: 'a'.repeat(32), last_used: null }
  const replacement = { ...original, edit_instance: 'b'.repeat(32) }
  const keep = account('B')
  const stats = { model_requests: { before: 7 }, today_total_requests: 7, last_used: 'old', session_expired: true }
  data['/api/accounts'] = [original, keep]
  data['/rotation'] = { ...rotation, accounts: { A: stats, B: { model_requests: { kept: 3 } } } }
  const { vm, stop } = await mount(Accounts)
  const store = vm.accountsStore
  expect(await store.fetchAll('join')).toBe(true)
  const [prior, second] = store.accountRows
  return { ...fixture, original, replacement, keep, store, system: vm.systemStore, stop, prior, second }
}

test.each(['full', 'summary', 'failed summary', 'created', 'lost tag', 'reappear'])(
  'unpaired usage and runtime health are not reused after an instance change: %s', async mode => {
    const { store, data, fail, stop, original, replacement, keep, second, system } = await usageFixture()
    try {
      const summary = mode.includes('summary')
      const target = mode === 'created' ? { ...original, created_at: 'new' } :
        mode === 'lost tag' ? { ...original, edit_instance: undefined } : replacement
      if (mode === 'reappear') {
        data['/api/accounts'] = [keep]
        await store.fetchDashboard('join')
        expect(store.rotationAccounts.A).toBeUndefined()
      }
      data['/api/accounts'] = [keep, target]
      data['/rotation/summary'] = { ...rotation, accounts: { A: { availability: 'partial' } } }
      if (mode !== 'summary') fail.add(summary ? '/rotation/summary' : '/rotation')
      const read = summary ? store.fetchDashboard : store.fetchAll
      expect(await read('join')).toBe(mode === 'summary')
      expect(store.accountRows[0]).toBe(second)
      const row = store.accountRows[1]
      expect([row.model_requests, row.today_total_requests, row.session_expired, row.last_used]).toEqual([
        undefined, undefined, undefined, null,
      ])
      expect(store.poolHealth.expired).toBe(0)
      expect(store.poolHealth.limited).toBe(mode === 'summary' ? 1 : 0)
      expect(system.rotation.accounts.A).toBeUndefined()
      expect(store.initialPoolDelay('full', 8000)).toBe(0)
      if (mode === 'summary') {
        expect(store.initialPoolDelay('dashboard', 10000)).toBeGreaterThan(0)
        await read('join')
        expect(store.initialPoolDelay('full', 8000)).toBe(0)
      }
      // A current report may legitimately repeat counts keyed by account ID.
      fail.clear()
      expect(await store.fetchAll('join')).toBe(true)
      expect(store.accountRows[1].model_requests).toEqual({ before: 7 })
      expect(store.initialPoolDelay('full', 8000)).toBeGreaterThan(0)
    } finally { stop() }
  },
)

test.each(['/api/accounts', '/api/accounts/active', '/rotation'])(
  'publish the new list and successful full report together when waiting for %s', async path => {
    const { store, data, hold, stop, prior, replacement, keep } = await usageFixture()
    try {
      const gate = hold(path)
      data['/api/accounts'] = [replacement, keep]
      data['/rotation'] = { ...rotation, accounts: { A: { model_requests: { after: 2 }, last_used: 'new' } } }
      const pending = store.fetchAll('join')
      await Bun.sleep(0)
      const before = store.accountRows[0]
      gate.release()
      expect(await pending).toBe(true)
      expect(before).toBe(prior)
      expect(store.accountRows[0]).toMatchObject({ edit_instance: replacement.edit_instance, model_requests: { after: 2 }, last_used: 'new' })
      expect(store.poolHealth.expired).toBe(0)
    } finally { stop() }
  },
)

test.each(['pool', 'direct', 'prepared', 'same', 'list failed', 'session'])(
  'late full report across a dashboard refresh: %s', async mode => {
    const { store, system, data, fail, hold, stop, keep, original, replacement } = await usageFixture()
    const token = getToken()
    try {
      const gate = hold(mode === 'prepared' ? '/api/accounts/active' : '/rotation')
      data['/rotation'] = { ...rotation, accounts: { A: { model_requests: { late: 9 }, session_expired: true } } }
      const pending = mode === 'direct' ? system.fetchRotation() : store.fetchAll('join')
      await Bun.sleep(0)
      if (mode === 'session') {
        setToken(token)
        store.syncReadSession()
      }
      if (mode === 'list failed') fail.add('/api/accounts')
      const target = mode === 'same' ? { ...original, name: 'renamed', tier: 'Pro' } : replacement
      data['/api/accounts'] = [keep, target]
      data['/rotation/summary'] = { ...rotation, accounts: { A: { availability: 'partial' } } }
      expect(await store.fetchDashboard('join')).toBe(mode !== 'list failed')
      gate.release()
      await pending
      const row = store.accountRows.find((r: { id: string }) => r.id === 'A')
      expect(row.model_requests).toEqual(mode === 'same' || mode === 'list failed' ? { late: 9 } : undefined)
      expect(store.poolHealth.limited).toBe(1)
      expect(store.poolHealth.expired).toBe(0)
    } finally {
      if (mode === 'session') setToken(token)
      stop()
    }
  },
)

test.each(['full', 'summary'])('a separate %s read cannot reattach stale fields while the account list is pending', async scope => {
  const { store, system, data, hold, stop, replacement, keep } = await usageFixture()
  try {
    const list = hold('/api/accounts')
    data['/api/accounts'] = [replacement, keep]
    data['/rotation'] = { ...rotation, accounts: { A: { model_requests: { current: 2 } } } }
    const pool = store.fetchAll('join')
    await Bun.sleep(0)
    const standalone = hold(scope === 'full' ? '/rotation' : '/rotation/summary')
    const other = scope === 'full' ? system.fetchRotation() : system.fetchRotationSummary()
    list.release()
    expect(await pool).toBe(false)
    expect(store.initialPoolDelay('full', 8000)).toBe(0)
    standalone.resolve(Response.json({ ...rotation, accounts: { A: { session_expired: true, model_requests: { stale: 9 } } } }))
    expect(await other).toBe(false)
    expect(store.accountRows[0].model_requests).toEqual(scope === 'summary' ? { current: 2 } : undefined)
    expect(store.poolHealth.expired).toBe(0)
  } finally { stop() }
})

test.each([true, false])('a separate full read racing failed pool rotation (committed=%p)', async committed => {
  const { store, system, data, hold, fail, stop, replacement, keep } = await usageFixture()
  try {
    const active = hold('/api/accounts/active')
    data['/api/accounts'] = [replacement, keep]
    fail.add('/rotation')
    const pool = store.fetchAll('join')
    await Bun.sleep(0)
    const standalone = hold('/rotation')
    const other = system.fetchRotation()
    if (committed) {
      standalone.release()
      expect(await other).toBe(true)
    }
    active.release()
    expect(await pool).toBe(false)
    if (!committed) {
      expect(standalone.signal?.aborted).toBe(true)
      standalone.release()
      expect(await other).toBe(false)
    }
    expect(store.accountRows[0].model_requests).toBeUndefined()
    expect(store.accountRows[1].model_requests).toEqual({ kept: 3 })
    expect(store.poolHealth.expired).toBe(0)
  } finally { stop() }
})

test('a newly listed account cannot inherit an orphan report from before it joined the list', async () => {
  const { store, data, stop, replacement, keep } = await usageFixture()
  try {
    data['/api/accounts'] = [keep]
    expect(await store.fetchAll('join')).toBe(true)
    data['/api/accounts'] = [replacement, keep]
    expect(await store.fetchDashboard('join')).toBe(true)
    expect(store.accountRows[0].model_requests).toBeUndefined()
    expect(store.initialPoolDelay('full', 8000)).toBe(0)
  } finally { stop() }
})

test.each([true, false])('a row showing enabled=%p sends the intended state instead of inverting unseen changes', async enabled => {
  const revision = 'b'.repeat(32)
  const { vm, stop } = await mount(Row, { account: { ...account('B'), enabled, verification_required: !enabled, delete_revision: revision }, active: false })
  vm.accountsStore.listReady = true
  const writes: unknown[] = [], reads: string[] = []
  spyOn(globalThis, 'fetch').mockImplementation(async (url, init) => {
    const path = String(url)
    if (path === '/api/accounts/toggle/checked') {
      writes.push(JSON.parse(String(init?.body)))
      return Response.json({ ok: true, id: 'B', revision, enabled: !enabled })
    }
    reads.push(path)
    if (path === '/api/accounts') return Response.json([account('B')])
    if (path === '/api/accounts/active') return Response.json(account('B'))
    return Response.json(rotation)
  })
  try {
    await vm.handleToggleEnabled()
    expect(writes).toEqual([{
      id: 'B', enabled: !enabled, expected_revision: revision, expected_enabled: enabled, expected_verification_required: !enabled,
    }])
    expect(reads).toEqual(['/api/accounts', '/api/accounts/active', '/rotation'])
  } finally { stop() }
})

for (const failure of ['no version', 'stale', 'lost receipt', 'wrong result']) {
  test('single switch refreshes without replay after ' + failure, async () => {
    const revision = 'c'.repeat(32)
    const target = { ...account('B'), delete_revision: failure === 'no version' ? '' : revision, verification_required: false }
    const { vm, stop } = await mount(Row, { account: target, active: false })
    vm.accountsStore.listReady = true
    const paths: string[] = []
    spyOn(globalThis, 'fetch').mockImplementation(async url => {
      const path = String(url)
      paths.push(path)
      if (path === '/api/accounts/toggle/checked') {
        if (failure === 'stale') return Response.json({ code: 'account_toggle_conflict' }, { status: 409 })
        if (failure === 'lost receipt') throw new Error('connection closed')
        return Response.json({ ok: true, id: 'B', revision, enabled: true })
      }
      if (path === '/api/accounts') return Response.json([{ ...target, name: 'Reviewed' }])
      if (path === '/api/accounts/active') return Response.json(account('B'))
      return Response.json(rotation)
    })
    try {
      await vm.handleToggleEnabled()
      expect(paths).toEqual([
        ...(failure === 'no version' ? [] : ['/api/accounts/toggle/checked']),
        '/api/accounts', '/api/accounts/active', '/rotation',
      ])
      expect(vm.accountsStore.accounts[0].name).toBe('Reviewed')
      expect(vm.togglingEnabled.value).toBe(false)
    } finally { stop() }
  })
}

const { default: GroupEditor } = await import('account-refresh:components/accounts/AccountGroupEditor')
const groupRow = (group: string, revision = groupRevision) => ({ ...account('A'), group, group_revision: revision })
async function openGroup(group = 'Blue') {
  const row = groupRow(group)
  const mounted = await mount(GroupEditor, { account: row })
  mounted.vm.store.accounts = [{ ...row }]
  mounted.vm.store.listReady = true
  return mounted
}

test('an account moving out of a filter keeps the draft; the new group must be acknowledged without auto-saving', async () => {
  const { vm, stop } = await openGroup()
  const { calls } = poolFixture()
  try {
    vm.draft.value = 'draft'
    vm.store.accounts = [groupRow('Green', 'b'.repeat(32))]
    await vm.save()
    expect(vm.canSave.value).toBe(false)
    expect(vm.draft.value).toBe('draft')
    vm.reviewChange()
    expect(vm.canSave.value).toBe(true)
    expect(vm.draft.value).toBe('draft')
    vm.store.accounts = []
    await vm.save()
    expect(vm.canSave.value).toBe(false)
    expect(calls).toEqual([])
  } finally { stop() }
})

test.each(['Blue', '', ' Blue '])('save once using the revision of raw group %j regardless of display normalization', async group => {
  const { vm, stop } = await openGroup(group)
  const { calls, hold, requests } = poolFixture()
  const path = movePath
  try {
    await vm.save()
    expect(calls).toEqual([])
    vm.draft.value = ' 新组 '
    const pending = hold(path)
    const saved = vm.save()
    await vm.save()
    expect(calls).toEqual([path])
    const [, init] = requests.mock.calls[0]!
    expect(init?.method).toBe('POST')
    expect(JSON.parse(String(init?.body))).toEqual({ id: 'A', group: '新组', expected_revision: groupRevision })
    pending.resolve(Response.json({ ...moved, group: '新组' }))
    await saved
    expect(vm.failed.value).toBe(false)
  } finally { stop() }
})

test('IME confirmation and cancellation are not account changes; conflict refresh is not a retry', async () => {
  const { vm, stop } = await openGroup()
  const { calls, data, hold } = poolFixture()
  const path = movePath
  try {
    vm.draft.value = '输入中'
    for (const key of ['Enter', 'Escape']) {
      const stopPropagation = mock(() => {})
      vm.onKeydown({ key, isComposing: true, stopPropagation })
      expect(stopPropagation).toHaveBeenCalledTimes(1)
    }
    expect(calls).toEqual([])
    data['/api/accounts'] = [groupRow('other', 'b'.repeat(32))]
    const stale = hold(path)
    const saving = vm.save()
    stale.resolve(Response.json({ detail: 'stale' }, { status: 409 }))
    await saving
    expect([vm.saving.value, vm.draft.value, vm.current.value.group, vm.canSave.value]).toEqual([false, '输入中', 'other', false])
    await vm.save()
    expect(calls.filter(p => p === path)).toHaveLength(1)
  } finally { stop() }
})

test('reviewing an externally changed group does not turn an untouched input into a restore request', async () => {
  const { vm, stop } = await openGroup()
  const { calls } = poolFixture()
  try {
    vm.store.accounts = [groupRow('other', 'b'.repeat(32))]
    vm.reviewChange()
    expect(vm.draft.value).toBe('other')
    await vm.save()
    expect(calls).toEqual([])
  } finally { stop() }
})

test('replacing an account or moving it back to the same group requires explicit review of each new revision', async () => {
  const { vm, stop } = await openGroup()
  const { calls, requests } = poolFixture()
  try {
    vm.draft.value = 'latest'
    for (const revision of ['b'.repeat(32), 'c'.repeat(32)]) {
      vm.store.accounts = [groupRow('Blue', revision)]
      await vm.save()
      expect(vm.canSave.value).toBe(false)
      vm.reviewChange()
      expect(vm.canSave.value).toBe(true)
      expect(vm.draft.value).toBe('latest')
    }
    // A later unrelated profile edit should not invalidate a reviewed move.
    vm.store.accounts = [{ ...vm.store.accounts[0], name: 'rename', notes: 'saved', delete_revision: 'd'.repeat(32) }]
    expect(calls).toEqual([])
    await vm.save()
    expect(calls.filter(path => path === movePath)).toHaveLength(1)
    expect(JSON.parse(String(requests.mock.calls[0]![1]?.body))).toEqual({
      id: 'A', group: 'latest', expected_revision: 'c'.repeat(32),
    })
    // The response was for the first revision, not the reviewed one.
    expect(vm.failed.value).toBe(true)
  } finally { stop() }
})

test.each(['unsupported', 'malformed', 'unavailable', 'new session'])('do not rebind the open group editor on %s', async reason => {
  const { vm, stop } = await openGroup()
  const { calls } = poolFixture()
  const token = getToken()
  try {
    vm.draft.value = 'typed'
    if (reason === 'unsupported') delete vm.store.accounts[0].group_revision
    if (reason === 'malformed') vm.store.accounts[0].group_revision = [groupRevision]
    if (reason === 'unavailable') vm.store.listReady = false
    if (reason === 'new session') setToken(token)
    vm.reviewChange()
    await vm.save()
    expect(calls).toEqual([])
    expect(vm.draft.value).toBe('typed')
  } finally {
    stop()
    if (reason === 'new session') setToken(token)
  }
})

test.each(['wrong ID', 'wrong group', 'wrong revision', 'empty', 'not OK', '202', '405', 'lost', 'read failed'])(
  'an uncertain move (%s) refreshes once, retains input and never retries using PUT', async reason => {
    const { vm, stop } = await openGroup()
    const { calls, hold, data, pool, directory, fail } = poolFixture()
    try {
      vm.draft.value = 'latest'
      data[pool[0]] = [groupRow('latest', 'b'.repeat(32))]
      if (reason === 'read failed') fail.add(pool[0])
      const pending = hold(movePath)
      const saving = vm.save()
      const response = { ...moved }
      if (reason === 'wrong ID') response.id = 'B'
      if (reason === 'wrong group') response.group = 'other'
      if (reason === 'wrong revision') response.revision = 'b'.repeat(32)
      if (reason === 'not OK') response.ok = false
      if (reason === 'lost' || reason === 'read failed') pending.reject(new Error('lost'))
      else pending.resolve(Response.json(reason === 'empty' ? {} : response, {
        status: reason === '202' || reason === '405' ? Number(reason) : 200,
      }))
      await saving
      await vm.save()
      expect(calls).toEqual([movePath, ...pool, directory[1]])
      expect(vm.draft.value).toBe('latest')
      expect(vm.failed.value).toBe(true)
      expect(vm.canSave.value).toBe(false)
    } finally { stop() }
  },
)

test('switching from details to the editor keeps the same target outside the filtered list', async () => {
  const lookup = spyOn(globalThis, 'fetch').mockImplementation(async () => Response.json({ items: [] }))
  const { vm, stop } = await mount(Table, { accounts: [account('A')], activeId: 'A' })
  try {
    vm.accountsStore.accounts = [account('A'), account('B')]
    vm.openDetails('B')
    await nextTick()
    await vm.editDetails()
    expect(vm.detailAccount.value).toBeNull()
    expect(vm.editingAccount.value?.id).toBe('B')
    vm.accountsStore.accounts = [account('B'), account('A')]
    await nextTick()
    expect(vm.editingAccount.value?.id).toBe('B')
    expect(lookup).toHaveBeenCalledTimes(1)
  } finally { stop() }
})

const deleteRow = { ...account('a@pool'), name: 'Twin', delete_revision: 'a'.repeat(32) }
const deleteResult = { ok: true, id: deleteRow.id, revision: deleteRow.delete_revision, deleted: true }

test.each(['cancel', 'missing version', 'malformed version', 'session', 'unmounted', 'updated', 'gone', 'read failed'])(
  'delete confirmation never authorizes a different account, session or revision: %s', async scenario => {
    const token = getToken()
    const fetch = spyOn(globalThis, 'fetch').mockRejectedValue(new Error('unexpected request'))
    const row = { ...deleteRow, delete_revision: scenario === 'missing version' ? undefined :
      scenario === 'malformed version' ? [deleteRow.delete_revision] : deleteRow.delete_revision }
    const { vm, stop } = await mount(Table, { accounts: [row], activeId: '' })
    const prompt = useConfirm()
    try {
      vm.accountsStore.listReady = true
      const pending = vm.handleDeleteAccount(row)
      if (scenario.endsWith('version')) {
        expect(prompt.isOpen.value).toBe(false)
        expect(vm.toast.toasts.at(-1)?.message).toContain('升级服务')
      } else {
        expect(prompt.isOpen.value).toBe(true)
        expect(prompt.options.value.message).toContain(row.name)
        expect(prompt.options.value.message).toContain(row.id)
        if (scenario === 'session') setToken('another-user')
        if (scenario === 'updated') vm.accountsStore.accounts = [{ ...row, delete_revision: 'b'.repeat(32) }]
        if (scenario === 'gone') vm.accountsStore.accounts = []
        if (scenario === 'read failed') vm.accountsStore.listReady = false
        if (scenario === 'unmounted') stop()
        if (scenario === 'cancel') prompt.handleCancel()
        else prompt.handleConfirm()
      }
      await pending
      expect(fetch).not.toHaveBeenCalled()
    } finally {
      if (scenario !== 'unmounted') stop()
      if (scenario === 'session') setToken(token)
    }
  },
)

test.each(['success', 'already gone', 'disconnected', 'empty', 'wrong ID', 'wrong revision', 'wrong flag', 'not OK', '202', '409', '405'])(
  'delete makes one conditional submission and rereads even on uncertain receipts: %s', async scenario => {
    const writes: unknown[] = []
    const reads: string[] = []
    const conflict = scenario === '409'
    const unchanged = conflict || scenario === '405'
    spyOn(globalThis, 'fetch').mockImplementation(async (url, init) => {
      const path = String(url)
      if (init?.method && init.method !== 'GET') {
        writes.push([path, init.method, init.body])
        if (scenario === 'disconnected') throw new TypeError('network error')
        if (scenario === 'empty') return new Response('')
        if (unchanged) return Response.json({ detail: 'rejected' }, { status: Number(scenario) })
        const response = { ...deleteResult, deleted: scenario !== 'already gone' }
        if (scenario === 'wrong ID') response.id = 'peer'
        if (scenario === 'wrong revision') response.revision = 'f'.repeat(32)
        if (scenario === 'wrong flag') return Response.json({ ...response, deleted: 'true' })
        if (scenario === 'not OK') response.ok = false
        return Response.json(response, { status: scenario === '202' ? 202 : 200 })
      }
      reads.push(path)
      if (path === '/api/accounts') return Response.json(unchanged ? [{ ...deleteRow, name: 'Current' }] : [])
      if (path === '/api/accounts/active') return Response.json(null)
      return Response.json(path === '/rotation' ? rotation : [])
    })
    const { vm, stop } = await mount(Table, { accounts: [deleteRow], activeId: '' })
    try {
      vm.accountsStore.listReady = true
      const pending = vm.handleDeleteAccount(deleteRow)
      const prompt = useConfirm()
      prompt.handleConfirm()
      prompt.handleConfirm()
      await pending
      expect(writes).toEqual([['/api/accounts/delete/checked', 'POST', JSON.stringify({
        id: deleteRow.id, expected_revision: deleteRow.delete_revision,
      })]])
      expect(reads.sort()).toEqual(['/api/accounts', '/api/accounts/active', '/api/accounts/groups/list', '/rotation'])
      expect(vm.accountsStore.accounts.map((a: typeof deleteRow) => a.name)).toEqual(unchanged ? ['Current'] : [])
      expect(vm.toast.toasts.map((t: { type: string }) => t.type)).toEqual([
        scenario === 'success' ? 'success' : scenario === 'already gone' ? 'info' : 'error',
      ])
    } finally { stop() }
  },
)

test.each(['stats', 'accounts'])('dashboard feedback retires the old range while %s is still pending', async waiting => {
  const { calls, hold } = poolFixture()
  const { vm, stop } = await mount(Dashboard)
  try {
    const gate = hold(waiting === 'stats' ? '/api/requests/stats' : '/rotation/summary')
    const before = refreshCurrentPage()
    await Bun.sleep(0)
    expect(vm.systemStore.loading).toBe(waiting === 'stats')
    // A later switch back to the original range must not revive the old feedback.
    for (const range of ['7d', '24h']) {
      vm.systemStore.statsRange = range
      await nextTick()
      await vm.systemStore.fetchStats()
    }
    gate.release()
    expect(await before).toBe(refreshSuperseded)
    expect(calls.filter(path => path === '/api/requests/stats')).toHaveLength(3)
    expect(vm.systemStore.statsError).toBeNull()
    expect(vm.systemStore.initialStatsDelay(30000)).toBeGreaterThan(0)
    expect(await refreshCurrentPage()).toBe(true)
    expect(calls.filter(path => path === '/api/requests/stats')).toHaveLength(4)
  } finally { stop() }
})

test('same-session dashboard failures still report, while a renewed login cannot defer the check', async () => {
  const { fail } = poolFixture()
  const { vm, stop } = await mount(Dashboard)
  try {
    fail.add('/api/requests/stats')
    expect(await refreshCurrentPage()).toBe(false)
    fail.clear()
    fail.add('/rotation/summary')
    expect(await refreshCurrentPage()).toBe(false)
    expect(vm.systemStore.initialStatsDelay(30000)).toBeGreaterThan(0)
    setToken(getToken())
    expect(vm.systemStore.initialStatsDelay(30000)).toBe(0)
  } finally { stop() }
})

test('dashboard success rate follows validated counts, not a supplied percentage or an incomplete refresh', async () => {
  const { data } = poolFixture()
  const { vm, stop } = await mount(Dashboard)
  try {
    expect(vm.successRate.value).toBe('—')
    for (const [requests, success, rate] of [
      [3, 2, '66.7%'], [3, null, '66.7%'], [3, 0, '0.0%'], [0, 0, '—'], [7, 7, '100.0%'],
    ] as const) {
      data['/api/requests/stats'] = { ...emptyStats, totals: { ...emptyStats.totals, requests, success, success_rate: 42 } }
      expect(await refreshCurrentPage()).toBe(success !== null)
      expect(vm.successRate.value).toBe(rate)
    }
    vm.systemStore.resetSessionSnapshots()
    expect(vm.successRate.value).toBe('—')
  } finally { stop() }
})

test('dashboard refresh reports unusable statistics but still publishes the new account health', async () => {
  const { data, hold, calls } = poolFixture()
  const { vm, stop } = await mount(Dashboard)
  try {
    expect(await refreshCurrentPage()).toBe(true)
    const stats = vm.systemStore.stats
    data['/rotation/summary'] = { ...rotation, accounts: { B: { enabled: true, availability: 'ready' } } }
    const gate = hold('/api/requests/stats')
    const refresh = refreshCurrentPage()
    gate.resolve(new Response(null, { status: 204 }))
    expect(await refresh).toBe(false)
    expect(vm.systemStore.rotationHealth.B.availability).toBe('ready')
    expect(vm.systemStore.stats).toBe(stats)
    expect(vm.systemStore.statsError).toBeTruthy()
    expect(vm.systemStore.initialStatsDelay(30000)).toBe(0)
    expect(await refreshCurrentPage()).toBe(true)
    expect(vm.systemStore.statsError).toBeNull()
    expect(calls.filter(path => path === '/api/requests/stats')).toHaveLength(3)
  } finally { stop() }
})

// Exercise the real account table setup, including the recent-calls watcher.
// Advance history and frames separately to model a delayed router or pool.
test.each(['all', 'model', 'request', 'covered', 'missing link', 'ambiguous link', 'pointer', 'script', 'modified',
  'other push', 'blur', 'changed before push', 'unrelated visit', 'removed', 'duplicate ID', 'replacement',
  'cleared', 'session', 'loading', 'user tab', 'closed', 'reopened', 'over budget', 'filtered'])(
  'return from the manual account detail: %s', async mode => {
    const token = getToken()
    const slot = createDetailReturn()
    const layout = { pinia: createPinia(), filters: createDirectoryFilters(), detail: slot }
    const pool = useAccountsStore(layout.pinia)
    pool.listReady = true
    const record = { ...account('A'), edit_instance: 'a'.repeat(32), group: '' }
    pool.accounts = [record]
    const history = { state: { current: '/accounts', position: 1 } }
    const win = Object.assign(new EventTarget(), { history, scrollY: 430, location: { protocol: 'test:' } })
    const href = '/requests?' + (mode === 'model' ? 'model=z&account_id=A' :
      mode === 'request' ? 'request_id=recent' : mode === 'over budget' ? 'model=' + 'x'.repeat(8192) : 'account_id=A')
    const body = {}, panel = {}
    const doc = Object.assign(new EventTarget(), {
      body, activeElement: body,
      getElementById: (id: string) => id === 'account-detail-A' && mode !== 'filtered' ? button : null,
      elementFromPoint: () => hit,
    })
    class Link {
      getAttribute(name: string) { return name === 'href' ? href : undefined }
      getBoundingClientRect() { return { left: 0, top: 0, width: 12, height: 8 } }
      contains(node: unknown) { return this === node }
      focus(opts: FocusOptions) {
        expect(opts.preventScroll).toBe(true)
        doc.activeElement = this
        win.dispatchEvent(new Event('focusin'))
      }
    }
    const button = new Link(), original = new Link(), returned = new Link()
    let hit = original, frame: (() => void) | undefined
    const content = (link: Link) => ({
      parentElement: { scrollTop: link === original ? 622 : 0 },
      querySelectorAll: (selector: string) => {
        expect(selector).toBe('a[href="' + href + '"]')
        if (link === returned && mode === 'missing link') return []
        if (link === returned && mode === 'ambiguous link') return [returned, new Link()]
        return [link]
      },
    })
    const environment = {
      window: win, document: doc, HTMLAnchorElement: Link, CSS: { escape: String },
      requestAnimationFrame(fn: () => void) { frame = fn; return 0 },
      cancelAnimationFrame() { frame = undefined },
    }
    const restore = Object.entries(environment).map(([key, value]) => {
      const prev = Object.getOwnPropertyDescriptor(globalThis, key)
      Object.defineProperty(globalThis, key, { configurable: true, value })
      return () => prev ? Object.defineProperty(globalThis, key, prev) : Reflect.deleteProperty(globalThis, key)
    })
    async function paint() {
      const fn = frame
      frame = undefined
      fn?.()
      await nextTick()
    }
    const read = spyOn(globalThis, 'fetch').mockImplementation(async () => Response.json({ items: [] }))
    let stop: (() => void) | undefined
    try {
      const first = await mount(Table, undefined, '/accounts', layout)
      stop = first.stop
      first.vm.openDetails('A')
      await Bun.sleep(0)
      first.vm.detailContent.value = content(original)
      doc.activeElement = original
      first.vm.activate({ target: original, isTrusted: mode !== 'script', detail: mode === 'pointer' ? 1 : 0,
        button: 0, shiftKey: mode === 'modified' })
      if (mode === 'blur') first.vm.clear()
      if (mode === 'changed before push') pool.accounts = [{ ...record, edit_instance: 'b'.repeat(32) }]
      const path = mode === 'other push' ? '/requests' : href
      slot.commit(2, 1)
      history.state = { current: path, position: 2 }
      await first.router.push(path)
      first.stop()
      stop = undefined
      expect(read).toHaveBeenCalledTimes(1)
      if (mode === 'cleared') first.vm.systemStore.historyGeneration++
      if (mode === 'session') setToken(token)
      if (mode === 'replacement') pool.accounts = [{ ...record, edit_instance: 'b'.repeat(32) }]
      if (mode === 'removed') pool.accounts = []
      if (mode === 'duplicate ID') pool.accounts = [record, record]
      const delayed = mode === 'loading' || mode === 'user tab'
      pool.loading = delayed
      doc.activeElement = body
      hit = mode === 'covered' ? original : returned
      slot.commit(1, mode === 'unrelated visit' ? 0 : 1)
      history.state = { current: '/accounts', position: 1 }
      const second = await mount(Table, undefined, '/accounts', layout)
      stop = second.stop
      const { vm } = second
      expect(vm.detailsId.value).toBe('')
      await paint()
      if (delayed) {
        expect(vm.detailsId.value).toBe('')
        if (mode === 'user tab') win.dispatchEvent(new Event('keydown'))
        pool.loading = false
        await nextTick()
      }
      await Bun.sleep(0)
      const open = ['all', 'model', 'request', 'covered', 'missing link', 'ambiguous link', 'loading', 'closed', 'reopened', 'filtered'].includes(mode)
      expect(vm.detailsId.value).toBe(open ? 'A' : '')
      expect(read).toHaveBeenCalledTimes(open ? 2 : 1)
      expect(doc.activeElement).toBe(open && mode !== 'filtered' ? button : body)
      if (!open) return
      const root = content(returned)
      vm.detailContent.value = root
      doc.activeElement = panel
      vm.opened(panel)
      if (mode === 'closed' || mode === 'reopened') {
        vm.closeDetails()
        await nextTick()
        expect(vm.returning()).toBeUndefined()
        if (mode === 'reopened') {
          vm.openDetails('A')
          await Bun.sleep(0)
          vm.opened(panel)
        }
        await paint()
        expect(root.parentElement.scrollTop).toBe(0)
        expect(doc.activeElement).toBe(panel)
        return
      }
      await paint()
      expect(root.parentElement.scrollTop).toBe(622)
      expect(doc.activeElement).toBe(['covered', 'missing link', 'ambiguous link'].includes(mode) ? panel : returned)
    } finally {
      stop?.()
      restore.forEach(fn => fn())
      if (mode === 'session') setToken(token)
    }
  },
)

// The directory is not the detail dialog. Separate navigation, router scroll,
// the ordinary pool read and rendering the grid (no independent quota read).
test.each(['keyboard', 'pointer', 'script', 'modified', 'blur', 'other push', 'other entry', 'session', 'clear',
  'no instance', 'duplicate ID', 'replaced before push', 'replaced', 'replaced after', 'missing model', 'no detail',
  'search', 'folded', 'list failed', 'rotation failed', 'wheel', 'focusin', 'blur window', 'pointerdown', 'scroll',
  'covered', 'ambiguous', 'oversize', 'manual fold',
  'jump warm', 'jump all', 'jump row', 'jump pointer', 'jump hidden', 'jump replaced', 'jump wheel', 'jump field'])('quota grid return: %s', async mode => {
  const jump = mode.startsWith('jump ')
  const pointer = mode === 'pointer' || mode === 'jump pointer'
  const token = getToken()
  const quota = createQuotaReturn()
  const layout = { pinia: createPinia(), filters: createDirectoryFilters(), quota }
  const pool = useAccountsStore(layout.pinia)
  const model = mode === 'oversize' ? 'x'.repeat(8192) : 'models/a+b'
  const href = '/requests?model=' + model.replace('+', '%2B') + '&account_id=B'
  const record = { ...account('B'), cookie_id: 'b', group: '', edit_instance: mode === 'no instance' ? undefined : 'b'.repeat(32),
    model_requests: { [model]: 2 }, today_models: { [model]: {} } }
  const other = { ...record, id: 'A', cookie_id: 'a' }
  const replaced = { ...record, edit_instance: 'c'.repeat(32) }
  pool.accounts = [other, record]
  pool.listReady = true
  const props = { accounts: pool.accounts, activeId: '' }
  const history = { state: { current: '/accounts', position: 1 } }
  const offsets: number[] = []
  const win = Object.assign(new EventTarget(), {
    history, innerHeight: 620, scrollY: 170, location: { protocol: 'test:' },
    scrollBy({ top }: ScrollToOptions) { offsets.push(top!) },
  })
  const body = {}
  const doc = Object.assign(new EventTarget(), { body, activeElement: body, elementFromPoint: () => hit })
  class Control {
    closest(selector: string) { return this !== field && selector === '[data-quota-control]' ? this : null }
    blur() { doc.activeElement = body }
  }
  const field = new Control()
  class Link extends Control {
    getAttribute(name: string) { if (name === 'href') return href }
    getBoundingClientRect() { return { top: this === original ? 240 : 923, left: 8, width: 22, height: 16 } }
    contains(node: unknown) { return this === node }
    focus(opts: FocusOptions) {
      expect(opts.preventScroll).toBe(true)
      doc.activeElement = this
      win.dispatchEvent(new Event('focusin'))
    }
  }
  const original = new Link(), returned = new Link()
  let hit = original
  let frame: (() => void) | undefined
  const globals = { window: win, document: doc, CSS: { escape: String }, HTMLAnchorElement: Link, HTMLElement: Control,
    requestAnimationFrame(fn: () => void) { frame = fn; return 1 },
    cancelAnimationFrame() { frame = undefined } }
  const reset = Object.entries(globals).map(([key, value]) => {
    const prior = Object.getOwnPropertyDescriptor(globalThis, key)
    Object.defineProperty(globalThis, key, { value, configurable: true })
    return () => prior ? Object.defineProperty(globalThis, key, prior) : Reflect.deleteProperty(globalThis, key)
  })
  let stop: (() => void) | undefined
  const reads = spyOn(globalThis, 'fetch').mockImplementation(async () => Response.json({ items: [] }))
  try {
    const first = await mount(Table, props, '/accounts', layout)
    stop = first.stop
    first.vm.directory.value = { contains: (node: unknown) => node === original }
    if (!pointer) doc.activeElement = original
    first.vm.activateQuota({ target: original, isTrusted: mode !== 'script', button: 0, detail: pointer ? 1 : 0,
      metaKey: mode === 'modified' })
    if (mode === 'blur') first.vm.clearQuota()
    if (mode === 'replaced before push') pool.accounts = [other, replaced]
    const path = mode === 'other push' ? '/requests' : href
    quota.commit(2, 1)
    history.state = { current: path, position: 2 }
    await first.router.push(path)
    first.stop()
    stop = undefined
    if (mode === 'session') setToken(token)
    if (mode === 'clear') first.vm.systemStore.historyGeneration++
    if (mode === 'search') layout.filters.searchKeyword.value = 'A'
    pool.loading = true
    doc.activeElement = body
    const position = jump ? 3 : 1
    quota.commit(position, jump ? 2 : mode === 'other entry' ? 0 : 1)
    history.state = { current: '/accounts', position }
    const second = await mount(Table, props, '/accounts', layout)
    stop = second.stop
    const { vm } = second
    vm.directory.value = {
      querySelectorAll(selector: string) {
        expect(selector).toBe('a[href="' + href + '"]')
        return mode === 'ambiguous' ? [returned, new Link()] : [returned]
      },
    }
    if (jump) {
      const active = mode === 'jump field' ? field : new Control()
      doc.activeElement = active
      if (mode !== 'jump row') vm.toggleAllModels()
      // A same-position replace, then a committed jump to the identical URL.
      await second.router.replace({ path: '/accounts', force: true })
      expect(doc.activeElement).toBe(active)
      expect(vm.forceExpandAllModels.value).toBe(mode !== 'jump row')
      if (mode === 'jump hidden') layout.filters.searchKeyword.value = 'A'
      if (mode === 'jump warm') pool.loading = false
      quota.commit(1, 1)
      history.state.position = 1
      await second.router.push({ path: '/accounts', force: true })
      expect(vm.forceExpandAllModels.value).toBe(false)
      expect(doc.activeElement).toBe(mode === 'jump field' ? field : body)
      // Only the validated warm grid can stay mounted before the first frame.
      expect(vm.quotaOrigin.value?.id).toBe(mode === 'jump warm' ? 'B' : undefined)
    }
    hit = mode === 'covered' ? original : returned
    if (mode === 'folded') vm.collapsedCookieIds.value.add('b')
    frame?.()
    await nextTick()
    expect(vm.quotaOrigin.value?.id).toBe(mode === 'jump warm' ? 'B' : undefined)
    if (mode === 'replaced' || mode === 'jump replaced') pool.accounts = [other, replaced]
    if (mode === 'duplicate ID') pool.accounts = [other, record, record]
    if (mode === 'no detail') pool.accounts = [other, { ...record, today_models: {} }]
    if (mode === 'missing model') pool.accounts = [other, { ...record, model_requests: {} }]
    if (mode === 'list failed') pool.listReady = false
    if (mode === 'rotation failed') vm.systemStore.rotationError = 'failed'
    if (mode === 'scroll') win.scrollY++
    if (mode === 'jump wheel') win.dispatchEvent(new Event('wheel'))
    win.dispatchEvent(new Event(mode === 'blur window' ? 'blur' : mode))
    pool.loading = false
    await nextTick()
    await nextTick()
    const open = ['keyboard', 'pointer', 'covered', 'replaced after', 'manual fold', 'jump warm', 'jump all', 'jump row', 'jump pointer'].includes(mode)
    expect(offsets).toEqual(open ? [683] : [])
    expect(vm.quotaOrigin.value?.id).toBe(open ? 'B' : undefined)
    expect(doc.activeElement).toBe(open && !pointer && mode !== 'covered' ? returned : mode === 'jump field' ? field : body)
    expect(vm.forceExpandAllModels.value).toBe(false)
    expect(vm.detailsId.value).toBe('')
    expect(reads).not.toHaveBeenCalled()
    if (mode === 'jump warm') {
      await second.router.replace({ path: '/accounts', force: true })
      expect(vm.quotaOrigin.value?.id).toBe('B')
      expect(doc.activeElement).toBe(returned)
      expect(offsets).toEqual([683])
    }
    if (mode === 'replaced after' || mode === 'manual fold') {
      if (mode === 'manual fold') vm.toggleQuota('B')
      else pool.accounts = [other, replaced]
      await nextTick()
      expect(vm.quotaOrigin.value).toBeUndefined()
    }
  } finally {
    stop?.()
    reset.forEach(fn => fn())
    if (mode === 'session') setToken(token)
  }
})

test.each(['position', 'instance', 'timestamp', 'ordinary refresh'])('manual quota expansion: %s', async mode => {
  const record = { ...account('A'), edit_instance: 'a'.repeat(32) }
  const props = reactive({ account: record, active: false, forceExpanded: false, quotaVisit: 1 })
  const { vm, stop } = await mount(Row, props)
  try {
    vm.modelsExpanded.value = true
    props.account = { ...record, name: 'renamed' }
    if (mode === 'position') props.quotaVisit++
    if (mode === 'instance') props.account.edit_instance = 'b'.repeat(32)
    if (mode === 'timestamp') props.account.created_at = 'new'
    await nextTick()
    expect(vm.modelsExpanded.value).toBe(mode === 'ordinary refresh')
    props.forceExpanded = true
    await nextTick()
    expect(vm.modelsExpanded.value).toBe(true)
  } finally { stop() }
})

test.each(['cold', 'warm', 'list', 'active', 'empty', 'disabled'])(
  'schedule evidence is independent of activation and directory availability: %s', async mode => {
    const { data, fail, calls, pool, hold } = poolFixture()
    const store = useAccountsStore(createPinia())
    const enabled = mode !== 'disabled'
    data[pool[0]] = mode === 'empty' ? [] : [{ ...account('B'), enabled }]
    function noActive() {
      if (!enabled || mode === 'empty') hold(pool[1]).resolve(Response.json({ detail: '没有活跃账号' }, { status: 404 }))
    }
    noActive()
    data[pool[2]] = { ...rotation, accounts: { B: { enabled, model_requests: { kept: 2 } } } }
    if (mode === 'warm' || mode === 'list') {
      expect(await store.fetchAll()).toBe(true)
      expect(store.poolHealth.ready).toBe(1)
    }
    calls.length = 0
    const prior = store.accountRows[0]
    fail.add(mode === 'list' ? pool[0] : mode === 'active' ? pool[1] : pool[2])
    expect(await store.fetchAll('join')).toBe(false)
    expect(calls).toEqual([...pool])
    expect(store.listReady).toBe(mode !== 'list')
    expect(store.poolHealth.ready).toBe(mode === 'active' ? 1 : enabled && mode !== 'empty' ? null : 0)
    expect(store.sidebarReady).toBe(mode === 'active' ? 1 : null)
    if (prior) expect(store.accountRows[0]).toBe(prior)
    expect(store.initialPoolDelay('full', 8000)).toBe(0)
    fail.clear()
    const gate = hold(pool[2])
    noActive()
    const retry = store.fetchAll('join')
    await Bun.sleep(0)
    if (mode === 'warm') expect(store.poolHealth.ready).toBeNull()
    gate.release()
    expect(await retry).toBe(true)
    expect(store.poolHealth.ready).toBe(enabled && mode !== 'empty' ? 1 : 0)
    expect(store.sidebarReady).toBe(store.poolHealth.ready)
    expect(calls).toEqual([...pool, ...pool])
  },
)

test('an unconfirmed schedule keeps the chosen filter and its rows while clearly relabelling the count', async () => {
  const { fail, pool } = poolFixture()
  const pinia = createPinia(), store = useAccountsStore(pinia)
  const filters = createDirectoryFilters()
  const { vm, stop } = await mount(Table, {
    get accounts() { return store.accountRows }, activeId: '',
  }, '/accounts', { pinia, filters })
  try {
    expect(await store.fetchAll()).toBe(true)
    vm.setStatusFilter('ready')
    const row = vm.filteredAccounts.value[0]
    const chosen = () => vm.statusOptions.value.find((o: { value: string }) => o.value === filters.statusFilter.value)
    expect(chosen()).toMatchObject({ label: '调度就绪', count: 1 })
    fail.add(pool[2])
    expect(await store.fetchAll()).toBe(false)
    expect(chosen()).toMatchObject({ label: '调度未知', count: 1 })
    expect(vm.filteredAccounts.value[0]).toBe(row)
    fail.clear()
    expect(await store.fetchAll()).toBe(true)
    expect(chosen()).toMatchObject({ label: '调度就绪', count: 1 })
    expect(vm.filteredAccounts.value[0]).toBe(row)
  } finally { stop() }
})
