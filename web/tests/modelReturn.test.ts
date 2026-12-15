import { afterEach, expect, test } from 'bun:test'
import { createPinia } from 'pinia'
import { h, nextTick, reactive, shallowReactive } from 'vue'
import {
  createMemoryHistory, createRouter, routeLocationKey, RouterLink, routerKey, type RouteLocationNormalizedLoaded,
} from 'vue-router'
import { getToken, setToken } from '../src/api/client.ts'
import { createModelReturn, modelReturnKey } from '../src/composables/modelReturn.ts'
import { useSystemStore } from '../src/stores/system.ts'
import { Node, renderer } from './dashboardRenderer.ts'

const { default: Table } = await import('../src/components/dashboard/ModelStatsTable.vue')
const first = { search: 'alpha', sort: 'errors', expanded: 'alpha' }
const second = { search: 'beta', sort: 'latency', expanded: 'beta' }
const empty = { search: '', sort: 'requests', expanded: '' }
let dispose: () => void
afterEach(() => dispose())

// Render the real table with router links. Drive the committed route change
// independently of the click so a failed, replaced or unrelated push can be tested.
async function visit() {
  const pinia = createPinia()
  const system = useSystemStore(pinia)
  const router = createRouter({ history: createMemoryHistory(), routes: [{ path: '/requests', component: {} }] })
  const route = shallowReactive({ name: 'dashboard', fullPath: '/', query: {}, matched: [], params: {} })
  const slot = createModelReturn()
  const history = { state: { current: '/', position: 1 } }
  const win = Object.assign(new EventTarget(), { history, scrollY: 0 })
  const body = {}
  let hit: Node | undefined
  const doc = { body, activeElement: body, elementFromPoint: () => hit }
  let frame: (() => void) | undefined
  const globals = {
    window: win, document: doc, Document: Object, HTMLAnchorElement: Node, CSS: { escape: String },
    requestAnimationFrame(fn: () => void) { frame = fn; return 0 },
    cancelAnimationFrame() { frame = undefined },
  }
  const restore = Object.entries(globals).map(([key, value]) => {
    const old = Object.getOwnPropertyDescriptor(globalThis, key)
    Object.defineProperty(globalThis, key, { value, configurable: true })
    return () => old ? Object.defineProperty(globalThis, key, old) : Reflect.deleteProperty(globalThis, key)
  })
  let unmount: (() => void) | undefined
  dispose = () => { unmount?.(); restore.forEach(fn => fn()) }
  const item = { requests: 5, success: 3, prompt_tokens: 0, completion_tokens: 0, total_tokens: 0 }
  const accounts = ['one', 'two'].map(account_id => ({ ...item, account_id, name: 'same' }))
  const props = reactive({ stats: { alpha: { ...item, accounts }, beta: { ...item, accounts } }, since: 1, until: 2 })
  const focused: number[] = []
  let table: Node
  const links = () => table.find('a')
  function wire() {
    // Only the two data attributes are relevant to identity, never the URL or count.
    const candidates = links().map((el, index) => {
      let row = el.parent
      while (row && !row.props['data-model']) row = row.parent
      const model = row?.props['data-model']
      const modelLink = el.props['data-model-link']
      Object.assign(el, {
        dataset: { modelLink }, closest: () => ({ dataset: { model } }),
        getAttribute: (key: string) => el.props[key],
        contains: (node: Node) => el === node,
        getBoundingClientRect: () => ({ left: 4, top: 11, width: 35, height: 20 }),
        focus(options: FocusOptions) {
          expect(options).toEqual({ preventScroll: true })
          doc.activeElement = el
          focused.push(index)
          win.dispatchEvent(new Event('focusin'))
        },
        blur() { doc.activeElement = body; (table.props.onBlurCapture as () => void)?.() },
      })
      return { el, selector: `tr[data-model="${model}"] a[data-model-link="${modelLink}"]` }
    })
    Object.assign(table, {
      contains: (node: Node) => links().includes(node),
      querySelectorAll: (query: string) => candidates.filter(x => x.selector === query).map(x => x.el),
    })
  }
  function mount() {
    const parent = new Node('root')
    const app = renderer.createApp({ render: () => h(Table, props) }).use(pinia)
    app.provide(modelReturnKey, slot)
    app.provide(routerKey, router)
    app.provide(routeLocationKey, route as unknown as RouteLocationNormalizedLoaded)
    app.component('RouterLink', RouterLink)
    app.mount(parent)
    unmount = () => app.unmount()
    table = parent.find('table')[0]
    Object.assign(parent.find('input')[0], { getRootNode: () => doc })
  }
  Object.assign(system.modelTable, first)
  mount()
  await nextTick()
  wire()
  return {
    win, doc, props, focused, system, links,
    open(index: number, extra = {}) {
      wire()
      hit = links()[index]
      doc.activeElement = hit
      const activate = table.props.onClickCapture as ((event: object) => void) | undefined
      activate?.({ isTrusted: true, button: 0, detail: 0, target: hit, currentTarget: table, ...extra })
      return String(hit.props.href)
    },
    async go(position: number, path = '/', push = false) {
      slot.commit(position, push ? history.state.position : position)
      history.state = { current: path, position }
      route.name = path === '/' ? 'dashboard' : 'requests'
      route.fullPath = path
      route.query = {}
      if (route.name !== 'dashboard') {
        unmount?.()
        unmount = undefined
        doc.activeElement = body
      } else if (!unmount) mount()
      await nextTick()
      if (unmount) wire()
    },
    async paint(index: number) {
      hit = links()[index]
      win.scrollY = 700
      const run = frame
      frame = undefined
      run?.()
      await nextTick()
    },
  }
}

test.each([0, 1, 2, 3, 4])('return to original model link %i despite updated bounds and counts', async index => {
  const ui = await visit()
  expect(ui.links()[0].props.href).toBe(ui.links()[2].props.href)
  await ui.go(2, ui.open(index), true)
  ui.props.until++
  ui.props.stats.alpha.requests++
  ui.props.stats.alpha.accounts.reverse()
  await ui.go(1)
  expect(ui.focused).toEqual([])
  const target = index < 3 ? index : 7 - index
  await ui.paint(target)
  expect(ui.focused).toEqual([target])
  expect(String(ui.links()[target].props.href)).toContain('until=3')
})

test('same URL jump restores controls before rendering, with independent keyboard origins in both directions', async () => {
  const ui = await visit()
  await ui.go(2, ui.open(0), true)
  await ui.go(3, '/', true)
  expect(ui.system.modelTable).toEqual(first)
  Object.assign(ui.system.modelTable, second)
  await nextTick()
  await ui.go(4, ui.open(2), true)
  await ui.go(3); await ui.paint(2)
  await ui.go(1); await ui.paint(0)
  expect(ui.system.modelTable).toEqual(first)
  await ui.go(3); await ui.paint(2)
  expect(ui.system.modelTable).toEqual(second)
  expect(ui.focused).toEqual([2, 0, 2])
})

test.each(['clear', 'session', 'oversized', 'evicted', 'replaced', 'no link'])('controls after %s', async mode => {
  const ui = await visit()
  if (mode === 'oversized') ui.system.modelTable.search = 'x'.repeat(8193)
  await ui.go(2, '/requests', true)
  const token = getToken()
  try {
    if (mode === 'clear') ui.system.historyGeneration++
    if (mode === 'session') setToken(token)
    if (mode === 'evicted') {
      for (let i = 3; i <= 9; i += 2) {
        await ui.go(i, '/', true)
        await ui.go(i + 1, '/requests', true)
      }
    }
    Object.assign(ui.system.modelTable, second)
    await ui.go(1, '/', mode === 'replaced')
    const expected = mode === 'no link' ? first : ['session', 'replaced'].includes(mode) ? second : empty
    expect(ui.system.modelTable).toEqual(expected)
    expect(ui.focused).toEqual([])
  } finally { if (mode === 'session') setToken(token) }
})

test.each(['script', 'modifier', 'pointer', 'unfocused', 'traversal', 'wrong path', 'wrong position', 'missing',
  'covered', 'pending', 'failed', 'focusin', 'wheel', 'keydown', 'quick forward', 'abandoned', 'cleared'])(
  'delayed model return: %s', async mode => {
    const ui = await visit()
    const path = ui.open(3, { isTrusted: mode !== 'script', detail: mode === 'pointer' ? 1 : 0, ctrlKey: mode === 'modifier' })
    if (mode === 'unfocused') ui.doc.activeElement = ui.doc.body
    await ui.go(mode === 'wrong position' ? 4 : 2, mode === 'wrong path' ? '/requests' : path, mode !== 'traversal')
    if (mode === 'missing') ui.props.stats.alpha.accounts.shift()
    ui.system.loading = true
    await ui.go(1)
    await ui.paint(mode === 'covered' ? 2 : 3)
    expect(ui.focused).toEqual([])
    ui.win.dispatchEvent(new Event(mode === 'abandoned' ? 'click' : mode))
    if (mode === 'failed') ui.system.statsError = 'failed'
    if (mode === 'cleared') ui.system.historyGeneration++
    if (mode === 'quick forward' || mode === 'abandoned') {
      await ui.go(2, path); await ui.go(1); await ui.paint(3)
    }
    ui.system.loading = false
    await nextTick()
    ui.system.statsError = null
    await nextTick()
    expect(ui.focused).toEqual(mode === 'pending' || mode === 'quick forward' ? [3] : [])
  },
)
