import { afterEach, expect, mock, spyOn, test } from 'bun:test'
import { plugin } from 'bun'
import { createPinia } from 'pinia'
import { createRenderer, defineComponent, nextTick, reactive } from 'vue'
import { compileScript, parse } from 'vue/compiler-sfc'
import { createMemoryHistory, createRouter } from 'vue-router'

plugin({ name: 'account-refresh-tests', setup(build) {
  build.onLoad({ filter: /.*/, namespace: 'account-refresh' }, async ({ path }) => {
    const filename = `${import.meta.dir}/../src/${path}.vue`
    const { descriptor } = parse(await Bun.file(filename).text(), { filename })
    return { contents: compileScript(descriptor, { id: 'account-refresh' }).content, loader: 'ts' }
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
  build.onLoad({ filter: /.*/, namespace: 'account-refresh-child' }, () => ({ contents: 'export default {}', loader: 'js' }))
} })

const { default: Dashboard } = await import('account-refresh:views/DashboardView')
const { default: Accounts } = await import('account-refresh:views/AccountsView')
const { default: Table } = await import('account-refresh:components/accounts/AccountTable')
const renderer = createRenderer<object, object>({
  createElement: () => ({}), createText: () => ({}), createComment: () => ({}),
  insert() {}, remove() {}, setText() {}, setElementText() {}, patchProp() {},
  parentNode: () => null, nextSibling: () => null,
})
const account = (id: string) => ({ id, name: id, email: null, created_at: '', auth_user: '0', enabled: true })
const rotation = { enabled: true, mode: '', accounts: {} }

async function mount(view: typeof Table, props = { accounts: [account('A'), account('B')], activeId: 'A' }) {
  let vm!: ReturnType<typeof view.setup>
  const router = createRouter({ history: createMemoryHistory(), routes: [{ path: '/accounts', component: {} }] })
  await router.push('/accounts')
  const app = renderer.createApp(defineComponent({
    setup() {
      vm = view.setup(reactive(props), { expose() {}, emit() {} })
      return () => null
    },
  })).use(createPinia()).use(router)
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
      respond: id => resolve(Response.json({ items: [{ id }], total: 1, page: 1, page_size: 5 })),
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
    expect(vm.recentRequests.value).toEqual([])
    expect(calls.map(call => call.signal?.aborted)).toEqual([true, true, false])
    calls[2]!.respond('current-A')
    await Bun.sleep(0)
    expect(vm.recentRequests.value).toEqual([{ id: 'current-A' }])
    vm.detailsId.value = 'B'
    await nextTick()
  } finally { stop() }
  expect(calls[3]!.signal?.aborted).toBe(true)
  calls[3]!.respond('after-unmount')
  await Bun.sleep(0)
  expect(vm.recentRequests.value).toEqual([])
})
