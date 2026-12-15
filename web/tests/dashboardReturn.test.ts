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
  spyOn(accountsApi, 'list').mockResolvedValue([])
  spyOn(systemApi, 'getRotationSummary').mockResolvedValue({ enabled: true, mode: '', accounts: {} })
  await pool.fetchDashboard()
  active.mockClear()
  const route = shallowReactive({ name: 'dashboard', fullPath: '/', query: {} })
  const slot = createHistoryReturns<DashboardOpener>(x => x.length)
  const focused: [number, number][] = []
  let links: Node[] = []
  async function mount() {
    const parent = new Node('root')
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
    win, doc, focused, pool, active,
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
