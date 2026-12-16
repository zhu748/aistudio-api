import { afterEach, expect, test } from 'bun:test'
import { createPinia } from 'pinia'
import { h, nextTick, reactive, shallowReactive } from 'vue'
import {
  createMemoryHistory, createRouter, routeLocationKey, RouterLink, routerKey, type RouteLocationNormalizedLoaded,
} from 'vue-router'
import { getToken, setToken } from '../src/api/client.ts'
import { pushModal, removeModal } from '../src/composables/modalScroll.ts'
import { createStatsReturn, statsReturnKey, statsScroll } from '../src/composables/statsReturn.ts'
import { useSystemStore } from '../src/stores/system.ts'
import { Node, renderer } from './dashboardRenderer.ts'

const { default: Table } = await import('../src/components/dashboard/StatsTables.vue')
const first = { search: 'alpha', sort: 'errors', expanded: 'alpha' }
const second = { search: 'beta', sort: 'latency', expanded: 'beta' }
const empty = { search: '', sort: 'requests', expanded: '' }
let dispose: () => void
afterEach(() => dispose())

// Render the real tables with router links. Drive the committed route change
// independently of the click so a failed, replaced or unrelated push can be tested.
async function visit() {
  const pinia = createPinia()
  const system = useSystemStore(pinia)
  const router = createRouter({ history: createMemoryHistory(), routes: [{ path: '/requests', component: {} }] })
  const route = shallowReactive({ name: 'dashboard', fullPath: '/', query: {}, matched: [], params: {} })
  const slot = createStatsReturn()
  const history = { state: { current: '/', position: 1 } }
  const moves: number[] = []
  const layout = { top: 160, table: 510, header: 77, width: 35, rows: 0, models: 0, height: 80 }
  const win = Object.assign(new EventTarget(), {
    history, scrollY: 0, innerHeight: 800, innerWidth: 390,
    scrollBy({ top }: { top: number }) {
      moves.push(top)
      win.scrollY += top
      layout.top -= top
    },
  })
  const body = { style: { overflow: '' } }
  let hit: Node | undefined
  const doc = {
    body, activeElement: body, hidden: false, hasFocus: () => true,
    elementFromPoint: (_x: number, y: number) => y < layout.header || y >= win.innerHeight ? undefined : hit,
    querySelector: () => ({ getBoundingClientRect: () => ({ bottom: layout.header }) }),
  }
  let frame: (() => void) | undefined
  const globals = {
    window: win, document: doc, Document: Object, CSS: { escape: String },
    HTMLAnchorElement: { [Symbol.hasInstance]: (el: Node) => el?.tag === 'a' },
    HTMLButtonElement: { [Symbol.hasInstance]: (el: Node) => el?.tag === 'button' },
    getComputedStyle: () => ({ visibility: 'visible' }),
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
  const props = reactive({ stats: {
    models: { alpha: { ...item, accounts }, beta: { ...item, accounts } },
    accounts: {
      one: { ...item, name: 'same' }, two: { ...item, name: 'same' }, 未调度: { ...item, name: '未调度' },
    },
    keys: { one: { ...item }, two: { ...item }, 匿名: { ...item } },
    since: 1, until: 2,
  } })
  const focused: number[] = []
  let tables: Node
  const links = () => tables.find('a')
  const buttons = () => tables.find('button')
  const controls = () => [...links(), ...buttons()]
  function blur() { doc.activeElement = body; (tables.props.onBlurCapture as () => void)?.() }
  let detailParent: unknown
  function wire() {
    // Identify model controls by raw row and role, never URL or count.
    const selector = (el: Node) => {
      let row = el.parent
      while (row && row.props['data-stats-row'] === undefined) row = row.parent
      const statsRow = row?.props['data-stats-row']
      const statsLink = el.props['data-stats-link']
      if (el.tag === 'button' && 'data-stats-toggle' in el.props) {
        return { statsLink, statsRow, query: `tr[data-stats-row="${statsRow}"] button[data-stats-toggle]` }
      }
      return { statsLink, statsRow, query: `tr[data-stats-row="${statsRow}"] a[data-stats-link="${statsLink}"]` }
    }
    const rows = links().filter(el => String(el.props['data-stats-link']).startsWith('account:'))
    const toggles = buttons().filter(el => 'data-stats-toggle' in el.props)
    const models = {
      rows: toggles.map((toggle, index) => ({
        dataset: { statsRow: selector(toggle).statsRow },
        querySelector: (q: string) => q === 'button[data-stats-toggle]' ? toggle : null,
        getBoundingClientRect() {
          const top = layout.models + index * layout.height - win.scrollY
          return { top, bottom: top + layout.height, height: layout.height }
        },
      })),
      getBoundingClientRect() {
        const top = layout.models - win.scrollY
        return { top, bottom: top + toggles.length * layout.height }
      },
    }
    const accountTable = {
      rows: rows.map((link, index) => ({
        querySelector: () => link,
        getBoundingClientRect() {
          const top = layout.rows + index * 40 - win.scrollY
          return { top, bottom: top + 40, height: 40 }
        },
      })),
      getBoundingClientRect() {
        const top = layout.rows - win.scrollY
        return { top, bottom: top + rows.length * 40 }
      },
    }
    controls().forEach((el, index) => {
      const { statsLink, statsRow } = selector(el)
      Object.assign(el, {
        dataset: { statsLink },
        closest: (query: string) => {
          if (query === 'table') return { parentElement: detailParent }
          if (query === 'tbody') return accountTable
          if (query === 'tr') return models.rows[toggles.indexOf(el)] ?? accountTable.rows[rows.indexOf(el)]
          return { dataset: { statsRow } }
        },
        getAttribute: (key: string) => el.props[key],
        contains: (node: Node) => el === node,
        getBoundingClientRect: () => ({ left: 4, top: layout.top, width: layout.width, height: 20 }),
        focus(options: FocusOptions) {
          expect(options).toEqual({ preventScroll: true })
          doc.activeElement = el
          focused.push(index)
          win.dispatchEvent(new Event('focusin'))
        },
        blur,
      })
    })
    Object.assign(tables, {
      getBoundingClientRect: () => ({ top: layout.table - win.scrollY }),
      contains: (node: Node) => controls().includes(node),
      querySelector: (query: string) => query === 'a[data-stats-link^="account:"]'
        ? links().find(el => String(el.props['data-stats-link']).startsWith('account:'))
        : query === '.model-table > tbody' ? models : undefined,
      querySelectorAll: (query: string) => controls().filter(el => selector(el).query === query),
    })
  }
  let patch: (() => void) | undefined
  function mount() {
    const parent = new Node('root')
    const app = renderer.createApp({ render: () => h(Table, { ...props, onVnodeBeforeUpdate: () => patch?.() }) }).use(pinia)
    app.provide(statsReturnKey, slot)
    app.provide(routerKey, router)
    app.provide(routeLocationKey, route as unknown as RouteLocationNormalizedLoaded)
    app.component('RouterLink', RouterLink)
    app.mount(parent)
    unmount = () => app.unmount()
    tables = parent.find('div')[0]
    wire()
    Object.assign(parent.find('input')[0], { getRootNode: () => doc })
  }
  Object.assign(system.modelTable, first)
  mount()
  await nextTick()
  return {
    win, doc, props, focused, system, links, moves, layout, blur,
    scroll(top: number) {
      const saved = { left: 0, top }
      return statsScroll(router.currentRoute.value, saved)
    },
    detailParent(box: unknown) { detailParent = box },
    // The test renderer moves keyed nodes like Vue but has no native blur
    // or layout. Apply those effects inside the same update, not on fetch.
    async refresh(change: () => void) {
      patch = change
      props.stats = { ...props.stats, until: props.stats.until + 1 }
      await nextTick()
      patch = undefined
      wire()
    },
    buttons,
    focusToggle(index = 0) {
      wire()
      hit = buttons()[index]
      doc.activeElement = hit
      return hit
    },
    focus(index: number) {
      wire()
      hit = links()[index]
      doc.activeElement = hit
      return hit
    },
    open(index: number, extra = {}) {
      wire()
      hit = links()[index]
      doc.activeElement = hit
      const activate = tables.props.onClickCapture as ((event: object) => void) | undefined
      activate?.({ isTrusted: true, button: 0, detail: 0, target: hit, currentTarget: tables, ...extra })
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
  ui.props.stats.until++
  ui.props.stats.models.alpha.requests++
  ui.props.stats.models.alpha.accounts.reverse()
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
    if (mode === 'missing') ui.props.stats.models.alpha.accounts.shift()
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

// One expanded model has five links. The next three are accounts, then keys.
// 'one' and 'two' appear in all three tables, with identical account labels.
test.each([
  [5, 'account_id=one', 6], [6, 'account_id=two', 5], [7, 'account_id=__unassigned__', 7],
  [8, 'key_id=one', 9], [9, 'key_id=two', 8], [10, 'key_id=__anonymous__', 10],
] as const)('usage link %i survives rename, resort and new time bounds', async (index, filter, target) => {
  const ui = await visit()
  const path = ui.open(index)
  expect(path).toBe('/requests?since=1&until=2&' + filter)
  await ui.go(2, path, true)
  const stats = ui.props.stats
  stats.accounts.one.name = 'renamed'
  stats.accounts.two.requests++
  stats.keys.two.requests++
  stats.until++
  ui.system.loading = true
  await ui.go(1)
  await ui.paint(target)
  expect(ui.focused).toEqual([])
  ui.system.loading = false
  await nextTick()
  expect(ui.focused).toEqual([target])
  expect(ui.links()[target].props.href).toBe('/requests?since=1&until=3&' + filter)
})

test('account, key and model origins stay separate across visits to the same dashboard', async () => {
  const ui = await visit()
  await ui.go(2, ui.open(5), true)
  await ui.go(3, '/', true)
  Object.assign(ui.system.modelTable, second)
  await nextTick()
  await ui.go(4, ui.open(8), true)
  await ui.go(5, '/', true)
  await ui.go(6, ui.open(3), true)
  await ui.go(5); await ui.paint(3)
  await ui.go(3); await ui.paint(8)
  await ui.go(1); await ui.paint(5)
  expect(ui.system.modelTable).toEqual(first)
  await ui.go(3); await ui.paint(8)
  expect(ui.system.modelTable).toEqual(second)
  await ui.go(5); await ui.paint(3)
  expect(ui.focused).toEqual([3, 8, 5, 8, 3])
})

test.each(['renamed ID', 'alias', 'hidden', 'covered', 'unfocused', 'pointer', 'script', 'shift', 'different URL',
  'session', 'clear', 'failed', 'focusin', 'touchstart', 'wheel', 'keydown', 'retry', 'abandoned'])(
  'usage return: %s', async mode => {
    const ui = await visit()
    const original = mode === 'alias' ? 10 : 5
    const path = ui.open(original, {
      isTrusted: mode !== 'script', detail: mode === 'pointer' ? 1 : 0, shiftKey: mode === 'shift',
    })
    if (mode === 'unfocused') ui.doc.activeElement = ui.doc.body
    if (mode === 'hidden') await ui.paint(4)
    await ui.go(2, mode === 'different URL' ? path + '&extra=1' : path, true)
    const stats = ui.props.stats
    if (mode === 'renamed ID') {
      const { one, ...remaining } = stats.accounts
      Object.assign(stats, { accounts: { other: one, ...remaining } })
    }
    if (mode === 'alias') {
      const { 匿名, ...remaining } = stats.keys
      Object.assign(stats, { keys: { ...remaining, __anonymous__: 匿名 } })
    }
    const token = getToken()
    try {
      ui.system.loading = true
      await ui.go(1); await ui.paint(mode === 'covered' ? 3 : original)
      if (mode === 'session') setToken(token)
      if (mode === 'clear') ui.system.historyGeneration++
      if (mode === 'failed') ui.system.statsError = 'failed'
      ui.win.dispatchEvent(new Event(mode === 'abandoned' ? 'click' : mode))
      if (mode === 'retry' || mode === 'abandoned') {
        await ui.go(2, path); await ui.go(1); await ui.paint(original)
      }
      ui.system.loading = false
      await nextTick()
      ui.system.statsError = null
      await nextTick()
      expect(ui.focused).toEqual(mode === 'retry' ? [original] : [])
    } finally { if (mode === 'session') setToken(token) }
  },
)

test.each([0, 3, 5, 8])('a refresh changes the URL of link %i before the original push commits', async index => {
  const ui = await visit()
  const path = ui.open(index)
  ui.props.stats.until++
  await nextTick()
  const updated = ui.links()[index].props.href
  expect(updated).not.toBe(path)
  await ui.go(2, path, true)
  await ui.go(1); await ui.paint(index)
  expect(ui.focused).toEqual([index])
  expect(ui.links()[index].props.href).toBe(updated)
})

test('a push to the newer URL is not the original keyboard activation', async () => {
  const ui = await visit()
  ui.open(5)
  ui.props.stats.until++
  await nextTick()
  await ui.go(2, String(ui.links()[5].props.href), true)
  await ui.go(1); await ui.paint(5)
  expect(ui.focused).toEqual([])
})

test.each([0, 1, 2, 3, 5, 8])('realign only the original role %i after browser scroll anchoring', async index => {
  const ui = await visit()
  await ui.go(2, ui.open(index), true)
  ui.system.loading = true
  await ui.go(1)
  await ui.paint(index)
  expect(ui.moves).toEqual([])
  // Commit to the old DOM. Rendering the fresh rows moves both the window
  // and the requested link before the post-render focus check.
  ui.system.loading = false
  ui.win.scrollY += 65
  ui.layout.top = -490
  await nextTick()
  expect(ui.moves).toEqual([-650])
  expect(ui.focused).toEqual([index])
  expect(ui.layout.top).toBe(160)
})

test.each(['sticky', 'short', 'repeat', 'pointer', 'tap'])('link position on %s return', async mode => {
  const ui = await visit()
  const pointer = mode === 'pointer' || mode === 'tap'
  const path = ui.open(1, { detail: pointer ? 1 : 0 })
  if (mode === 'tap') ui.doc.activeElement = ui.doc.body
  await ui.go(2, path, true)
  await ui.go(1)
  if (mode === 'short') ui.win.innerHeight = 140
  ui.layout.top = mode === 'sticky' ? 39 : 1050
  await ui.paint(1)
  expect(ui.moves).toHaveLength(1)
  expect(ui.focused).toEqual(pointer ? [] : [1])
  expect(ui.layout.top).toBeGreaterThanOrEqual(ui.layout.header)
  expect(ui.layout.top + 20).toBeLessThanOrEqual(ui.win.innerHeight)
  if (mode !== 'short') expect(ui.layout.top).toBe(160)
  if (mode === 'repeat' || pointer) {
    await ui.go(2, path)
    await ui.go(1)
    ui.layout.top = 345
    await ui.paint(1)
    expect(ui.moves).toEqual([890, 185])
    expect(ui.focused).toEqual(pointer ? [] : [1, 1])
  }
})

test.each(['active', 'hidden', 'missing', 'failed', 'range', 'sort', 'history', 'script', 'modifier',
  'scroll', 'before render', 'blur', 'wheel', 'focusin', 'touchstart', 'pointerdown', 'input', 'keydown', 'click'])(
  'do not realign or focus after %s', async mode => {
    const ui = await visit()
    await ui.go(2, ui.open(3, { isTrusted: mode !== 'script', metaKey: mode === 'modifier' }), true)
    if (mode === 'missing') ui.props.stats.models.alpha.accounts.shift()
    ui.system.loading = true
    await ui.go(1)
    await ui.paint(3)
    if (mode === 'active') ui.doc.activeElement = ui.links()[2]
    if (mode === 'hidden') ui.doc.hidden = true
    if (mode === 'range') ui.system.appliedStatsRange = '7d'
    if (mode === 'sort') ui.system.modelTable.sort = 'requests'
    if (mode === 'history') ui.system.historyGeneration++
    if (mode === 'failed') ui.system.statsError = 'failed'
    if (mode === 'before render' || mode === 'scroll') ui.win.scrollY += 10
    ui.win.dispatchEvent(new Event(mode))
    if (mode === 'scroll') ui.win.scrollY -= 10
    ui.system.loading = false
    ui.layout.top = -520
    await nextTick()
    expect(ui.moves).toEqual([])
    expect(ui.focused).toEqual([])
  },
)

test.each(['unchanged', 'manual scroll'])('after a panel above the table grows: %s', async mode => {
  const scroll = mode === 'manual scroll'
  const ui = await visit()
  await ui.go(2, ui.open(1), true)
  ui.system.loading = true
  await ui.go(1)
  await ui.paint(1)
  ui.layout.table += 28
  ui.win.scrollY += 28
  ui.win.dispatchEvent(new Event('scroll'))
  if (scroll) ui.win.scrollY -= 28
  ui.system.loading = false
  ui.layout.top = -490
  await nextTick()
  expect(ui.moves).toEqual(scroll ? [] : [-650])
  expect(ui.focused).toEqual(scroll ? [] : [1])
})

test.each(['opening', 'away', 'after pointer'])('do not carry a link to another applied range: %s', async mode => {
  const ui = await visit()
  const path = ui.open(1, { detail: mode === 'after pointer' ? 1 : 0 })
  if (mode === 'opening') ui.system.appliedStatsRange = 'today'
  await ui.go(2, path, true)
  if (mode === 'after pointer') {
    await ui.go(1)
    await ui.paint(1)
    ui.system.appliedStatsRange = 'today'
    await ui.go(2, path)
  }
  if (mode === 'away') ui.system.appliedStatsRange = 'today'
  await ui.go(1)
  ui.layout.top = 1000
  await ui.paint(1)
  expect(ui.system.appliedStatsRange).toBe('today')
  expect(ui.moves).toEqual([])
  expect(ui.focused).toEqual([])
})

test.each([0, 1, 2, 3, 5, 8])('keep the exact live link %i when the stats render blurs a moved node', async index => {
  const ui = await visit()
  const target = ui.focus(index)
  const href = target.props.href
  await ui.refresh(() => {
    ui.blur()
    ui.layout.top = -900
  })
  expect(ui.doc.activeElement === target).toBe(true)
  expect(ui.focused).toEqual([index])
  expect(ui.moves).toEqual([-1060])
  expect(target.props.href).not.toBe(href)
  await ui.refresh(() => { ui.layout.top += 65 })
  expect(ui.doc.activeElement === target).toBe(true)
  expect(ui.focused).toEqual([index])
  expect(ui.moves).toEqual([-1060, 65])
  await ui.refresh(() => {})
  expect(ui.moves).toHaveLength(2)
  expect(ui.focused).toHaveLength(1)
})

test.each(['lost', 'outside', 'covered', 'background', 'hidden', 'redirect', 'session', 'traversal', 'removed', 'duplicate'])(
  'stats replacement leaves the reader alone: %s', async mode => {
    const ui = await visit()
    const token = getToken()
    try {
      ui.focus(3)
      if (mode === 'lost') ui.doc.activeElement = ui.doc.body
      if (mode === 'outside') ui.layout.top = -40
      if (mode === 'covered') ui.layout.top = 59
      if (mode === 'background') ui.doc.hasFocus = () => false
      if (mode === 'hidden') ui.doc.hidden = true
      if (mode === 'traversal') ui.win.history.state.position++
      const accounts = ui.props.stats.models.alpha.accounts
      if (mode === 'removed') accounts.shift()
      if (mode === 'duplicate') accounts.push({ ...accounts[0] })
      await ui.refresh(() => {
        ui.doc.activeElement = mode === 'redirect' ? ui.links()[1] : ui.doc.body
        ui.layout.top = -800
        if (mode === 'session') setToken(token)
      })
      expect(ui.focused).toEqual([])
      expect(ui.moves).toEqual([])
      await ui.refresh(() => {})
      expect(ui.focused).toEqual([])
      expect(ui.moves).toEqual([])
    } finally { if (mode === 'session') setToken(token) }
  },
)

test('a blur within a refresh does not drop a pending activation or invent a new one', async () => {
  const ui = await visit()
  const path = ui.open(0)
  await ui.refresh(ui.blur)
  expect(ui.links()[0].props.href).not.toBe(path)
  await ui.go(2, path, true)
  await ui.go(1); await ui.paint(0)
  expect(ui.focused).toEqual([0, 0])
  ui.focus(1)
  await ui.refresh(ui.blur)
  await ui.go(2, String(ui.links()[1].props.href), true)
  await ui.go(1); await ui.paint(1)
  expect(ui.focused).toEqual([0, 0, 1])
})

test.each([74, 785])('leave partially visible live link at %i alone until it moves', async top => {
  const ui = await visit()
  ui.layout.top = top
  ui.focus(0)
  await ui.refresh(() => {})
  expect(ui.moves).toEqual([])
  await ui.refresh(() => { ui.layout.top -= 600 })
  expect(ui.moves).toHaveLength(1)
  expect(ui.layout.top).toBe(top === 74 ? ui.layout.header : ui.win.innerHeight - 20)
  expect(ui.focused).toEqual([])
})

test.each(['expanded', 'collapsed'])('keep the same model toggle on live reorder: %s', async state => {
  const expanded = state === 'expanded'
  const ui = await visit()
  Object.assign(ui.system.modelTable, { ...empty, expanded: expanded ? 'alpha' : '' })
  await nextTick()
  const button = ui.focusToggle()
  const calls = ui.links()[0]
  const href = calls.props.href
  ui.props.stats.models.beta.requests++
  await ui.refresh(() => {
    ui.blur()
    ui.layout.top += 65
  })
  expect(ui.buttons()[1] === button && ui.doc.activeElement === button).toBe(true)
  expect(button.props['aria-expanded']).toBe(expanded)
  expect(ui.links()[2] === calls).toBe(true)
  expect(calls.props.href).not.toBe(href)
  expect(ui.moves).toEqual([65])
  expect(ui.focused).toHaveLength(1)
  await ui.refresh(() => {})
  expect(ui.moves).toEqual([65])
  expect(ui.focused).toHaveLength(1)
  // A refocused toggle is not an activation of the model's request link.
  await ui.go(2, String(calls.props.href), true)
  await ui.go(1); await ui.paint(2)
  expect(ui.focused).toHaveLength(1)
})

test.each(['blur', 'hidden', 'covered', 'outside', 'other focus', 'removed', 'different row', 'other role'])(
  'leave a model toggle alone after %s', async mode => {
    const ui = await visit()
    const button = ui.focusToggle()
    if (mode === 'blur') ui.blur()
    if (mode === 'hidden') ui.doc.hidden = true
    if (mode === 'covered') ui.layout.top = 40
    if (mode === 'outside') ui.layout.top = 1000
    if (mode === 'removed') ui.system.modelTable.search = 'beta'
    if (mode === 'other role') delete button.props['data-stats-toggle']
    await ui.refresh(() => {
      ui.blur()
      if (mode === 'other focus') ui.doc.activeElement = ui.links()[0]
      if (mode === 'different row') button.parent!.parent!.props['data-stats-row'] = 'beta'
      ui.layout.top = -300
    })
    expect(ui.moves).toEqual([])
    expect(ui.focused).toEqual([])
  },
)

// Model details scroll inside the accounts table on narrow screens, but
// the enclosing model table can own the overflow at desktop widths.
function overflow(ui: Awaited<ReturnType<typeof visit>>) {
  const box = (width: number) => ({
    clientWidth: width, clientLeft: 0, offsetWidth: width, scrollWidth: 1044, scrollLeft: 0,
    getBoundingClientRect() { return { left: 34, right: 34 + this.clientWidth, width: this.clientWidth } },
    closest: (): unknown => null,
  })
  const inner = box(322)
  const outer = box(1044)
  let offset = 0
  Object.defineProperty(outer, 'scrollLeft', {
    get: () => offset,
    set: x => { offset = Math.max(0, Math.min(x, outer.scrollWidth - outer.clientWidth)) },
  })
  inner.closest = () => ({ parentElement: outer })
  const attach = (index: number, width = 768, left = 46) => {
    const el = ui.links()[index]
    const { closest, getBoundingClientRect } = el as unknown as HTMLAnchorElement
    Object.assign(el, {
      closest: (query: string) => query === 'table' ? { parentElement: inner } : closest(query),
      getBoundingClientRect() {
        const x = left - inner.scrollLeft - outer.scrollLeft
        return { ...getBoundingClientRect(), left: x, width, right: x + width }
      },
    })
    const hit = ui.doc.elementFromPoint
    ui.doc.elementFromPoint = (x, y) => x < 34 || x >= 34 + Math.min(inner.clientWidth, outer.clientWidth)
      ? undefined : hit(x, y)
  }
  return { attach, inner, outer }
}

test.each([0, 155, 650, -650])('restore the visible slice of a wide link (scrollLeft %i)', async left => {
  const ui = await visit()
  const { attach, inner } = overflow(ui)
  const path = ui.open(3)
  const start = left < 0 ? 344 - 768 : 46
  inner.scrollLeft = left
  attach(3, 768, start)
  await ui.go(2, path, true)
  inner.scrollLeft = 0
  ui.props.stats.models.alpha.accounts.reverse()
  ui.props.stats.until++
  await ui.go(1)
  attach(4, 768, start)
  await ui.paint(4)
  expect(inner.scrollLeft).toBe(left)
  expect(ui.focused).toEqual([4])
  expect(ui.links()[4].props.href).toBe('/requests?model=alpha&since=1&until=3&account_id=one')
  expect(ui.moves).toEqual([])
})

test.each(['keyboard', 'pointer', 'tap', 'rename'])('on %s return use only the current overflowing table', async mode => {
  const ui = await visit()
  const { attach, inner, outer } = overflow(ui)
  const pointer = mode === 'pointer' || mode === 'tap'
  const path = ui.open(3, { detail: pointer ? 1 : 0 })
  if (mode === 'tap') ui.doc.activeElement = ui.doc.body
  inner.scrollLeft = 155
  attach(3)
  await ui.go(2, path, true)
  inner.scrollLeft = 0
  inner.clientWidth = inner.offsetWidth = 1044
  outer.clientWidth = outer.offsetWidth = 790
  ui.win.innerWidth = 900
  await ui.go(1)
  attach(3, mode === 'rename' ? 24 : 768)
  ui.layout.top += 100
  await ui.paint(3)
  expect(ui.moves).toEqual([100])
  expect(inner.scrollLeft).toBe(0)
  if (mode === 'rename') expect(outer.scrollLeft).toBe(0)
  else expect(outer.scrollLeft).toBe(155)
  expect(ui.focused).toEqual(pointer ? [] : [3])
})

test.each(['scrolled out', 'covered', 'wheel', 'touchstart', 'keydown', 'scroll', 'scroll back', 'failed', 'other'])(
  'leave a horizontal table alone after %s', async mode => {
    const ui = await visit()
    const { attach, inner } = overflow(ui)
    const path = ui.open(3)
    inner.scrollLeft = 155
    attach(3, mode === 'scrolled out' ? 48 : 768)
    if (mode === 'covered') await ui.paint(4)
    await ui.go(2, path, true)
    ui.system.loading = true
    inner.scrollLeft = 0
    if (mode === 'other') ui.props.stats.models.alpha.accounts.shift()
    await ui.go(1)
    attach(3)
    await ui.paint(3)
    ui.layout.top += 80
    if (mode === 'failed') ui.system.statsError = 'error'
    if (mode === 'scroll') inner.scrollLeft = 30
    if (mode === 'scroll back') {
      // Simulate a captured descendant scroll with the final offset back at zero.
      ui.win.dispatchEvent(Object.defineProperty(new Event('scroll'), 'target', { value: ui.links()[3] }))
    } else ui.win.dispatchEvent(new Event(mode))
    ui.system.loading = false
    await nextTick()
    expect(ui.focused).toEqual([])
    expect(inner.scrollLeft).toBe(mode === 'scroll' ? 30 : 0)
    expect(ui.moves).toEqual([])
  },
)

test('same URL visits keep independent offsets for the same model account', async () => {
  const ui = await visit()
  const { inner, attach } = overflow(ui)
  for (const [position, offset] of [[1, 155], [3, 650]]) {
    if (position !== 1) await ui.go(position, '/', true)
    const path = ui.open(3)
    inner.scrollLeft = offset
    attach(3)
    await ui.go(position + 1, path, true)
    inner.scrollLeft = 0
  }
  for (const [position, offset] of [[3, 650], [1, 155], [3, 650]]) {
    await ui.go(position)
    attach(3)
    await ui.paint(3)
    expect(inner.scrollLeft).toBe(offset)
  }
  expect(ui.focused).toEqual([3, 3, 3])
})

test('refresh of a partly clipped live row uses the latest visible slice', async () => {
  const ui = await visit()
  const { inner, attach } = overflow(ui)
  const el = ui.focus(3)
  inner.scrollLeft = 650
  attach(3)
  await ui.refresh(() => {
    ui.blur()
    ui.layout.top -= 215
    inner.scrollLeft = 0
  })
  expect(ui.moves).toEqual([-215])
  expect(inner.scrollLeft).toBe(650)
  expect(ui.doc.activeElement === el).toBe(true)
})

test.each([155, -155, 722, -722])('sidebar return to the account columns at %i without taking focus', async left => {
  const ui = await visit()
  const { inner, outer } = overflow(ui)
  ui.detailParent(inner)
  inner.scrollLeft = left
  await ui.go(2, '/requests', true)
  inner.scrollLeft = 0
  if (left > 0) {
    inner.clientWidth = 1044
    outer.clientWidth = 590
  } else inner.clientWidth = 590
  ui.props.stats.models.alpha.accounts.reverse()
  ui.system.loading = true
  await ui.go(1)
  const expected = Math.abs(left) === 722 ? Math.sign(left) * 454 : left
  expect(outer.scrollLeft).toBe(Math.max(0, expected))
  expect(inner.scrollLeft).toBe(Math.min(0, expected))
  const pane = left > 0 ? outer : inner
  pane.scrollLeft = 31
  ui.system.loading = false
  await ui.refresh(() => {})
  expect(pane.scrollLeft).toBe(31)
  expect(ui.moves).toEqual([])
  expect(ui.focused).toEqual([])
})

test.each(['session', 'generation', 'range', 'hidden', 'missing', 'moved', 'filter', 'focus', 'no overflow'])(
  'skip account column return after %s', async mode => {
    const ui = await visit()
    const { inner } = overflow(ui)
    ui.detailParent(inner)
    inner.scrollLeft = 200
    await ui.go(2, '/requests', true)
    inner.scrollLeft = mode === 'moved' ? 27 : 0
    const token = getToken()
    try {
      if (mode === 'session') setToken(token)
      if (mode === 'generation') ui.system.historyGeneration++
      if (mode === 'range') ui.system.appliedStatsRange = '7d'
      if (mode === 'hidden') ui.doc.hidden = true
      if (mode === 'missing') ui.props.stats.models.alpha.accounts.splice(0)
      if (mode === 'no overflow') inner.clientWidth = inner.scrollWidth
      const back = ui.go(1)
      if (mode === 'filter') ui.system.modelTable.search = ''
      if (mode === 'focus') ui.focus(3)
      await back
      expect(inner.scrollLeft).toBe(mode === 'moved' ? 27 : 0)
      expect(ui.moves).toEqual([])
      expect(ui.focused).toEqual([])
    } finally { if (mode === 'session') setToken(token) }
  },
)

test('two visits to the same model remember independent columns, including zero', async () => {
  const ui = await visit()
  const { inner } = overflow(ui)
  ui.detailParent(inner)
  await ui.go(2, '/requests', true)
  await ui.go(3, '/', true)
  inner.scrollLeft = -155
  await ui.go(1)
  expect(inner.scrollLeft).toBe(0)
  await ui.go(3)
  expect(inner.scrollLeft).toBe(-155)
  await ui.go(1)
  expect(inner.scrollLeft).toBe(0)
})

test('an optional column does not evict settings at the history entry limit', async () => {
  const ui = await visit()
  const { inner } = overflow(ui)
  ui.detailParent(inner)
  const search = first.search.padStart(8192 - '/'.length - first.sort.length - first.expanded.length)
  ui.system.modelTable.search = search
  await nextTick()
  inner.scrollLeft = 140
  await ui.go(2, '/requests', true)
  Object.assign(ui.system.modelTable, second)
  inner.scrollLeft = 0
  await ui.go(1)
  expect(ui.system.modelTable).toEqual({ ...first, search })
  expect(inner.scrollLeft).toBe(0)
})

// With the header, the reading line is y=438.5, inside the second row.
// Emulate scrollBehavior between the destination render and the next frame.
test.each(['normal', 'reverse', 'short', 'no overflow', 'moving', 'long ID', 'same width', 'deleted',
  'other filter', 'range', 'cleared', 'focus', 'hidden', 'outside', 'mismatch', 'no room', 'failed read'])(
  'the router restores the centered detail by ID: %s', async mode => {
    const ui = await visit()
    const { inner } = overflow(ui)
    const before = { left: 0, top: 2000 }
    const rows = ui.props.stats.models.alpha.accounts
    if (mode === 'long ID') {
      rows[1].account_id = 'a'.repeat(8192)
      await ui.refresh(() => {})
    }
    if (mode !== 'no overflow') ui.detailParent(inner)
    inner.scrollLeft = 109
    ui.win.scrollY = before.top
    ui.layout.rows = mode === 'outside' ? 2610 : 2370
    await ui.go(2, '/requests', true)
    if (mode === 'reverse') rows.reverse()
    if (mode === 'deleted') rows.pop()
    if (mode === 'range') ui.system.appliedStatsRange = '7d'
    if (mode === 'cleared') ui.system.historyGeneration++
    if (mode === 'failed read') ui.system.statsError = 'unavailable'
    if (mode === 'hidden') ui.doc.hidden = true
    inner.scrollLeft = 0
    ui.win.scrollY = 80
    if (mode !== 'same width') ui.win.innerWidth = 1300
    if (mode === 'short') ui.win.innerHeight = 330
    if (mode === 'no room') ui.win.innerHeight = 100
    ui.layout.rows = 1770
    const back = ui.go(1)
    if (mode === 'other filter') ui.system.modelTable.search = 'a'
    if (mode === 'focus') ui.focus(3)
    if (mode === 'moving') ui.win.scrollY += 20
    if (mode === 'mismatch') before.top++
    const replacement = ui.scroll(before.top)
    if (mode === 'moving' || mode === 'focus') expect(replacement).toBe(false)
    else {
      const expected = mode === 'reverse' ? 1360 : mode === 'short' ? 1626.5 :
        ['normal', 'no overflow'].includes(mode) ? 1400 : before.top
      expect(replacement).toEqual({ ...before, top: expected })
    }
    expect(ui.scroll(before.top)).toEqual(before)
    await back
    if (mode === 'long ID') expect(inner.scrollLeft).toBe(109)
    expect(ui.moves).toEqual([])
    expect(ui.focused).toEqual([])
  },
)

test.each(['leaving', 'arriving', 'drawer'])('account reading under a %s dialog', async mode => {
  const ui = await visit()
  const id = mode === 'drawer' ? 'console-navigation' : 'dialog'
  const open = () => pushModal({ id, host: () => null, panel: () => ({ id } as HTMLElement), close() {} })
  try {
    ui.layout.rows = 2370
    ui.win.scrollY = 2000
    if (mode !== 'arriving') open()
    await ui.go(2, '/requests', true)
    removeModal(id)
    ui.win.innerWidth = 1280
    ui.win.scrollY = 0
    ui.layout.rows = 1770
    if (mode === 'arriving') open()
    const back = ui.go(1)
    expect(ui.scroll(2000)).toEqual({ left: 0, top: mode === 'drawer' ? 1400 : 2000 })
    await back
  } finally { removeModal(id) }
})

// On a narrow screen the reading line crosses the second model a quarter
// of the way down its 200px card. After the layout switch each row is 80px.
test.each(['normal', 'reverse', 'deleted', 'account open', 'same width', 'sort', 'search', 'cleared',
  'range', 'failed', 'moved', 'focus', 'top', 'outside', 'mismatch', 'hidden', 'short', 'no room'])(
  'restore the model summary by name and fraction: %s', async mode => {
    const ui = await visit()
    Object.assign(ui.system.modelTable, empty, { expanded: mode === 'account open' ? 'beta' : '' })
    await ui.refresh(() => {})
    const scroll = mode === 'top' ? 0 : 2000
    ui.win.scrollY = scroll
    ui.layout.models = scroll + (mode === 'outside' ? 500 : 188.5)
    ui.layout.height = 200
    await ui.go(2, '/requests', true)
    if (mode === 'reverse') ui.props.stats.models.beta.requests = 8
    if (mode === 'deleted') Reflect.deleteProperty(ui.props.stats.models, 'beta')
    if (mode === 'cleared') ui.system.historyGeneration++
    if (mode === 'range') ui.system.appliedStatsRange = '7d'
    if (mode === 'failed') ui.system.statsError = 'error'
    if (mode === 'hidden') ui.doc.hidden = true
    if (mode !== 'same width') ui.win.innerWidth = 1300
    if (mode === 'short') ui.win.innerHeight = 170
    if (mode === 'no room') ui.win.innerHeight = 130
    ui.win.scrollY = 125
    ui.layout.models = 1100
    ui.layout.height = 80
    const back = ui.go(1)
    if (mode === 'sort') ui.system.modelTable.sort = 'errors'
    if (mode === 'search') ui.system.modelTable.search = 'alpha'
    if (mode === 'moved') ui.win.scrollY = 300
    if (mode === 'focus') ui.focusToggle()
    const before = mode === 'mismatch' ? scroll + 1 : scroll
    const next = ui.scroll(before)
    if (mode === 'moved' || mode === 'focus') expect(next).toBe(false)
    else {
      const top = mode === 'reverse' ? 681.5 : mode === 'short' ? 1090 :
        ['normal', 'account open'].includes(mode) ? 761.5 : before
      expect(next).toEqual({ left: 0, top })
    }
    expect(ui.scroll(before)).toEqual({ left: 0, top: before })
    await back
    expect(ui.moves).toEqual([])
    expect(ui.focused).toEqual([])
  },
)
