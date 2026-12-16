import { afterEach, expect, mock, spyOn, test } from 'bun:test'
import { plugin } from 'bun'
import { createPinia } from 'pinia'
import { createRenderer, h, isVNode, nextTick, shallowReactive } from 'vue'
import { routeLocationKey, type RouteLocationNormalizedLoaded } from 'vue-router'
import { createHistoryReturns } from '../src/composables/historyEntry.ts'
import { compileScript, parse } from 'vue/compiler-sfc'
import { ApiError, getTokenGeneration, setToken } from '../src/api/client.ts'
import { proxyOverviewKey, type ProxyOverviewSlot, type ProxyPosition } from '../src/composables/proxyOverview.ts'
import { operationsApi, type ProxyStatus } from '../src/api/operations.ts'
import { useToastStore } from '../src/stores/toast.ts'
import { refreshCurrentPage, refreshSuperseded } from '../src/composables/usePageRefresh.ts'

// Mount the real page; stub the field boundary so raw controls and the composed model can vary independently.
plugin({ name: 'proxy-page-setup-test', setup(build) {
  build.onResolve({ filter: /\.vue$/ }, ({ importer, path }) =>
    importer.endsWith('/ProxiesView.vue') ? { path, namespace: 'proxy-page-child' } : undefined)
  build.onLoad({ filter: /.*/, namespace: 'proxy-page-child' }, ({ path }) => ({
    loader: 'object', exports: { default: { render() {
      if (path.endsWith('/SettingsCardHeader.vue')) return h('header', this.$slots.actions?.())
      return h(path.endsWith('/Button.vue') ? 'button' : 'proxy-field')
    } } },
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
  class Host extends EventTarget {
    constructor(readonly tag: string) { super() }
    scrollLeft = 0
    contains(node: Host | null): boolean { return node === this || !!node?.parent && this.contains(node.parent) }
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
  read.mockClear()
  if (initial) read.mockReturnValueOnce(initial)
  const app = renderer.createApp(Page)
  if (slot) app.provide(proxyOverviewKey, slot)
  if (route) app.provide(routeLocationKey, route as RouteLocationNormalizedLoaded)
  app.use(createPinia()); app.component('RouterLink', { render: () => h('a') })
  const page = app.mount(new Host('root'))
  unmount = () => { app.unmount(); unmount = undefined }
  await nextTick()
  const initialReads = read.mock.calls.length
  read.mockClear()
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
  const link = nodes.find(n => n.tag === 'a' && n.props.to === '/accounts')!
  // Ignore header refresh and form submit; the diagnostic buttons share a busy state.
  const diagnostics = () => nodes.filter(n => n.tag === 'button' && n.attached && n !== refresh && n !== button)
  return { read, edit, link, initialReads,
    test: (index = 0) => diagnostics()[index].fire('onClick', {}),
    groupTitles: () => nodes.filter(n => n.attached && n.tag === 'span' && n.props.title).map(n => n.props.title),
    groupButtons: () => diagnostics().slice(2).map(n => n.props.loading ? 'loading' : n.props.disabled ? 'disabled' : 'ready'),
    testBusy: () => diagnostics().some(n => n.props.loading),
    compose: () => form.fire('onCompositionstart', { target: input }), locked: () => !!(button.props.disabled || button.props.loading),
    model: () => field.props.modelValue, saving: () => button.props.loading,
    localRefresh: () => refresh.fire('onClick', {}), busy: () => refresh.props.loading,
    displayed: () => displayed.text, alert: () => nodes.find(n => n.parent && n.props.role === 'alert')?.text,
    facts: () => nodes.filter(n => n.attached && n.tag === 'dd').map(n => n.text.trim()),
    text: () => nodes.filter(n => n.attached).map(n => n.text).join(' '),
    renderCache: page.$.renderCache,
    headers: () => nodes.filter(n => n.attached && n.tag === 'th'),
    table: () => nodes.find(n => n.attached && n.props.role === 'region'),
    rowAction: () => diagnostics()[2],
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

test.each([false, true])('a rejected input leaves the current draft and skips the refresh (new edit: %p)', async changed => {
  const ui = await form()
  const write = Promise.withResolvers<{ note: string }>()
  spyOn(operationsApi, 'saveProxy').mockReturnValue(write.promise)
  const pending = ui.submit()
  if (changed) await ui.edit(b, 'https')
  write.reject(new ApiError(400, 'save rejected')); await pending; await nextTick()
  expect([ui.model(), ui.saving()]).toEqual([changed ? b : a, false])
  expect(ui.read).not.toHaveBeenCalled()
  expect(useToastStore().toasts.map(t => [t.type, t.message])).toEqual([['error', 'save rejected']])
})

const accepted = { note: 'saved' }
const updated = { ...status, global_proxy: b }

async function leaveDuringSave() {
  const slot: ProxyOverviewSlot = {}
  const first = await form(undefined, slot)
  const oldToasts = useToastStore()
  const receipt = Promise.withResolvers<typeof accepted>()
  const put = spyOn(operationsApi, 'saveProxy').mockReturnValueOnce(receipt.promise).mockResolvedValue(accepted)
  const done = first.submit()
  unmount?.()
  return { slot, first, oldToasts, receipt, put, done }
}

test.each(['saved', 'rejected', 'lost', 'invalid'])('the replacement waits, verifies once and keeps its own edit: %s', async mode => {
  const { slot, first, receipt, oldToasts, put, done } = await leaveDuringSave()
  const ui = await form(undefined, slot)
  await ui.edit(b)
  const check = Promise.withResolvers<ProxyStatus>()
  ui.read.mockReturnValueOnce(check.promise)
  expect([ui.initialReads, ui.locked(), ui.busy()]).toEqual([0, true, true])
  expect(await refreshCurrentPage()).toBe(refreshSuperseded)
  expect(await ui.localRefresh()).toBe(refreshSuperseded)
  await ui.submit()
  expect(ui.read).not.toHaveBeenCalled()
  if (mode === 'rejected') receipt.reject(new ApiError(400, 'invalid'))
  else if (mode === 'lost') receipt.reject(new Error('offline'))
  else receipt.resolve(mode === 'saved' ? accepted : { note: '' })
  await done; await nextTick()
  expect([ui.locked(), ui.busy(), ui.model()]).toEqual([true, true, b])
  expect(await refreshCurrentPage()).toBe(refreshSuperseded)
  await ui.submit()
  expect(ui.read).toHaveBeenCalledTimes(1)
  expect(put.mock.calls).toEqual([[a]])
  expect([oldToasts.toasts, useToastStore().toasts, first.model()]).toEqual([[], [], a])
  check.resolve(status); await check.promise; await nextTick()
  expect([ui.locked(), ui.displayed(), ui.model()]).toEqual([false, a, b])
  await ui.submit()
  expect(put.mock.calls).toEqual([[a], [b]])
})

test.each(['resolved', 'failed'])('no reads or notices in the gap between visits: %s', async mode => {
  const { slot, first, receipt, put, done, oldToasts } = await leaveDuringSave()
  if (mode === 'resolved') receipt.resolve(accepted)
  else receipt.reject(new Error('connection closed'))
  await done
  expect([first.read.mock.calls.length, oldToasts.toasts.length]).toEqual([0, 0])
  expect(Object.keys(slot.write!).sort()).toEqual(['phase', 'session'])
  expect(slot.write!.phase.value).toBe('verify')
  const check = Promise.withResolvers<ProxyStatus>()
  const ui = await form(check.promise, slot)
  await ui.submit()
  expect([ui.initialReads, ui.locked()]).toEqual([1, true])
  check.resolve(updated); await check.promise; await nextTick()
  expect([ui.locked(), ui.displayed(), ui.model()]).toEqual([false, b, a])
  expect(put.mock.calls).toEqual([[a]])
})

test.each(['failure', 'invalid', 'return'])('unverified save stays locked until a valid read (%s)', async mode => {
  const { slot, receipt, put, done } = await leaveDuringSave()
  const ui = await form(undefined, slot)
  await ui.edit(b)
  if (mode === 'invalid') ui.read.mockResolvedValueOnce({} as ProxyStatus)
  else ui.read.mockRejectedValueOnce(new Error('offline'))
  receipt.resolve(accepted); await done; await nextTick(); await nextTick()
  expect([ui.locked(), ui.busy(), ui.saving(), ui.model()]).toEqual([true, false, false, b])
  expect(ui.alert()).toContain('刷新')
  await ui.submit()
  expect(ui.read).toHaveBeenCalledTimes(1)
  const check = Promise.withResolvers<ProxyStatus>()
  let here = ui
  if (mode === 'return') {
    unmount?.()
    here = await form(check.promise, slot)
    expect(here.initialReads).toBe(1)
  } else {
    ui.read.mockReturnValueOnce(check.promise)
    if (mode === 'invalid') void ui.localRefresh()
    else void refreshCurrentPage()
    await nextTick()
    expect(ui.read).toHaveBeenCalledTimes(2)
  }
  await here.submit()
  expect([here.locked(), here.busy()]).toEqual([true, true])
  check.resolve(status); await check.promise; await nextTick()
  expect([here.locked(), here.alert(), here.model()]).toEqual([false, undefined, mode === 'return' ? a : b])
  expect(put.mock.calls).toEqual([[a]])
})

test.each([true, false])('leaving during verification transfers only the lock, not the read (older first: %p)', async oldFirst => {
  const slot: ProxyOverviewSlot = {}
  const first = await form(undefined, slot)
  const put = spyOn(operationsApi, 'saveProxy').mockResolvedValue(accepted)
  const old = Promise.withResolvers<ProxyStatus>()
  first.read.mockReturnValueOnce(old.promise)
  const done = first.submit()
  await nextTick()
  expect(first.read).toHaveBeenCalledTimes(1)
  unmount?.()
  const latest = Promise.withResolvers<ProxyStatus>()
  const ui = await form(latest.promise, slot)
  if (oldFirst) { old.resolve(status); await done; await nextTick() }
  expect([ui.locked(), ui.initialReads]).toEqual([true, 1])
  await ui.submit()
  latest.resolve(updated); await latest.promise; await nextTick()
  if (!oldFirst) { old.reject(new Error('stale')); await done; await nextTick() }
  expect([ui.displayed(), ui.locked(), ui.alert()]).toEqual([b, false, undefined])
  expect(put.mock.calls).toEqual([[a]])
})

test.each(['lost', 'timeout', 'invalid', 'empty', 'failed receipt'])('same page keeps the draft and verifies an uncertain write: %s', async mode => {
  const ui = await form()
  const put = spyOn(operationsApi, 'saveProxy')
  if (mode === 'invalid') put.mockResolvedValueOnce({} as typeof accepted)
  else if (mode === 'failed receipt') put.mockResolvedValueOnce({ note: 'not saved', ok: false })
  else if (mode === 'empty') put.mockResolvedValueOnce({ note: ' ' })
  else put.mockRejectedValueOnce(mode === 'timeout' ? new ApiError(0, 'late') : new TypeError('network'))
  ui.read.mockResolvedValueOnce(updated)
  await ui.submit(); await nextTick()
  expect([ui.displayed(), ui.locked(), ui.model()]).toEqual([b, false, a])
  expect(useToastStore().toasts.map(t => t.type)).toEqual(['error'])
  expect(put.mock.calls).toEqual([[a]])
  expect(ui.read).toHaveBeenCalledTimes(1)
})

test('leaving the page aborts the status fetch, even after the headers arrived', async () => {
  const ui = await form()
  ui.read.mockRestore()
  const body = Promise.withResolvers<string>()
  const text = mock(() => body.promise)
  const fetch = spyOn(globalThis, 'fetch').mockResolvedValue({ ok: true, status: 200, text } as Response)
  const refresh = refreshCurrentPage()
  await nextTick()
  unmount?.()
  body.resolve(JSON.stringify(updated))
  expect(await refresh).toBe(refreshSuperseded)
  expect(text).toHaveBeenCalledTimes(1)
  expect(fetch.mock.calls[0][0]).toBe('/api/proxies')
  expect(fetch.mock.calls[0][1]?.signal?.aborted).toBe(true)
})

test('replacing a status read aborts it without retiring its successor', async () => {
  const ui = await form()
  const first = Promise.withResolvers<ProxyStatus>()
  const second = Promise.withResolvers<ProxyStatus>()
  ui.read.mockReturnValueOnce(first.promise).mockReturnValueOnce(second.promise)
  const refresh = refreshCurrentPage()
  const latest = ui.localRefresh()
  first.reject(new Error('stale error'))
  expect(await refresh).toBe(refreshSuperseded)
  expect(ui.busy()).toBe(true)
  expect(ui.alert()).toBeUndefined()
  second.resolve(updated)
  expect(await latest).toBe(true)
  await nextTick()
  expect([ui.displayed(), ui.busy()]).toEqual([b, false])
  expect(ui.read.mock.calls.map(([signal]) => signal?.aborted)).toEqual([true, false])
})

test('a second synchronous submit, an overlapping read and stale controls cannot bypass the lock', async () => {
  const ui = await form()
  const hold = Promise.withResolvers<typeof accepted>()
  const put = spyOn(operationsApi, 'saveProxy').mockReturnValueOnce(hold.promise).mockResolvedValue(accepted)
  const old = Promise.withResolvers<ProxyStatus>()
  ui.read.mockReturnValueOnce(old.promise)
  const refresh = refreshCurrentPage()
  const saved = ui.submit()
  await ui.submit()
  expect(ui.read.mock.calls[0][0]?.aborted).toBe(true)
  old.resolve(updated)
  expect(await refresh).toBe(refreshSuperseded)
  expect([ui.displayed(), ui.locked()]).toEqual([a, true])
  hold.resolve(accepted); await saved
  unmount?.()
  await ui.submit()
  expect(put.mock.calls).toEqual([[a]])
})

test('only the last return verifies after repeated navigation during a write', async () => {
  const { slot, receipt, done, put } = await leaveDuringSave()
  for (let i = 0; i < 4; i++) {
    const closed = await form(undefined, slot)
    expect([closed.locked(), closed.initialReads]).toEqual([true, 0])
    unmount?.()
  }
  const ui = await form(undefined, slot)
  await ui.edit(b)
  receipt.resolve(accepted); await done; await nextTick(); await nextTick()
  expect([ui.read.mock.calls.length, ui.locked(), ui.model(), ui.displayed()]).toEqual([1, false, b, a])
  expect(put.mock.calls).toEqual([[a]])
})

test('rejected input does not strand a first read invalidated by the submission', async () => {
  const first = Promise.withResolvers<ProxyStatus>()
  const ui = await form(first.promise)
  spyOn(operationsApi, 'saveProxy').mockRejectedValueOnce(new ApiError(400, 'rejected'))
  ui.read.mockResolvedValueOnce(updated)
  await ui.submit()
  first.resolve(status); await first.promise; await nextTick()
  expect([ui.read.mock.calls.length, ui.locked(), ui.busy(), ui.model(), ui.displayed()]).toEqual([1, false, false, a, b])
})

test.each(['success', 'failure'])('a late %s cannot notify, fetch or release a new session’s write', async mode => {
  const { slot, receipt, oldToasts, done, put } = await leaveDuringSave()
  setToken('next-session')
  try {
    const ui = await form(undefined, slot)
    expect([ui.locked(), ui.initialReads]).toEqual([false, 1])
    await ui.edit(b)
    const next = Promise.withResolvers<typeof accepted>()
    put.mockReturnValueOnce(next.promise)
    const saving = ui.submit()
    if (mode === 'success') receipt.resolve(accepted)
    else receipt.reject(new Error('not current'))
    await done; await nextTick()
    expect([ui.locked(), ui.model(), ui.read.mock.calls.length, oldToasts.toasts.length]).toEqual([true, b, 0, 0])
    next.resolve(accepted); await saving; await nextTick()
    expect([ui.locked(), ui.model(), ui.read.mock.calls.length]).toEqual([false, '', 1])
    expect(put.mock.calls).toEqual([[a], [b]])
  } finally { setToken('') }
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

test('a confirmed empty pool releases the old route table; late rows cannot restore it', async () => {
  const ui = await form(Promise.resolve(shared))
  const table = ui.table()!
  expect(table).toBeDefined()
  const late = Promise.withResolvers<ProxyStatus>()
  ui.read.mockReturnValueOnce(late.promise).mockResolvedValueOnce(status)
  const pending = ui.localRefresh()
  await nextTick()
  expect(ui.table()).toBe(table)
  expect(await refreshCurrentPage()).toBe(true)
  late.resolve(shared)
  expect(await pending).toBe(refreshSuperseded)
  await nextTick()
  expect(ui.table()).toBeUndefined()
  expect(ui.text()).toContain('导入账号后')

  // Even after removal, a cached static header can hold a descendant's el
  // in production. Development builds can clone the header before mounting.
  function retainsTable(value: unknown): boolean {
    if (Array.isArray(value)) return value.some(retainsTable)
    if (!isVNode(value)) return false
    return value.type === 'thead' || table.contains(value.el) || retainsTable(value.children)
  }
  expect(ui.renderCache.some(retainsTable)).toBe(false)

  ui.read.mockResolvedValueOnce({ ...shared, accounts: [shared.accounts[1]] })
  expect(await refreshCurrentPage()).toBe(true)
  await nextTick()
  expect(ui.table()).not.toBe(table)
  expect(ui.headers().map(h => h.text.trim())).toEqual(['有效出口', '来源', '共用账号', '诊断'])
  expect(ui.headers().every(h => h.props.scope === 'col')).toBe(true)
  expect(ui.groupTitles()).toEqual(['example-second（启用）'])
})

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
  const previousDocument = Object.getOwnPropertyDescriptor(globalThis, 'document')
  const route = shallowReactive({ name: 'proxies', fullPath: '/proxies', query: {} })
  const history = { state: { current: '/proxies', position: 1 } }
  const stops: number[] = []
  const viewport = Object.assign(new EventTarget(), {
    history, scrollY: 0, scrollTo({ top }: { top: number }) { this.scrollY = top; stops.push(top) },
  })
  const body = {}
  const doc = { body, activeElement: body, hidden: false, elementFromPoint: () => hit }
  let hit: object | null = null
  Object.defineProperty(globalThis, 'document', { configurable: true, value: doc })
  Object.defineProperty(globalThis, 'window', { configurable: true, value: viewport })
  cleanup = () => {
    if (previous) Object.defineProperty(globalThis, 'window', previous)
    else Reflect.deleteProperty(globalThis, 'window')
    if (previousDocument) Object.defineProperty(globalThis, 'document', previousDocument)
    else Reflect.deleteProperty(globalThis, 'document')
  }
  const slot = { scroll: createHistoryReturns<ProxyPosition>(() => 0) }
  const focused: number[] = []
  async function mount(result = Promise.resolve<ProxyStatus>(shared)) {
    const ui = await form(result, slot, route)
    const el = ui.link
    const icon = {}
    hit = icon
    Object.assign(el, {
      getBoundingClientRect: () => ({ left: 20, top: 200, width: 100, height: 36 }),
      contains: (other: object) => other === icon || other === el,
      focus(options: FocusOptions) {
        expect(options).toEqual({ preventScroll: true })
        focused.push(viewport.scrollY)
        doc.activeElement = el
        viewport.dispatchEvent(new Event('focusin'))
      },
      blur() {
        doc.activeElement = body
        if (el.props.onBlur) el.fire('onBlur', {})
      },
    })
    return { ...ui, activate(params: object = {}) {
      doc.activeElement = el
      if (el.props.onClickCapture) el.fire('onClickCapture', {
        currentTarget: el, isTrusted: true, button: 0, detail: 0, ...params,
      })
    } }
  }
  return {
    viewport, route, stops, slot, doc, focused, mount, cover: () => { hit = {} },
    async go(position: number, current = '/proxies', push = false) {
      slot.scroll.commit(position, push ? history.state.position : position)
      history.state = { position, current }
      route.name = current === '/accounts' ? 'accounts' : 'proxies'
      route.fullPath = current
      route.query = {}
      if (route.name === 'accounts') {
        unmount?.()
        doc.activeElement = body
      }
      await nextTick()
    },
  }
}

async function delayedReturn(left = 0, top = 2191) {
  const nav = navigation()
  const first = await nav.mount()
  first.table()!.scrollLeft = left
  nav.viewport.scrollY = top
  await nav.go(2, '/accounts', true)
  nav.viewport.scrollY = 0
  await nav.go(1)
  const pending = Promise.withResolvers<ProxyStatus>()
  const ui = await nav.mount(pending.promise)
  expect(ui.hasRows()).toBeFalse()
  expect(nav.stops).toEqual([])
  return { ...nav, ui, pending }
}

test.each([[0, 92], [2191, -52]])('restore top %i and signed table offset %i only once', async (top, left) => {
  const { ui, pending, viewport } = await delayedReturn(left, top)
  pending.resolve(shared)
  await pending.promise; await nextTick()
  const table = ui.table()!
  expect([viewport.scrollY, table.scrollLeft]).toEqual([top, left])
  table.scrollLeft = 23
  ui.read.mockResolvedValueOnce(shared)
  await refreshCurrentPage(); await nextTick()
  expect(ui.table()?.scrollLeft).toBe(23)
  expect(ui.read).toHaveBeenCalledTimes(1)
})

test.each(['main', 'navigation', 'blur'])('pending table return after %s focus', async mode => {
  const { ui, pending, doc, viewport } = await delayedReturn(92)
  doc.activeElement = { closest: (tag: string) => tag === 'main' && mode === 'main' }
  viewport.dispatchEvent(new Event(mode === 'blur' ? 'blur' : 'focusin'))
  doc.activeElement = doc.body
  pending.resolve(shared)
  await pending.promise; await nextTick()
  expect([viewport.scrollY, ui.table()?.scrollLeft]).toEqual(mode === 'navigation' ? [2191, 92] : [0, 0])
})

test('an empty result consumes both offsets; no delayed pan when routes appear', async () => {
  const { ui, pending } = await delayedReturn(92)
  pending.resolve(status)
  await pending.promise; await nextTick()
  expect(ui.table()).toBeUndefined()
  ui.read.mockResolvedValueOnce(shared)
  await refreshCurrentPage(); await nextTick()
  expect(ui.table()?.scrollLeft).toBe(0)
})

test('a rapid traversal preserves a pending horizontal-only return, not the empty placeholder', async () => {
  const { go, mount, pending } = await delayedReturn(91, 0)
  await go(2, '/accounts')
  await go(1)
  const ui = await mount()
  pending.resolve(shared)
  await pending.promise; await nextTick()
  expect(ui.table()?.scrollLeft).toBe(91)
  expect(ui.read).not.toHaveBeenCalled()
})

async function secondListing(left: number) {
  const nav = navigation()
  const first = await nav.mount()
  first.table()!.scrollLeft = left
  nav.viewport.scrollY = 1320
  await nav.go(2, '/accounts', true)
  nav.viewport.scrollY = 0
  await nav.go(3, '/proxies', true)
  const ui = await nav.mount()
  const table = ui.table()!
  table.scrollLeft = 38
  return { ...nav, ui, table }
}

test.each([0, 92])('same URL traversals keep each table offset (%i) without another read', async left => {
  const { go, ui, table } = await secondListing(left)
  await go(1)
  expect(table.scrollLeft).toBe(left)
  await go(3)
  expect(table.scrollLeft).toBe(38)
  expect(ui.read).not.toHaveBeenCalled()
})

test('a direct jump does not pan away from a focused diagnostic button', async () => {
  const { go, ui, doc, table } = await secondListing(0)
  doc.activeElement = ui.rowAction()
  await go(1)
  expect(table.scrollLeft).toBe(38)
  expect(doc.activeElement).toBe(ui.rowAction())
})

test.each(['unchanged', 'moved', 'back at zero'])('direct jump during refresh respects the reused table (%s)', async mode => {
  const { go, ui, viewport, table } = await secondListing(92)
  const result = Promise.withResolvers<ProxyStatus>()
  ui.read.mockReturnValueOnce(result.promise)
  const refresh = refreshCurrentPage()
  await go(1)
  expect(table.scrollLeft).toBe(0)
  if (mode !== 'unchanged') table.scrollLeft = 36
  if (mode === 'back at zero') {
    table.dispatchEvent(new Event('scroll'))
    table.scrollLeft = 0
  }
  result.resolve(shared)
  await refresh; await nextTick()
  expect([viewport.scrollY, table.scrollLeft]).toEqual(mode === 'unchanged' ? [1320, 92] : [0, mode === 'moved' ? 36 : 0])
  expect(ui.read).toHaveBeenCalledTimes(1)
})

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

async function keyboardReturn(top = 0) {
  const nav = navigation()
  const from = await nav.mount()
  nav.viewport.scrollY = top
  from.activate()
  await nav.go(2, '/accounts', true)
  nav.viewport.scrollY = 0
  await nav.go(1)
  const result = Promise.withResolvers<ProxyStatus>()
  const ui = await nav.mount(result.promise)
  expect(nav.focused).toEqual([])
  return { ...nav, result, ui }
}

test.each([0, 317])('return focus once after rendering and scrolling to %i', async top => {
  const { doc, focused, result, ui } = await keyboardReturn(top)
  result.resolve(shared)
  await result.promise; await nextTick()
  expect(doc.activeElement).toBe(ui.link)
  expect(focused).toEqual([top])
  expect(ui.initialReads).toBe(1)
  await refreshCurrentPage(); await nextTick()
  expect(focused).toEqual([top])
})

test.each(['wheel', 'keydown', 'pointerdown', 'touchstart', 'click', 'input', 'focusin', 'blur',
  'scroll', 'session', 'path', 'position', 'covered', 'hidden', 'focused', 'failure', 'invalid'])(
  '%s disarms a pending keyboard return, including the next refresh', async mode => {
    const { doc, viewport, focused, cover, result, stops } = await keyboardReturn(81)
    try {
      if (mode === 'session') setToken('new')
      else if (mode === 'path') viewport.history.state.current += '?other'
      else if (mode === 'position') viewport.history.state.position++
      else if (mode === 'covered') cover()
      else if (mode === 'hidden') doc.hidden = true
      else if (mode === 'focused') doc.activeElement = {}
      else if (mode === 'failure') result.reject(new Error('failed'))
      else if (mode === 'invalid') result.resolve({} as ProxyStatus)
      else {
        if (mode === 'scroll') viewport.scrollY = 20
        viewport.dispatchEvent(new Event(mode))
        viewport.scrollY = 0
      }
      result.resolve(shared)
      await result.promise.catch(() => {}); await nextTick()
      doc.activeElement = doc.body
      await refreshCurrentPage(); await nextTick()
      expect(focused).toEqual([])
      if (!['covered', 'hidden', 'focused'].includes(mode)) expect(stops).toEqual([])
    } finally { if (mode === 'session') setToken('') }
  },
)

test.each(['pointer', 'script', 'modifier', 'middle', 'prevented', 'lost focus', 'not focused', 'just focused', 'traversal', 'covered', 'wrong entry'])(
  'do not arm a return for %s', async mode => {
    const nav = navigation()
    const ui = await nav.mount()
    if (mode === 'just focused') nav.doc.activeElement = ui.link
    else ui.activate({
      detail: mode === 'pointer' ? 1 : 0, button: mode === 'middle' ? 1 : 0,
      isTrusted: mode !== 'script', ctrlKey: mode === 'modifier', defaultPrevented: mode === 'prevented',
      currentTarget: mode === 'not focused' ? {} : ui.link,
    })
    if (mode === 'lost focus') nav.doc.activeElement = nav.doc.body
    if (mode === 'covered') nav.cover()
    await nav.go(mode === 'wrong entry' ? 4 : 2, '/accounts', mode !== 'traversal')
    await nav.go(1)
    await nav.mount()
    await nextTick()
    expect(nav.focused).toEqual([])
  },
)

test.each(['uninterrupted', 'focusin', 'new push'])('quick Forward keeps only the original visit (%s)', async mode => {
  const nav = await keyboardReturn()
  if (mode === 'focusin') nav.viewport.dispatchEvent(new Event('focusin'))
  await nav.go(2, '/accounts', mode === 'new push')
  await nav.go(1)
  const next = Promise.withResolvers<ProxyStatus>()
  await nav.mount(next.promise)
  nav.result.resolve(shared)
  await nav.result.promise; await nextTick()
  expect(nav.focused).toEqual([])
  next.resolve(shared)
  await next.promise; await nextTick()
  expect(nav.focused).toEqual(mode === 'uninterrupted' ? [0] : [])
})

test('same URL jump restores only the originating link, not the visit sharing its DOM', async () => {
  const nav = navigation()
  const first = await nav.mount()
  first.activate()
  await nav.go(2, '/accounts', true)
  await nav.go(3, '/proxies', true)
  const other = await nav.mount()
  await other.edit(b)
  await nav.go(1)
  expect(nav.doc.activeElement).toBe(other.link)
  await nav.go(3)
  expect(nav.doc.activeElement).toBe(nav.doc.body)
  await nav.go(1)
  expect(nav.focused).toEqual([0, 0])
  expect(other.read).not.toHaveBeenCalled()
  expect(other.model()).toBe(b)
})

type Diagnostic = Awaited<ReturnType<typeof operationsApi.testProxy>>
const report = (proxy: string): Diagnostic => ({
  proxy, effective_proxy: proxy, checks: [{ name: 'route', ok: true, elapsed_ms: 0.5 }],
})

test('editing the input does not rebuild exit titles; the next status owns names and diagnostic targets', async () => {
  let reads = 0
  const accounts = shared.accounts.map(item => ({
    ...item, get name() { reads++; return item.name },
  }))
  const ui = await form(Promise.resolve({ ...shared, accounts }))
  expect(ui.groupTitles()).toEqual(['example-first（启用）、example-second（启用）'])
  expect(reads).toBeGreaterThan(0)
  reads = 0
  for (const draft of [b, '', a]) await ui.edit(draft)
  expect(reads).toBe(0)
  expect(ui.read).not.toHaveBeenCalled()

  const changed = [{ ...shared.accounts[0], enabled: false, name: 'other' }, shared.accounts[1]]
  ui.read.mockResolvedValueOnce({ ...shared, accounts: changed })
  expect(await refreshCurrentPage()).toBe(true)
  expect(ui.groupTitles()).toEqual(['other（停用）、example-second（启用）'])
  const api = spyOn(operationsApi, 'testProxy').mockResolvedValueOnce(report(a))
  await ui.test(2)
  expect(api.mock.calls[0][0]).toEqual({ account_id: 'second' })
})

test.each([0, 1, 2, 3])('exit rows reflect diagnostic %i and its completion, even while editing', async index => {
  const accounts = [shared.accounts[0], { ...shared.accounts[1], proxy: b }]
  const ui = await form(Promise.resolve({ ...shared, accounts }))
  const check = Promise.withResolvers<Diagnostic>()
  spyOn(operationsApi, 'testProxy').mockReturnValueOnce(check.promise)
  const pending = ui.test(index)
  await nextTick()
  const busy = [2, 3].map(i => i === index ? 'loading' : 'disabled')
  expect(ui.groupButtons()).toEqual(busy)
  await ui.edit(b)
  const ready = ['ready', 'ready']
  expect(ui.groupButtons()).toEqual(index === 0 ? ready : busy)
  check.resolve(report(a))
  await pending; await nextTick()
  expect(ui.groupButtons()).toEqual(ready)
})

test.each([true, false])('editing the tested draft releases the button; only its replacement owns the result (old first %p)', async oldFirst => {
  const ui = await form()
  const old = Promise.withResolvers<Diagnostic>(), next = Promise.withResolvers<Diagnostic>()
  const api = spyOn(operationsApi, 'testProxy').mockReturnValueOnce(old.promise).mockReturnValueOnce(next.promise)
  const first = ui.test()
  await ui.edit(a)
  expect(ui.testBusy()).toBe(true)
  void ui.test(1) // even a queued activation cannot start another diagnostic
  expect(api).toHaveBeenCalledTimes(1)
  expect(api.mock.calls[0][1]?.aborted).toBe(false)
  await ui.edit(b)
  expect([ui.testBusy(), api.mock.calls[0][1]?.aborted]).toEqual([false, true])
  const second = ui.test()
  await nextTick()
  expect(api.mock.calls.map(([body]) => body)).toEqual([{ proxy_url: a }, { proxy_url: b }])
  if (oldFirst) {
    old.reject(new Error('old')); await first
    expect([ui.testBusy(), api.mock.calls[1][1]?.aborted]).toEqual([true, false])
  }
  next.resolve(report(b)); await second
  if (!oldFirst) { old.resolve(report(a)); await first }
  await nextTick()
  expect([ui.testBusy(), ui.text().includes(b), useToastStore().toasts]).toEqual([false, true, []])
  await ui.edit(a)
  await ui.edit(b)
  expect(ui.text()).not.toContain(b)
})

test('composition cancels an unfinished input test before its value reaches v-model', async () => {
  const ui = await form()
  const old = Promise.withResolvers<Diagnostic>()
  const api = spyOn(operationsApi, 'testProxy').mockReturnValueOnce(old.promise)
  const first = ui.test()
  ui.compose()
  old.reject(new Error('old')); await first; await nextTick()
  expect([api.mock.calls[0][1]?.aborted, ui.testBusy(), useToastStore().toasts]).toEqual([true, false, []])
})

test.each([0, 1, 2])('leaving the page retires diagnostic %i independently of status reads', async index => {
  const row = { account_id: 'X', name: 'test', enabled: false, source: 'global', proxy: a }
  const ui = await form(Promise.resolve({ ...status, accounts: [row, { ...row, account_id: 'Y', enabled: true }] }))
  const old = Promise.withResolvers<Diagnostic>()
  const api = spyOn(operationsApi, 'testProxy').mockReturnValueOnce(old.promise)
  const first = ui.test(index)
  if (index) await ui.edit(b)
  await nextTick()
  expect([api.mock.calls[0][0], api.mock.calls[0][1]?.aborted, ui.testBusy()]).toEqual([
    [{ proxy_url: a }, {}, { account_id: 'Y' }][index], false, true,
  ])
  unmount?.()
  old.reject(new ApiError(503, 'old')); await first
  expect(api).toHaveBeenCalledTimes(1)
  expect(api.mock.calls[0][1]?.aborted).toBe(true)
  expect(useToastStore().toasts).toEqual([])
})

test.each(['success', 'failure'])('a diagnostic %s cannot notify or update another session', async mode => {
  const ui = await form()
  const old = Promise.withResolvers<Diagnostic>()
  const api = spyOn(operationsApi, 'testProxy').mockReturnValueOnce(old.promise)
  const first = ui.test()
  setToken('different')
  try {
    if (mode === 'success') old.resolve(report(b))
    else old.reject(new ApiError(503, 'old'))
    await first; await nextTick()
    await ui.test()
    expect(api).toHaveBeenCalledTimes(1)
    expect([ui.text().includes(b), useToastStore().toasts]).toEqual([false, []])
  } finally {
    setToken('')
  }
})

test('changing a draft does not orphan the page refresh or the pending global proxy write', async () => {
  const ui = await form()
  const hold = Promise.withResolvers<typeof accepted>(), statusRead = Promise.withResolvers<ProxyStatus>()
  const old = Promise.withResolvers<Diagnostic>()
  const api = spyOn(operationsApi, 'testProxy').mockReturnValueOnce(old.promise)
  const put = spyOn(operationsApi, 'saveProxy').mockReturnValueOnce(hold.promise)
  ui.read.mockReturnValueOnce(statusRead.promise)
  const refresh = refreshCurrentPage()
  const first = ui.test()
  await ui.edit(b)
  expect([api.mock.calls[0][1]?.aborted, ui.read.mock.calls[0][0]?.aborted]).toEqual([true, false])
  statusRead.resolve(status); await refresh
  const submit = ui.submit()
  await ui.edit(a)
  old.reject(new Error('old')); await first
  expect(ui.locked()).toBe(true)
  hold.resolve(accepted); await submit
  expect([put.mock.calls, ui.locked(), ui.model()]).toEqual([[[b]], false, a])
})

test.each([{}, { proxy: '', checks: [] }, { proxy: '', checks: [null] }, { ...report(a), ok: false },
  { ...report(a), checks: [{ name: 'X', elapsed_ms: 2, ok: 'false' }] },
])('an invalid diagnostic never replaces the page and can be retried (%j)', async invalid => {
  const ui = await form()
  spyOn(operationsApi, 'testProxy').mockResolvedValueOnce(invalid as Diagnostic).mockResolvedValueOnce(report(b))
  await ui.test(); await nextTick()
  expect([ui.testBusy(), useToastStore().toasts.map(t => t.message)]).toEqual([false, ['诊断结果不完整，请重试']])
  await ui.test(); await nextTick()
  expect(ui.text()).toContain(b)
})
