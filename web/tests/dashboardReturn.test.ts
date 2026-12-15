import { afterEach, expect, mock, spyOn, test } from 'bun:test'
import { createPinia } from 'pinia'
import { h, nextTick, shallowReactive } from 'vue'
import { routeLocationKey, type RouteLocationNormalizedLoaded } from 'vue-router'
import { accountsApi, type ActiveAccount } from '../src/api/accounts.ts'
import { getToken, setToken } from '../src/api/client.ts'
import { systemApi } from '../src/api/system.ts'
import { dashboardReturnKey, type DashboardOpener } from '../src/composables/dashboardReturn.ts'
import { createHistoryReturns } from '../src/composables/historyEntry.ts'
import { useAccountsStore } from '../src/stores/accounts.ts'
import { Node, renderer } from './dashboardRenderer.ts'

const { default: Health } = await import('../src/components/dashboard/AccountHealth.vue')
let dispose: () => void
afterEach(() => { dispose(); mock.restore() })

// Use the real health card, pool read and history buffer. Deliver the frame
// separately: Vue Router owns this page's scroll, including same-URL jumps.
async function visit() {
  const history = { state: { current: '/', position: 1 } }
  const win = Object.assign(new EventTarget(), { history, scrollY: 0 })
  const body = {}
  const doc = { activeElement: body, body, hidden: false, elementFromPoint: () => hit }
  let hit: Node | undefined
  let scheduled: (() => void) | undefined
  const globals = {
    window: win, document: doc,
    requestAnimationFrame(fn: () => void) { scheduled = fn; return 0 },
    cancelAnimationFrame() { scheduled = undefined },
  }
  const reset = Object.entries(globals).map(([key, value]) => {
    const old = Object.getOwnPropertyDescriptor(globalThis, key)
    Object.defineProperty(globalThis, key, { value, configurable: true })
    return () => old ? Object.defineProperty(globalThis, key, old) : Reflect.deleteProperty(globalThis, key)
  })
  let unmount: (() => void) | undefined
  dispose = () => { unmount?.(); reset.forEach(restore => restore()) }

  const pinia = createPinia()
  const pool = useAccountsStore(pinia)
  const active = spyOn(accountsApi, 'getActive').mockResolvedValue(null)
  const list = spyOn(accountsApi, 'list').mockResolvedValue([])
  spyOn(systemApi, 'getRotationSummary').mockResolvedValue({ enabled: true, mode: '', accounts: {} })
  await pool.fetchDashboard()
  active.mockClear()
  const route = shallowReactive({ name: 'dashboard', fullPath: '/', query: {} })
  const slot = createHistoryReturns<DashboardOpener>(x => x.length)
  const focused: [number, number][] = []
  let links: Node[] = []
  let parent: Node
  async function mount() {
    parent = new Node('root')
    const app = renderer.createApp(Health).use(pinia)
    app.provide(dashboardReturnKey, slot)
    app.provide(routeLocationKey, route as RouteLocationNormalizedLoaded)
    app.component('RouterLink', { render() { return h('a', this.$slots.default?.()) } })
    app.mount(parent)
    unmount = () => app.unmount()
    await nextTick()
    links = parent.find('a')
    links.forEach((el, i) => Object.assign(el, {
      getBoundingClientRect: () => ({ left: 4, top: 50, width: 70, height: 20 }),
      contains: (node: Node) => node === el,
      focus(options: FocusOptions) {
        expect(options).toEqual({ preventScroll: true })
        focused.push([i, win.scrollY])
        doc.activeElement = el
        win.dispatchEvent(new Event('focusin'))
      },
      blur() { doc.activeElement = body; (el.props.onBlur as () => void)?.() },
    }))
  }
  await mount()
  expect(links.map(el => el.props.to)).toEqual(['/accounts', '/accounts'])
  return {
    win, doc, focused, pool, active, list, card: () => parent,
    open(i: number, extra = {}) {
      hit = links[i]
      doc.activeElement = hit
      const capture = hit.props.onClickCapture as ((event: object) => void) | undefined
      capture?.({ isTrusted: true, button: 0, detail: 0, currentTarget: hit, ...extra })
    },
    async go(position: number, path = '/', push = false) {
      slot.commit(position, push ? history.state.position : position)
      history.state = { current: path, position }
      route.fullPath = path
      route.name = path === '/accounts' ? 'accounts' : 'dashboard'
      route.query = {}
      if (route.name === 'accounts') {
        unmount?.()
        unmount = undefined
        doc.activeElement = body
      } else if (!unmount) await mount()
      await nextTick()
    },
    async frame(i: number, y = 478) {
      hit = links[i]
      win.scrollY = y
      win.dispatchEvent(new Event('scroll'))
      const fn = scheduled
      scheduled = undefined
      fn?.()
      await nextTick()
    },
  }
}

test.each([0, 1])('only the activated account link %i regains focus at the router offset without a new read', async i => {
  const ui = await visit()
  ui.open(i)
  await ui.go(2, '/accounts', true)
  await ui.go(1)
  expect(ui.focused).toEqual([])
  await ui.frame(i)
  expect(ui.focused).toEqual([[i, 478]])
  expect(ui.active).not.toHaveBeenCalled()
  await ui.pool.fetchDashboard()
  expect(ui.focused).toHaveLength(1)
})

test.each(['pointer', 'modifier', 'script', 'unfocused', 'traversal', 'wrong path', 'wrong position', 'replaced'])(
  'ignore unrelated navigation: %s', async mode => {
    const ui = await visit()
    ui.open(0, { detail: mode === 'pointer' ? 1 : 0, metaKey: mode === 'modifier', isTrusted: mode !== 'script' })
    if (mode === 'unfocused') ui.doc.activeElement = ui.doc.body
    await ui.go(mode === 'wrong position' ? 3 : 2, '/accounts', mode !== 'traversal')
    if (mode === 'replaced') await ui.go(1, '/', true)
    await ui.go(1, mode === 'wrong path' ? '/?other' : '/')
    await ui.frame(0)
    expect(ui.focused).toEqual([])
  },
)

test.each(['loaded', 'active', 'failed', 'before frame', 'focusin', 'blur', 'touchstart', 'wheel', 'keydown',
  'scroll', 'offset', 'covered', 'hidden', 'session', 'quick forward', 'abandoned'])(
  'while the conditional link awaits the active account: %s', async mode => {
    const ui = await visit()
    ui.open(1)
    await ui.go(2, '/accounts', true)
    const read = Promise.withResolvers<ActiveAccount | null>()
    ui.active.mockReturnValueOnce(read.promise)
    const ready = ui.pool.fetchDashboard()
    await ui.go(1)
    if (mode === 'before frame') ui.win.dispatchEvent(new Event('pointerdown'))
    await ui.frame(mode === 'covered' ? 0 : 1)
    expect(ui.focused).toEqual([])
    const token = getToken()
    try {
      if (mode === 'session') setToken(token)
      if (mode === 'hidden') ui.doc.hidden = true
      if (mode === 'offset' || mode === 'scroll') ui.win.scrollY++
      if (mode === 'abandoned') ui.win.dispatchEvent(new Event('click'))
      if (mode === 'quick forward' || mode === 'abandoned') {
        await ui.go(2, '/accounts')
        await ui.go(1)
        await ui.frame(1)
      }
      ui.win.dispatchEvent(new Event(mode))
      if (mode === 'scroll') ui.win.scrollY--
      if (mode === 'failed') read.reject(new Error('unavailable'))
      else read.resolve(mode === 'active' ? { id: 'new' } as ActiveAccount : null)
      await ready
      await nextTick()
      await ui.pool.fetchDashboard()
      expect(ui.focused).toEqual(['loaded', 'quick forward'].includes(mode) ? [[1, 478]] : [])
    } finally { if (mode === 'session') setToken(token) }
  },
)

test('direct traversal between visits with different openers and a shared component', async () => {
  const ui = await visit()
  ui.open(0)
  await ui.go(2, '/accounts', true)
  await ui.go(3, '/', true)
  ui.open(1)
  await ui.go(4, '/accounts', true)
  await ui.go(3); await ui.frame(1, 560)
  await ui.go(1); await ui.frame(0, 12)
  await ui.go(3); await ui.frame(1, 560)
  expect(ui.focused).toEqual([[1, 560], [0, 12], [1, 560]])
})

test.each(['missing', 'failed', 'stale', 'empty', 'active'])(
  'active display: only an explicit empty selection offers the dashboard enable link (%s)', async mode => {
    const ui = await visit()
    const row = { id: 'same', name: 'First', edit_instance: 'a'.repeat(32), created_at: 'initial' } as ActiveAccount
    ui.list.mockResolvedValue([row])
    ui.active.mockResolvedValue(row)
    expect(await ui.pool.fetchDashboard()).toBe(true)
    expect(ui.card().label).toContain('First')
    const listed = { ...row, name: 'Latest' }
    if (mode === 'missing' || mode === 'failed') listed.edit_instance = 'b'.repeat(32)
    ui.list.mockResolvedValue([listed])
    if (mode === 'failed' || mode === 'stale') ui.active.mockRejectedValueOnce(new Error('unavailable'))
    if (mode === 'empty') ui.active.mockResolvedValueOnce(null)
    if (mode === 'active') ui.active.mockResolvedValueOnce(listed)
    await ui.pool.fetchDashboard()
    await nextTick()
    const card = ui.card()
    expect(card.label).not.toContain('First')
    expect(card.find('a')).toHaveLength(mode === 'empty' ? 2 : 1)
    expect(card.label).toContain(mode === 'empty' ? '无激活账号' :
      mode === 'active' || mode === 'stale' ? 'Latest' : '暂时无法确认激活账号')
    expect(card.label.includes('上次激活')).toBe(mode === 'stale')
    expect(card.label.includes('无激活账号')).toBe(mode === 'empty')
  },
)

test('active display: a failed read cannot extend an earlier empty selection or hint during login', async () => {
  const ui = await visit()
  ui.active.mockRejectedValueOnce(new Error('unavailable'))
  expect(await ui.pool.fetchDashboard()).toBe(false)
  expect(ui.card().label).toContain('暂时无法确认激活账号')
  expect(ui.card().find('a')).toHaveLength(1)
  setToken(getToken())
  ui.pool.syncReadSession()
  await nextTick()
  expect(ui.card().label).toContain('正在核对激活账号')
  expect(ui.card().find('a')).toHaveLength(1)
  expect(await ui.pool.fetchDashboard()).toBe(true)
  expect(ui.card().label).toContain('无激活账号')
  expect(ui.card().find('a')).toHaveLength(2)
})

test.each([false, true])('dashboard distinguishes a retained list from an unread one (empty: %s)', async empty => {
  const ui = await visit()
  const rows = empty ? [] : [{ id: 'B', enabled: false } as ActiveAccount]
  ui.list.mockResolvedValue(rows)
  await ui.pool.fetchDashboard()
  const card = ui.card()
  const loading = Promise.withResolvers<ActiveAccount[]>()
  ui.list.mockReturnValueOnce(loading.promise)
  const refresh = ui.pool.fetchDashboard()
  await nextTick()
  expect(card.label).toContain(empty ? '账号池暂无数据' : '0 / 1')
  expect(card.label).not.toContain('正在加载账号')
  loading.reject(new Error('unavailable'))
  expect(await refresh).toBe(false)
  expect(card.label).toContain(empty ? '上次读取时没有账号' : '显示上次读取的账号')
  expect(card.label).not.toMatch(/账号池暂无数据|导入或启用/)
  if (!empty) expect(card.label).toContain('0 / 1')
  setToken(getToken())
  ui.pool.syncReadSession()
  await nextTick()
  expect(card.label).toContain('正在加载账号')
  ui.list.mockRejectedValueOnce(new Error('unavailable'))
  expect(await ui.pool.fetchDashboard()).toBe(false)
  expect(card.label).toContain('账号列表加载失败')
  expect(card.label).not.toMatch(/上次读取|账号池暂无数据|0 \/ 1|导入或启用/)
  expect(card.label).toContain('无激活账号')
  expect(await ui.pool.fetchDashboard()).toBe(true)
  expect(card.label).toContain(empty ? '账号池暂无数据' : '0 / 1')
  expect(card.label).not.toContain('加载失败')
})

test('dashboard labels the scheduler count, not a check of local credentials', async () => {
  const ui = await visit()
  ui.list.mockResolvedValue([{ id: 'one', enabled: true }, { id: 'two', enabled: true }] as ActiveAccount[])
  spyOn(systemApi, 'getRotationSummary').mockResolvedValue({
    enabled: true, mode: '', accounts: { two: { availability: 'partial' } },
  })
  await ui.pool.fetchDashboard()
  await nextTick()
  expect(ui.card().label).toContain('1 / 2')
  expect(ui.card().label).toContain('不检查本地凭据')
  expect(ui.card().find('dt').map(node => node.label.trim())).toEqual(['调度就绪', '模型冷却', '待验证', '停用或失效'])
  expect(ui.card().find('dd').map(node => node.label)).toEqual(['1', '1', '0', '0'])
})

test.each([false, true])('failed rotation summary cannot certify a ready account (warm: %s)', async warm => {
  const ui = await visit()
  ui.list.mockResolvedValue([{ id: 'A', enabled: true }, { id: 'B', enabled: false }] as ActiveAccount[])
  const summary = spyOn(systemApi, 'getRotationSummary').mockResolvedValue({
    enabled: true, mode: '', accounts: { A: { availability: 'ready' } },
  })
  if (warm) expect(await ui.pool.fetchDashboard()).toBe(true)
  summary.mockRejectedValueOnce(new Error('unavailable'))
  expect(await ui.pool.fetchDashboard()).toBe(false)
  const card = ui.card()
  expect(card.label).toContain('— / 2')
  expect(card.find('dd').map(node => node.label)).toEqual(['—', '0', '0', '1'])
  expect(card.label).toContain('状态刷新失败')
  expect(ui.pool.sidebarReady).toBeNull()
  expect(await ui.pool.fetchDashboard()).toBe(true)
  expect(card.label).toContain('1 / 2')
  expect(card.find('dd')[0].label).toBe('1')
  expect(ui.pool.sidebarReady).toBe(1)
})
