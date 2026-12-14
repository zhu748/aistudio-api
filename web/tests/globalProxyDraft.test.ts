import { afterEach, expect, mock, spyOn, test } from 'bun:test'
import { plugin } from 'bun'
import { createPinia } from 'pinia'
import { createRenderer, h, nextTick, shallowReactive } from 'vue'
import { routeLocationKey, type RouteLocationNormalizedLoaded } from 'vue-router'
import { createHistoryReturns } from '../src/composables/historyEntry.ts'
import { compileScript, parse } from 'vue/compiler-sfc'
import { getTokenGeneration, setToken } from '../src/api/client.ts'
import { proxyOverviewKey, type ProxyOverviewSlot } from '../src/composables/proxyOverview.ts'
import { operationsApi, type ProxyStatus } from '../src/api/operations.ts'
import { useToastStore } from '../src/stores/toast.ts'
import { refreshCurrentPage, refreshSuperseded } from '../src/composables/usePageRefresh.ts'

// Mount the real page; stub the field boundary so raw controls and the composed model can vary independently.
plugin({ name: 'proxy-page-setup-test', setup(build) {
  build.onResolve({ filter: /\.vue$/ }, ({ importer, path }) =>
    importer.endsWith('/ProxiesView.vue') ? { path, namespace: 'proxy-page-child' } : undefined)
  build.onLoad({ filter: /.*/, namespace: 'proxy-page-child' }, ({ path }) => ({
    loader: 'object', exports: { default: { render: () => h(path.endsWith('/Button.vue') ? 'button' : 'proxy-field') } },
  }))
  build.onLoad({ filter: /\/ProxiesView\.vue$/ }, async ({ path }) => {
    const { descriptor } = parse(await Bun.file(path).text(), { filename: path })
    return { contents: compileScript(descriptor, { id: 'proxy-page', inlineTemplate: true }).content, loader: 'ts' }
  })
} })
const { default: Page } = await import('../src/views/ProxiesView.vue')
const a = 'http://a.invalid:8101', b = 'https://b.invalid:8102'
const status = { global_proxy: a, signer: '', accounts: [] }
let unmount: (() => void) | undefined
let cleanup: (() => void) | undefined
afterEach(() => { unmount?.(); cleanup?.(); cleanup = undefined; mock.restore() })

async function form(initial?: Promise<ProxyStatus>, slot?: ProxyOverviewSlot, route?: ReturnType<typeof navigation>['route']) {
  const input = { value: '' }, select = { value: 'auto' }
  class Host {
    constructor(readonly tag: string) {}
    parent: Host | null = null
    get attached(): boolean { return this.tag === 'root' || !!this.parent?.attached }
    text = ''
    props: Record<string, unknown> = {}
    fire(name: string, value: unknown): unknown {
      const handler = this.props[name]
      if (typeof handler !== 'function') throw Error(`Missing ${name} binding`)
      return handler(value)
    }
    querySelectorAll() { return [input, select] }
  }
  const nodes: Host[] = []
  const renderer = createRenderer<Host, Host>({
    createElement(tag) { const el = new Host(tag); nodes.push(el); return el },
    insert(child, parent) { child.parent = parent }, patchProp(el, key, _, value) { el.props[key] = value },
    parentNode: node => node.parent, nextSibling: () => null,
    createText(text) { const node = new Host(''); node.text = text; nodes.push(node); return node },
    createComment: () => new Host(''), remove(node) { node.parent = null },
    setText(node, text) { node.text = text }, setElementText(node, text) { node.text = text },
  })
  const read = spyOn(operationsApi, 'proxies').mockResolvedValue(status)
  if (initial) read.mockReturnValueOnce(initial)
  const app = renderer.createApp(Page)
  if (slot) app.provide(proxyOverviewKey, slot)
  if (route) app.provide(routeLocationKey, route as RouteLocationNormalizedLoaded)
  app.use(createPinia()); app.component('RouterLink', { render: () => null }); app.mount(new Host('root'))
  unmount = () => { app.unmount(); unmount = undefined }
  await nextTick(); read.mockClear() // Ignore the normal initial read.
  const form = nodes.find(n => n.tag === 'form')!, field = nodes.find(n => n.tag === 'proxy-field')!
  const button = nodes.find(n => n.tag === 'button' && n.props.type === 'submit')!
  const edit = async (raw: string, type = 'http', composed = raw.trim()) => {
    input.value = raw; select.value = type
    form.fire('onInput', { target: input }); form.fire('onChange', { target: select })
    field.fire('onUpdate:modelValue', composed); await nextTick()
  }
  const refresh = nodes.find(n => n.tag === 'button' && 'loading' in n.props)!
  const displayed = nodes.find(n => n.tag === 'code')!
  await edit(a)
  return { read, edit, model: () => field.props.modelValue, saving: () => button.props.loading,
    localRefresh: () => refresh.fire('onClick', {}), busy: () => refresh.props.loading,
    displayed: () => displayed.text, alert: () => nodes.find(n => n.parent && n.props.role === 'alert')?.text,
    facts: () => nodes.filter(n => n.attached && n.tag === 'dd').map(n => n.text.trim()),
    text: () => nodes.filter(n => n.attached).map(n => n.text).join(' '),
    hasRows: () => nodes.some(n => n.attached && n.tag === 'tbody'),
    summary: () => nodes.find(n => n.attached && n.props.title === '账号出口路由')?.props.description,
    submit: () => form.fire('onSubmit', { currentTarget: form, preventDefault() {} }),
  }
}

test.each(['unchanged', 'B', 'A-B-A', 'spaces', 'type', 'noop', 'direct', 'composing'])(
  'successful PUT clears only its own draft (%s); another write needs another submit', async mode => {
    const ui = await form()
    const write = Promise.withResolvers<{ note: string }>()
    const put = spyOn(operationsApi, 'saveProxy').mockReturnValueOnce(write.promise).mockResolvedValue({ note: 'saved' })
    const read = Promise.withResolvers<typeof status>()
    ui.read.mockReturnValueOnce(read.promise)
    const first = ui.submit()
    if (mode === 'B' || mode === 'A-B-A') await ui.edit(b, 'https')
    if (mode === 'A-B-A' || mode === 'noop') await ui.edit(a)
    if (mode === 'spaces') await ui.edit(` ${a} `)
    if (mode === 'type') await ui.edit(a, 'https')
    if (mode === 'direct') await ui.edit('')
    if (mode === 'composing') await ui.edit('未完成输入', 'http', a)
    write.resolve({ note: 'saved' }); await write.promise; await nextTick()
    const next = mode === 'B' ? b : ['A-B-A', 'spaces', 'type', 'composing'].includes(mode) ? a : ''
    expect([ui.model(), ui.saving()]).toEqual([next, true])
    read.resolve(status); await first; await nextTick()
    expect([ui.model(), ui.saving()]).toEqual([next, false])
    expect(put.mock.calls).toEqual([[a]])
    await ui.submit(); await nextTick()
    expect(put.mock.calls).toEqual([[a], [next]])
    expect(ui.model()).toBe('')
  },
)

test.each([false, true])('failed write leaves the current draft and skips the refresh (new edit: %p)', async changed => {
  const ui = await form()
  const write = Promise.withResolvers<{ note: string }>()
  spyOn(operationsApi, 'saveProxy').mockReturnValue(write.promise)
  const pending = ui.submit()
  if (changed) await ui.edit(b, 'https')
  write.reject(new Error('save rejected')); await pending; await nextTick()
  expect([ui.model(), ui.saving()]).toEqual([changed ? b : a, false])
  expect(ui.read).not.toHaveBeenCalled()
  expect(useToastStore().toasts.map(t => [t.type, t.message])).toEqual([['error', 'save rejected']])
})

for (const oldFirst of [true, false]) {
  for (const oldOK of [true, false]) {
    for (const nextOK of [true, false]) {
      for (const topbarFirst of [true, false]) {
        test(`status overlap: oldFirst=${oldFirst}, oldOK=${oldOK}, nextOK=${nextOK}, topbarFirst=${topbarFirst}`, async () => {
          const ui = await form()
          await ui.edit(b)
          const put = spyOn(operationsApi, 'saveProxy')
          const old = Promise.withResolvers<typeof status>()
          const next = Promise.withResolvers<typeof status>()
          ui.read.mockReturnValueOnce(old.promise).mockReturnValueOnce(next.promise)
          const oldRead = topbarFirst ? refreshCurrentPage() : ui.localRefresh()
          const nextRead = topbarFirst ? ui.localRefresh() : refreshCurrentPage()
          const finishOld = () => oldOK ? old.resolve({ ...status, global_proxy: 'http://old.invalid' })
            : old.reject(new Error('older status failed'))
          const finishNext = () => nextOK ? next.resolve({ ...status, global_proxy: '' })
            : next.reject(new Error('current status failed'))
          if (oldFirst) {
            finishOld()
            expect(await oldRead).toBe(refreshSuperseded)
            await nextTick()
            expect([ui.busy(), ui.displayed(), ui.alert()]).toEqual([true, a, undefined])
            finishNext()
            expect(await nextRead).toBe(nextOK)
          } else {
            finishNext()
            expect(await nextRead).toBe(nextOK)
            finishOld()
            expect(await oldRead).toBe(refreshSuperseded)
          }
          await nextTick()
          expect([ui.busy(), ui.displayed(), ui.alert(), ui.model()]).toEqual([
            false, nextOK ? '直连' : a, nextOK ? undefined : 'current status failed', b,
          ])
          expect(ui.read).toHaveBeenCalledTimes(2)
          expect(put).not.toHaveBeenCalled()
        })
      }
    }
  }
}

test('read after save supersedes an older Topbar refresh without writing a new draft', async () => {
  const ui = await form()
  const old = Promise.withResolvers<typeof status>()
  const latest = Promise.withResolvers<typeof status>()
  const ack = Promise.withResolvers<{ note: string }>()
  const put = spyOn(operationsApi, 'saveProxy').mockReturnValue(ack.promise)
  ui.read.mockReturnValueOnce(old.promise).mockReturnValueOnce(latest.promise)
  const refreshing = refreshCurrentPage()
  const saving = ui.submit()
  await ui.edit(b, 'https')
  ack.resolve({ note: 'saved' }); await ack.promise; await nextTick()
  old.resolve({ ...status, global_proxy: 'http://old.invalid' })
  expect(await refreshing).toBe(refreshSuperseded)
  await nextTick()
  expect([ui.busy(), ui.saving(), ui.displayed(), ui.model()]).toEqual([true, true, a, b])
  latest.resolve(status); await saving; await nextTick()
  expect([ui.busy(), ui.saving(), ui.displayed(), ui.model()]).toEqual([false, false, a, b])
  expect(put.mock.calls).toEqual([[a]])
})

const shared = {
  global_proxy: a, signer: 'local-only',
  bridge: { available: true, binary: 'example', idle_minutes: 30, instances: [] },
  accounts: ['first', 'second'].map(id => ({
    account_id: id, name: 'example-' + id, proxy: a, source: 'global', enabled: true,
  })),
}

test('first load and failed read show no assumed route, bridge installation, or empty pool', async () => {
  const first = Promise.withResolvers<ProxyStatus>()
  const ui = await form(first.promise)
  expect([ui.busy(), ui.displayed(), ui.facts()]).toEqual([true, '正在读取…', ['正在读取…', '正在读取…']])
  expect(ui.text()).toContain('正在读取账号出口')
  first.reject(new Error('offline'))
  await first.promise.catch(() => {}); await nextTick()
  expect([ui.busy(), ui.displayed(), ui.alert()]).toEqual([false, '暂时无法读取', 'offline'])
  expect(ui.facts()).toEqual(['暂时无法读取', '暂时无法读取'])
  expect(ui.text()).toContain('暂时无法读取账号出口')
  expect(ui.text()).not.toContain('导入账号后')
  const retry = Promise.withResolvers<ProxyStatus>()
  ui.read.mockReturnValueOnce(retry.promise)
  const pending = ui.localRefresh()
  await nextTick()
  expect(ui.alert()).toBeUndefined()
  retry.resolve({ ...status, global_proxy: '' })
  expect(await pending).toBe(true)
  await nextTick()
  expect([ui.displayed(), ui.facts()]).toEqual(['直连', ['—', '未提供状态']])
  expect(ui.text()).toContain('导入账号后')
})

test('explicitly unavailable and omitted availability differ on refresh', async () => {
  const ui = await form(Promise.resolve({ ...shared, bridge: { ...shared.bridge, available: false } }))
  expect(ui.facts()).toEqual(['local-only', '不可用'])
  ui.read.mockResolvedValueOnce(status)
  expect(await refreshCurrentPage()).toBe(true)
  await nextTick()
  expect(ui.facts()).toEqual(['—', '未提供状态'])
})

test.each([null, {}, { ...status, global_proxy: null }, { ...status, signer: [] }, { ...status, accounts: null },
  { ...status, accounts: [null] }, { ...status, accounts: [{ ...shared.accounts[0], source: 'other' }] },
  { ...status, bridge: { available: 'false' } }, { ...status, bridge: { available: true, instances: null } },
])('an invalid status cannot replace a good read: %j', async invalid => {
  const ui = await form(Promise.resolve(shared))
  ui.read.mockResolvedValueOnce(invalid as ProxyStatus)
  expect(await refreshCurrentPage()).toBe(false)
  await nextTick()
  expect(ui.alert()).toContain('数据不完整')
  expect(ui.displayed()).toBe(a)
  expect(ui.summary()).toBe('上次读取：2 个账号，1 个出口')
  expect(ui.text()).toContain('刷新失败')
})

test('revisit only restores primitive overview facts; an older failure or delayed response cannot replace them', async () => {
  const slot: ProxyOverviewSlot = {}
  const ui = await form(Promise.resolve(shared), slot)
  const older = Promise.withResolvers<ProxyStatus>()
  ui.read.mockReturnValueOnce(older.promise)
  const refreshing = refreshCurrentPage()
  await nextTick()
  expect(ui.displayed()).toBe(a)
  expect(ui.text()).toContain('正在更新')
  unmount?.()
  expect(slot.last).toEqual({
    session: getTokenGeneration(), readAt: expect.any(Number), configured: true, bridge: true, accounts: 2, exits: 1,
  })
  const snapshot = slot.last
  const held = Promise.withResolvers<ProxyStatus>()
  const next = await form(held.promise, slot)
  expect([next.displayed(), next.summary()]).toEqual(['已配置代理', '上次读取：2 个账号，1 个出口'])
  expect(next.text()).not.toContain(a)
  expect(next.text()).not.toContain('local-only')
  expect(next.hasRows()).toBe(false)
  held.reject(new Error('retry later'))
  await held.promise.catch(() => {}); await nextTick()
  expect([next.alert(), next.displayed()]).toEqual(['retry later', '已配置代理'])
  unmount?.()
  older.resolve({ ...status, global_proxy: '' })
  expect(await refreshing).toBe(refreshSuperseded)
  expect(slot.last).toBe(snapshot)
  const latest = await form(Promise.resolve({ ...status, global_proxy: '' }), slot)
  expect([latest.displayed(), latest.summary(), latest.facts()]).toEqual(['直连', '按有效出口聚合', ['—', '未提供状态']])
  unmount?.()
  expect(slot.last).toMatchObject({ configured: false, accounts: 0, exits: 0, bridge: undefined })
})

test.each(['expired', 'clock reversal', 'new session'])('no previous overview after %s', async mode => {
  const slot: ProxyOverviewSlot = { last: {
    session: getTokenGeneration() + Number(mode === 'new session'),
    readAt: Date.now() + (mode === 'clock reversal' ? 60_000 : mode === 'expired' ? -120_000 : 0),
    configured: true, bridge: true, accounts: 2, exits: 1,
  } }
  const first = Promise.withResolvers<ProxyStatus>()
  const ui = await form(first.promise, slot)
  expect(slot.last).toBeUndefined()
  expect([ui.displayed(), ui.summary()]).toEqual(['正在读取…', '按有效出口聚合'])
  first.resolve(status); await first.promise; await nextTick()
  expect(ui.displayed()).toBe(a)
})

function navigation() {
  const previous = Object.getOwnPropertyDescriptor(globalThis, 'window')
  const route = shallowReactive({ name: 'proxies', fullPath: '/proxies', query: {} })
  const history = { state: { current: '/proxies', position: 1 } }
  const stops: number[] = []
  const viewport = Object.assign(new EventTarget(), {
    history, scrollY: 0, scrollTo({ top }: { top: number }) { this.scrollY = top; stops.push(top) },
  })
  Object.defineProperty(globalThis, 'window', { configurable: true, value: viewport })
  cleanup = () => {
    if (previous) Object.defineProperty(globalThis, 'window', previous)
    else Reflect.deleteProperty(globalThis, 'window')
  }
  const slot = { scroll: createHistoryReturns<number>(() => 0) }
  return {
    viewport, route, stops, slot,
    mount: (result = Promise.resolve<ProxyStatus>(shared)) => form(result, slot, route),
    async go(position: number, current = '/proxies', push = false) {
      slot.scroll.commit(position, push ? history.state.position : position)
      history.state = { position, current }
      route.name = current === '/accounts' ? 'accounts' : 'proxies'
      route.fullPath = current
      route.query = {}
      if (route.name === 'accounts') unmount?.()
      await nextTick()
    },
  }
}

async function delayedReturn() {
  const nav = navigation()
  await nav.mount()
  nav.viewport.scrollY = 2191
  await nav.go(2, '/accounts', true)
  nav.viewport.scrollY = 0
  await nav.go(1)
  const pending = Promise.withResolvers<ProxyStatus>()
  const ui = await nav.mount(pending.promise)
  expect(ui.hasRows()).toBeFalse()
  expect(nav.stops).toEqual([])
  return { ...nav, ui, pending }
}

test('restore only after the validated rows render, never again on refresh', async () => {
  const { ui, pending, viewport } = await delayedReturn()
  const rendered: [number, boolean][] = []
  viewport.scrollTo = ({ top }) => { rendered.push([top, ui.hasRows()]) }
  pending.resolve(shared)
  await pending.promise; await nextTick()
  expect(rendered).toEqual([[2191, true]])
  expect(ui.read).not.toHaveBeenCalled()
  await refreshCurrentPage()
  await nextTick()
  expect(rendered).toHaveLength(1)
})

test.each(['wheel', 'pointerdown', 'touchstart', 'keydown', 'click', 'scroll', 'offset', 'session', 'path', 'position', 'failure', 'invalid'])(
  '%s invalidates a pending listing return before any later refresh', async mode => {
    const { ui, pending, viewport, stops } = await delayedReturn()
    try {
      if (mode === 'session') setToken('another-session')
      else if (mode === 'offset') viewport.scrollY = 49
      else if (mode === 'position') viewport.history.state.position++
      else if (mode === 'path') viewport.history.state.current = '/proxies?other'
      else if (mode === 'failure') pending.reject(new Error('offline'))
      else if (mode === 'invalid') pending.resolve({} as ProxyStatus)
      else {
        if (mode === 'scroll') viewport.scrollY = 22
        viewport.dispatchEvent(new Event(mode))
        viewport.scrollY = 0
      }
      pending.resolve(shared)
      await pending.promise.catch(() => {}); await nextTick()
      if (mode === 'failure' || mode === 'invalid') expect(ui.hasRows()).toBeFalse()
      await refreshCurrentPage(); await nextTick()
      expect(stops).toEqual([])
    } finally {
      if (mode === 'session') setToken('')
    }
  },
)

test('rapid Forward and Back retain the desired position; an abandoned result cannot scroll', async () => {
  const { go, mount, pending, stops } = await delayedReturn()
  await go(2, '/accounts')
  await go(1)
  const current = Promise.withResolvers<ProxyStatus>()
  await mount(current.promise)
  pending.resolve(shared)
  await pending.promise; await nextTick()
  expect(stops).toEqual([])
  current.resolve(shared)
  await current.promise; await nextTick()
  expect(stops).toEqual([2191])
})

test('identical URL jumps reuse the list without losing an edit or mixing positions', async () => {
  const nav = navigation()
  await nav.mount()
  nav.viewport.scrollY = 2020
  await nav.go(2, '/accounts', true)
  nav.viewport.scrollY = 0
  await nav.go(3, '/proxies', true)
  const ui = await nav.mount()
  await ui.edit(b)
  nav.viewport.scrollY = 420
  await nav.go(1)
  await nav.go(3)
  expect(nav.stops).toEqual([2020, 420])
  expect(ui.model()).toBe(b)
  expect(ui.read).not.toHaveBeenCalled()
  await nav.go(2, '/accounts')
  nav.viewport.scrollY = 0
  await nav.go(3, '/proxies', true)
  await nav.mount()
  expect(nav.stops).toEqual([2020, 420])
})

test('a fresh query keeps the current viewport, but a direct return to an unknown entry starts at zero', async () => {
  const nav = navigation()
  const ui = await nav.mount()
  nav.viewport.scrollY = 832
  await nav.go(2, '/proxies?draft', true)
  await nav.go(2, '/proxies?edited')
  expect(nav.stops).toEqual([])
  await nav.go(4)
  expect(nav.stops).toEqual([0])
  expect(ui.read).not.toHaveBeenCalled()
})
