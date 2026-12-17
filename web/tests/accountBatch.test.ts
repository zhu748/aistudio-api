import { afterEach, expect, mock, spyOn, test } from 'bun:test'
import { plugin } from 'bun'
import { createPinia, disposePinia } from 'pinia'
import { createRenderer, defineComponent, h, nextTick, proxyRefs, reactive, watch } from 'vue'
import { createMemoryHistory, createRouter, type Router } from 'vue-router'
import { compileScript, parse } from 'vue/compiler-sfc'
import { accountsApi } from '../src/api/accounts.ts'
import { ApiError, getToken, setToken } from '../src/api/client.ts'
import { systemApi } from '../src/api/system.ts'
import { useToastStore } from '../src/stores/toast.ts'

// Real table, filters and Pinia actions, with only child views and network calls stubbed.
plugin({ name: 'account-batch', setup(build) {
  build.onLoad({ filter: /.*/, namespace: 'account-batch' }, async () => {
    const path = `${import.meta.dir}/../src/components/accounts/AccountTable.vue`
    const { descriptor } = parse(await Bun.file(path).text(), { filename: path })
    return { contents: compileScript(descriptor, { id: 'batch' }).content, loader: 'ts' }
  })
  build.onResolve({ filter: /.*/ }, ({ path, importer }) => {
    if (importer !== 'account-batch:Table') return
    if (path.endsWith('.vue')) return { path, namespace: 'batch-child' }
    if (path.startsWith('./')) return { path: `${import.meta.dir}/../src/components/accounts/${path.slice(2)}` }
  })
  build.onLoad({ filter: /.*/, namespace: 'batch-child' }, () => ({ contents: 'export default {}', loader: 'js' }))
} })
const { default: Table } = await import('account-batch:Table')
const row = (i: number) => ({
  id: String(i), name: 'Test ' + i, email: null, auth_user: String(i % 2), cookie_id: 'pair' + Math.floor(i / 2),
  created_at: '', group: 'A', enabled: i % 2 === 1, requests: 0,
  delete_revision: i.toString(16).padStart(32, '0'), verification_required: false,
})
const receipt = (r: ReturnType<typeof row>, enabled: boolean) => ({ ok: true, id: r.id, revision: r.delete_revision, enabled })
function directoryRouter() {
  const history = createMemoryHistory()
  history.replace('/accounts', { position: 1 })
  return createRouter({ history, routes: [
    { name: 'accounts', path: '/accounts', component: {} },
    { name: 'requests', path: '/requests', component: {} },
  ] })
}
function mount(n = 4, router = directoryRouter()) {
  const props = reactive({ accounts: Array.from({ length: n }, (_, i) => row(i)), activeId: '' })
  let ui!: ReturnType<typeof Table.setup>
  let firstCollapsed: string[] | undefined
  const pinia = createPinia()
  const renderer = createRenderer<object, object>({
    createElement: () => ({}), createText: () => ({}), createComment: () => ({}),
    insert() {}, remove() {}, setText() {}, setElementText() {}, patchProp() {},
    parentNode: () => null, nextSibling: () => null,
  })
  const app = renderer.createApp(defineComponent({ setup() {
    ui = proxyRefs(Table.setup(props, { expose() {}, emit() {} }))
    return () => {
      firstCollapsed ??= [...ui.collapsedCookieIds]
      return h('i')
    }
  } })).use(pinia).use(router)
  app.mount({})
  ui.accountsStore.listReady = true
  const writes = spyOn(accountsApi, 'toggle').mockImplementation(async (target, enabled) => receipt(row(+target.id), enabled))
  const probes = spyOn(accountsApi, 'detectEmail').mockImplementation(async id => row(+id))
  const refresh = spyOn(accountsApi, 'list').mockResolvedValue([])
  spyOn(accountsApi, 'getActive').mockResolvedValue(null)
  spyOn(systemApi, 'getRotation').mockResolvedValue({ enabled: true, mode: '', accounts: {} })
  ui.toggleBatchMode()
  return {
    ui, props, firstCollapsed, writes, probes, refresh, toast: useToastStore(pinia), ids: () => [...ui.selectedIds.keys()],
    stop() { app.unmount(); disposePinia(pinia) },
  }
}

afterEach(() => mock.restore())

async function visits(n = 4) {
  const router = directoryRouter()
  await router.push({ path: '/accounts', state: { position: 1 } })
  await router.push({ path: '/requests', state: { position: 2 } })
  await router.push({ path: '/accounts', state: { position: 3 } })
  return { router, ...mount(n, router) }
}
function jump(router: Router, delta: number) {
  return new Promise<void>(resolve => {
    const off = router.afterEach(() => { off(); resolve() })
    router.go(delta)
  })
}

// Exercise the table's actual route hooks and preview owner without submitting an action.
const members = (name: string) => ({ revision: 'a'.repeat(64), members: [{ id: '0', name }] })

test.each(['ready', 'late result', 'late error'])('a group preview stays in its own directory visit: %s', async stage => {
  const { ui, router, toast, refresh, stop } = await visits()
  const preview = spyOn(accountsApi, 'previewCookieGroup').mockResolvedValue(members('current'))
  try {
    ui.searchKeyword = 'Test 0'
    for (const delta of [-2, 2]) {
      const owner = ui.groupPreviewOwner
      let finish!: () => void
      if (stage !== 'ready') preview.mockReturnValueOnce(new Promise((resolve, reject) => {
        finish = () => stage === 'late result' ? resolve(members('old')) : reject(new Error('abandoned'))
      }))
      const old = ui.previewGroupDelete('pair0')
      const signal = preview.mock.calls.at(-1)![1]!
      if (stage === 'ready') await old
      expect(!!ui.groupDelete.preview).toBe(stage === 'ready')
      await jump(router, delta)
      expect(router.currentRoute.value.fullPath).toBe('/accounts')
      expect(ui.groupDelete).toBeNull()
      expect(ui.groupPreviewOwner).not.toBe(owner)
      expect(signal.aborted).toBe(stage !== 'ready')
      expect(ui.searchKeyword).toBe('Test 0')
      await ui.previewGroupDelete('pair0')
      if (stage !== 'ready') finish()
      await old
      expect(ui.groupDelete.preview).toEqual(members('current'))
      ui.cancelGroupDelete()
    }
    expect(preview).toHaveBeenCalledTimes(4)
    expect(toast.toasts).toHaveLength(0)
    expect(refresh).not.toHaveBeenCalled()
  } finally { stop() }
})

test('a filter, same-entry replacement or rejected navigation keeps the current group read and focus owner', async () => {
  const { ui, router, stop } = await visits()
  let finish!: () => void
  const preview = spyOn(accountsApi, 'previewCookieGroup').mockReturnValueOnce(new Promise(resolve => {
    finish = () => resolve(members('current'))
  }))
  try {
    const owner = ui.groupPreviewOwner
    const pending = ui.previewGroupDelete('pair0')
    const target = ui.groupDelete
    ui.searchKeyword = 'Test 3'
    await router.replace({ path: '/accounts', query: { q: 'new' }, state: { position: 3 } })
    expect(ui.groupDelete).toBe(target)
    const removeGuard = router.beforeEach(() => false)
    await jump(router, -2)
    removeGuard()
    expect(router.options.history.state.position).toBe(3)
    expect(ui.groupDelete).toBe(target)
    expect(preview.mock.calls[0]![1]!.aborted).toBe(false)
    finish()
    await pending
    expect(ui.groupDelete.preview).toEqual(members('current'))
    await router.replace({ path: '/accounts', state: { position: 3 } })
    expect(ui.groupPreviewOwner).toBe(owner)
    expect(ui.groupDelete.preview).toEqual(members('current'))
    expect(preview).toHaveBeenCalledTimes(1)
  } finally { stop() }
})

test.each(['empty', 'checked', 'enable', 'disable', 'probe'])('direct jump between identical directory URLs drops batch state: %s', async mode => {
  const { ui, router, ids, writes, probes, refresh, stop } = await visits()
  try {
    ui.searchKeyword = 'Test 3'
    for (const delta of [-2, 2]) {
      if (delta === 2) ui.toggleBatchMode()
      if (mode !== 'empty') ui.selectVisible()
      if (mode !== 'checked' && mode !== 'empty') ui.previewBatch(mode)
      expect(ids()).toEqual(mode === 'empty' ? [] : ['3'])
      await jump(router, delta)
      expect(router.currentRoute.value.fullPath).toBe('/accounts')
      expect(ui.searchKeyword).toBe('Test 3')
      expect(ui.batchMode).toBe(false)
      expect(ui.batchPreview).toBeUndefined()
      expect(ids()).toEqual([])
      await ui.confirmBatch()
      for (const call of [writes, probes, refresh]) expect(call).not.toHaveBeenCalled()
    }
  } finally { stop() }
})

test.each(['abort', 'commit'])('a pending traversal cannot confirm from the old entry: %s', async outcome => {
  const abort = outcome === 'abort'
  const { ui, router, writes, stop } = await visits()
  try {
    ui.toggleSelected('0')
    ui.previewBatch('enable')
    const preview = ui.batchPreview
    router.beforeEach(() => !abort)
    const done = jump(router, -2)
    expect(router.options.history.state.position).toBe(1)
    await ui.confirmBatch()
    await done
    expect(writes).not.toHaveBeenCalled()
    expect(ui.batchPreview).toBe(abort ? preview : undefined)
    if (abort) {
      expect(router.options.history.state.position).toBe(3)
      await ui.confirmBatch()
      expect(writes).toHaveBeenCalledTimes(1)
    }
  } finally { stop() }
})

test.each([{}, { position: '3' }, { position: 1.5 }])('unknown history entry cannot authorize a batch: %j', async state => {
  const router = directoryRouter()
  await router.push({ path: '/accounts', state })
  const { ui, writes, probes, refresh, toast, stop } = mount(4, router)
  try {
    ui.selectVisible()
    ui.previewBatch('enable')
    await ui.confirmBatch()
    expect(toast.toasts.at(-1)?.message).toContain('未执行批量操作')
    for (const call of [writes, probes, refresh]) expect(call).not.toHaveBeenCalled()
  } finally { stop() }
})

test('a query replacement in the same entry retains the current preview and checks', async () => {
  const { ui, router, writes, stop } = await visits()
  try {
    ui.toggleSelected('1')
    ui.previewBatch('disable')
    const preview = ui.batchPreview
    await router.replace({ path: '/accounts', query: { q: 'new' }, state: { position: 3 } })
    expect(ui.batchPreview).toBe(preview)
    expect(ui.batchChanged).toBe(false)
    await ui.confirmBatch()
    expect(writes).toHaveBeenCalledTimes(1)
  } finally { stop() }
})

test('a confirmed batch survives a round trip without adopting new checks or clearing them on completion', async () => {
  const { router, ui, ids, writes, refresh, stop } = await visits(6)
  let release!: (r: ReturnType<typeof receipt>) => void
  writes.mockReturnValueOnce(new Promise(resolve => { release = resolve }))
  try {
    ui.selectVisible()
    ui.previewBatch('enable')
    const pending = ui.confirmBatch()
    expect(writes).toHaveBeenCalledTimes(4)
    await jump(router, -2)
    await jump(router, 2)
    ui.toggleBatchMode()
    expect(ui.batchMode).toBe(false)
    expect(ui.accountsStore.batchAction).toBe('enable')
    expect(ids()).toEqual([])
    // Start a new selection as soon as the store unlocks, before the old continuation runs.
    const off = watch(() => ui.accountsStore.batchAction, () => {
      ui.toggleBatchMode()
      ui.toggleSelected('0')
    }, { flush: 'sync' })
    release(receipt(row(0), true))
    await pending
    off()
    expect(writes.mock.calls.map(([member]) => member.id)).toEqual(['0', '1', '2', '3', '4', '5'])
    expect(refresh).toHaveBeenCalledTimes(1)
    expect(ids()).toEqual(['0'])
  } finally { stop() }
})

test.each([
  { raw: '["pair1","other","pair1",false,null]', folded: ['pair1', 'other'] },
  { raw: '{', folded: [] },
  { raw: '{"pair1":true}', folded: [] },
  { raw: null, folded: [] },
  { raw: 'blocked', folded: [] },
])('the first render and select-all agree on stored folds: $raw', ({ raw, folded }) => {
  const key = 'aistudio_collapsed_cookie_ids'
  const previous = Object.getOwnPropertyDescriptor(globalThis, 'localStorage')
  const getItem = mock((name: string) => {
    if (raw === 'blocked') throw new Error('storage unavailable')
    return name === key ? raw : null
  })
  const setItem = mock(() => {
    if (raw === 'blocked') throw new Error('storage unavailable')
  })
  Object.defineProperty(globalThis, 'localStorage', { configurable: true, value: { getItem, setItem } })
  try {
    const { ui, firstCollapsed, ids, stop } = mount()
    try {
      expect(firstCollapsed).toEqual(folded)
      ui.selectVisible()
      expect(ids()).toEqual(folded.length ? ['0', '1'] : ['0', '1', '2', '3'])
      expect(getItem.mock.calls).toEqual([[key]])
      expect(setItem).not.toHaveBeenCalled()
      ui.toggleCookieGroup('pair0')
      expect(setItem).toHaveBeenCalledWith(key, JSON.stringify([...folded, 'pair0']))
    } finally { stop() }
  } finally {
    if (previous) Object.defineProperty(globalThis, 'localStorage', previous)
    else Reflect.deleteProperty(globalThis, 'localStorage')
  }
})

test('collapse and expand affect only matching cookie groups; an empty result changes nothing', () => {
  const { ui, stop } = mount()
  try {
    ui.toggleCookieGroup('pair1')
    ui.searchKeyword = 'Test 0'
    ui.toggleAllGroups()
    expect(ui.isGroupCollapsed('pair1')).toBe(true)
    expect(ui.isGroupCollapsed('pair0')).toBe(true)
    ui.toggleAllGroups()
    expect(ui.isGroupCollapsed('pair0')).toBe(false)
    ui.searchKeyword = 'missing'
    ui.toggleAllGroups()
    expect([...ui.collapsedCookieIds]).toEqual(['pair1'])
  } finally { stop() }
})

test('filtered or folded rows are deselected, never silently re-selected, and excluded from select-all', async () => {
  const { ui, props, ids, stop } = mount()
  try {
    ui.toggleCookieGroup('pair1')
    ui.selectVisible()
    expect(ids()).toEqual(['0', '1'])
    ui.toggleCookieGroup('pair1')
    ui.statusFilter = 'disabled'
    await nextTick()
    expect(ids()).toEqual(['0'])
    ui.toggleSelected('1')
    ui.statusFilter = 'all'
    await nextTick()
    expect(ids()).toEqual(['0'])
    ui.selectVisible()
    ui.toggleCookieGroup('pair0')
    await nextTick()
    expect(ids()).toEqual(['2', '3'])
    props.accounts = props.accounts.slice(3)
    await nextTick()
    expect(ids()).toEqual(['3'])
    ui.searchKeyword = 'missing'
    await nextTick()
    ui.previewBatch('disable')
    expect(ids()).toEqual([])
    expect(ui.batchPreview).toBeUndefined()
  } finally { stop() }
})

test('a preview is cancelable; only the remaining visible subset can be confirmed', async () => {
  const { ui, writes, probes, ids, stop } = mount()
  try {
    ui.selectVisible()
    ui.searchKeyword = 'Test 3'
    await nextTick()
    ui.previewBatch('disable')
    expect(writes).not.toHaveBeenCalled()
    expect(ui.batchPreview.members.map(row => row.id)).toEqual(['3'])
    ui.batchPreview = undefined
    await ui.confirmBatch()
    expect(writes).not.toHaveBeenCalled()
    ui.previewBatch('probe')
    expect(probes).not.toHaveBeenCalled()
    await ui.confirmBatch()
    expect(probes.mock.calls).toEqual([['3']])
    expect(ids()).toEqual([])
  } finally { stop() }
})

for (const change of ['filtered out', 'renamed', 'changed status', 'moved', 'same visible values but new revision', 'unrelated counters']) {
  test('poll during confirmation: ' + change, async () => {
    const { ui, props, writes, stop } = mount()
    try {
      ui.toggleSelected('1')
      ui.previewBatch('disable')
      const row = props.accounts[1]
      if (change === 'filtered out') props.accounts.splice(1, 1)
      if (change === 'renamed') row.name = 'New'
      if (change === 'changed status') row.enabled = false
      if (change === 'moved') row.group = 'B'
      if (change === 'same visible values but new revision') row.delete_revision = 'a'.repeat(32)
      if (change === 'unrelated counters') row.requests++
      await nextTick()
      expect(ui.batchChanged).toBe(change !== 'unrelated counters')
      await ui.confirmBatch()
      expect(writes.mock.calls.map(([target, enabled]) => [target.id, enabled])).toEqual(change === 'unrelated counters' ? [['1', false]] : [])
    } finally { stop() }
  })
}

test('one confirmed batch, four at a time, one refresh, retry only failed rows', async () => {
  const { ui, writes, refresh, ids, stop } = mount(6)
  try {
    let resolve!: (r: ReturnType<typeof receipt>) => void
    writes.mockReturnValueOnce(new Promise(r => { resolve = r })).mockRejectedValueOnce(new Error('failed'))
    ui.selectVisible()
    ui.previewBatch('enable')
    const saving = ui.confirmBatch()
    ui.toggleSelected('1')
    ui.toggleBatchMode()
    ui.previewBatch('disable')
    await ui.confirmBatch()
    expect(writes).toHaveBeenCalledTimes(4)
    expect(ui.batchMode).toBe(true)
    expect(ids()).toHaveLength(6)
    resolve(receipt(row(0), true))
    await saving
    expect(writes.mock.calls.map(([target, enabled]) => [target.id, enabled])).toEqual(Array.from({ length: 6 }, (_, i) => [String(i), true]))
    expect(refresh).toHaveBeenCalledTimes(1)
    expect(ids()).toEqual(['1'])
    ui.previewBatch('enable')
    await ui.confirmBatch()
    expect(writes.mock.calls.slice(6).map(([target, enabled]) => [target.id, enabled])).toEqual([['1', true]])
    expect(ids()).toEqual([])
  } finally { stop() }
})

test('later chunks keep the reviewed version and flags even if the row is reloaded while saving', async () => {
  const { ui, props, ids, toast, writes, refresh, stop } = mount(6)
  const groups = spyOn(accountsApi, 'listGroups').mockResolvedValue(['A', 'B'])
  try {
    const original = row(5)
    const moved = { ...original, group: 'B', enabled: false, verification_required: true, delete_revision: 'e'.repeat(32) }
    writes.mockImplementation(async (target, enabled) => {
      if (target.id === '5') throw new ApiError(409, 'changed', 'account_toggle_conflict')
      return receipt(row(+target.id), enabled)
    })
    ui.selectVisible()
    ui.previewBatch('disable')
    const saving = ui.confirmBatch()
    props.accounts[5] = moved
    await saving
    expect(writes.mock.calls[5][0]).toMatchObject({
      id: original.id, enabled: original.enabled, verification_required: false, delete_revision: original.delete_revision,
    })
    expect(ids()).toEqual(['5'])
    expect(toast.toasts.at(-1)?.message).toContain('1 个已变化并跳过')
    expect(refresh).toHaveBeenCalledTimes(1)
    expect(groups).toHaveBeenCalledTimes(1)
    ui.previewBatch('disable')
    expect(ui.batchPreview.members).toHaveLength(1)
    expect(ui.batchPreview.members[0].delete_revision).toBe(moved.delete_revision)
    expect(writes).toHaveBeenCalledTimes(6)
  } finally { stop() }
})

for (const invalid of ['list read failed', 'no revision', 'missing flags']) {
  test('invalid condition prevents the whole batch before the first chunk: ' + invalid, async () => {
    const { ui, props, writes, toast, stop } = mount(6)
    try {
      if (invalid === 'list read failed') ui.accountsStore.listReady = false
      if (invalid === 'no revision') props.accounts[5].delete_revision = ''
      if (invalid === 'missing flags') Reflect.deleteProperty(props.accounts[5], 'verification_required')
      ui.selectVisible()
      ui.previewBatch('enable')
      await ui.confirmBatch()
      expect(writes).not.toHaveBeenCalled()
      expect(toast.toasts.at(-1)?.type).toBe('error')
    } finally { stop() }
  })
}

for (const status of [404, 405]) {
  test('old endpoint never gets a fallback request or a second chunk: ' + status, async () => {
    const { ui, writes, refresh, toast, ids, stop } = mount(6)
    try {
      writes.mockRestore()
      const requests: string[] = []
      spyOn(globalThis, 'fetch').mockImplementation(async path => {
        requests.push(String(path))
        return new Response(null, { status })
      })
      ui.selectVisible()
      ui.previewBatch('disable')
      await ui.confirmBatch()
      expect(requests).toEqual(Array(4).fill('/api/accounts/toggle/checked'))
      expect(ids()).toHaveLength(6)
      expect(refresh).toHaveBeenCalledTimes(1)
      expect(toast.toasts.at(-1)?.message).toContain('升级服务')
    } finally { stop() }
  })
}

test('a mixed first chunk stops at an unsupported toggle without replaying the group', async () => {
  const { ui, writes, ids, refresh, toast, stop } = mount(6)
  try {
    writes.mockRestore()
    const fetch = spyOn(globalThis, 'fetch').mockImplementation(async (_, init) => {
      const { id } = JSON.parse(String(init?.body))
      if (id === '1') return new Response(null, { status: 405 })
      if (id === '2') return Response.json({ ok: true, count: 6, group: 'A', enabled: false })
      return Response.json(receipt(row(+id), false))
    })
    ui.selectVisible()
    ui.previewBatch('disable')
    await ui.confirmBatch()
    expect(fetch.mock.calls.map(([path, init]) => [path, init?.method, JSON.parse(String(init?.body)).id]))
      .toEqual(['0', '1', '2', '3'].map(id => ['/api/accounts/toggle/checked', 'POST', id]))
    expect(ids()).toEqual(['1', '2', '4', '5'])
    expect(refresh).toHaveBeenCalledTimes(1)
    expect(toast.toasts.at(-1)?.message).toContain('已完成 2 个，批次已停止')
  } finally { stop() }
})

for (const fault of ['disconnect', 'empty', 'wrong id', 'wrong state', 'wrong revision', 'wrong code', 'wrong ok']) {
  test('an unconfirmed toggle is not counted as success or replayed: ' + fault, async () => {
    const { ui, ids, writes, toast, refresh, stop } = mount(2)
    try {
      writes.mockRestore()
      const requests: unknown[] = []
      spyOn(globalThis, 'fetch').mockImplementation(async (path, init) => {
        const body = JSON.parse(String(init?.body))
        requests.push([String(path), init?.method, body])
        if (body.id === '0') return Response.json(receipt(row(0), true))
        const result = receipt(row(1), true)
        if (fault === 'disconnect') throw new Error('disconnected')
        if (fault === 'empty') return new Response(null, { status: 200 })
        if (fault === 'wrong id') result.id = '0'
        if (fault === 'wrong state') result.enabled = false
        if (fault === 'wrong revision') result.revision = 'e'.repeat(32)
        if (fault === 'wrong ok') result.ok = false
        return Response.json(result, { status: fault === 'wrong code' ? 202 : 200 })
      })
      ui.selectVisible()
      ui.previewBatch('enable')
      await ui.confirmBatch()
      expect(requests).toEqual([row(0), row(1)].map(target => ['/api/accounts/toggle/checked', 'POST', {
        id: target.id, expected_revision: target.delete_revision, enabled: true, expected_enabled: target.enabled,
        expected_verification_required: false,
      }]))
      expect(ids()).toEqual(['1'])
      expect(refresh).toHaveBeenCalledTimes(1)
      expect(toast.toasts.at(-1)?.message).toContain('1 个未能确认结果')
    } finally { stop() }
  })
}

test('an old login cannot authorize a preview or continue a second chunk after re-login', async () => {
  const { ui, writes, refresh, toast, stop } = mount(5)
  const token = getToken()
  try {
    ui.selectVisible()
    ui.previewBatch('enable')
    setToken(token)
    await ui.confirmBatch()
    expect(writes).not.toHaveBeenCalled()
    ui.batchPreview = undefined
    ui.previewBatch('enable')
    const started = ui.confirmBatch()
    expect(writes).toHaveBeenCalledTimes(4)
    setToken(token)
    ui.accountsStore.syncReadSession()
    await started
    expect(writes).toHaveBeenCalledTimes(4)
    expect(refresh).not.toHaveBeenCalled()
    expect(toast.toasts).toEqual([])
  } finally { stop() }
})

const first = 'a'.repeat(32)
const second = 'b'.repeat(32)

test.each([
  { change: 'only the instance', start: first, end: second, created: '1' },
  { change: 'only the creation time', start: first, end: first, created: '2' },
  { change: 'legacy creation time', start: undefined, end: undefined, created: '2' },
  { change: 'instance disappears', start: first, end: undefined, created: '1' },
  { change: 'instance appears', start: undefined, end: second, created: '1' },
])('batch selection: a refresh changes $change but reuses the ID', async ({ start, end, created }) => {
  const { ui, props, ids, toast, writes, probes, refresh, stop } = mount(2)
  try {
    const old = { ...row(0), edit_instance: start, created_at: '1' }
    const next = { ...old, edit_instance: end, created_at: created }
    props.accounts[0] = old
    ui.toggleSelected('0')
    ui.toggleSelected('1')
    await nextTick()
    const key = ui.selectAllKey
    props.accounts[0] = next
    await nextTick()
    expect(ids()).toEqual(['1'])
    expect(ui.visibleCount).toBe(2)
    expect(ui.selectAllKey).not.toBe(key)
    expect(toast.toasts).toHaveLength(1)
    expect(toast.toasts[0].type).toBe('warning')
    expect(toast.toasts[0].message).toContain('1 个账号')
    // Reappearances of either version cannot silently restore a check.
    for (const item of [old, next]) {
      props.accounts[0] = item
      await nextTick()
      expect(ids()).toEqual(['1'])
    }
    ui.toggleSelected('0')
    props.accounts[0] = { ...next, name: 'Renamed' }
    await nextTick()
    expect(ids()).toEqual(['1', '0'])
    expect(toast.toasts).toHaveLength(1)
    expect(ui.batchPreview).toBeUndefined()
    for (const request of [refresh, writes, probes]) expect(request).not.toHaveBeenCalled()
  } finally { stop() }
})

test.each([
  { change: 'new name', patch: { name: 'Renamed' } },
  { change: 'different group', patch: { group: 'B', cookie_id: 'different' } },
  { change: 'usage counters', patch: { requests: 120 } },
  { change: 'new revision', patch: { delete_revision: second } },
  { change: 'disabled', patch: { enabled: false } },
])('batch selection: retain the same instances after a reorder and $change', async ({ patch }) => {
  const { ui, props, ids, toast, stop } = mount(2)
  try {
    const old = { ...row(1), edit_instance: first }
    props.accounts[1] = old
    ui.selectVisible()
    await nextTick()
    const key = ui.selectAllKey
    props.accounts = [{ ...old, ...patch }, { ...row(0), name: 'Legacy changed too' }]
    await nextTick()
    expect(ids()).toEqual(['0', '1'])
    expect(ui.selectAllKey).toBe(key)
    expect(toast.toasts).toHaveLength(0)
    ui.selectVisible()
    expect(ids()).toEqual([])
  } finally { stop() }
})

test('batch selection: aggregate replacements without counting removed or unselected rows', async () => {
  const { ui, props, ids, toast, stop } = mount(5)
  try {
    ui.selectVisible()
    ui.toggleSelected('3')
    // Even a replacement before the first directory watcher flush must be compared with the click.
    props.accounts = [row(4), ...[0, 1, 3].map(i => ({ ...row(i), edit_instance: first }))]
    await nextTick()
    expect(ids()).toEqual(['4'])
    expect(toast.toasts).toHaveLength(1)
    expect(toast.toasts[0].type).toBe('warning')
    expect(toast.toasts[0].message).toContain('2 个账号')
    ui.selectVisible()
    expect(ids()).toEqual(['4', '0', '1', '3'])
    ui.toggleBatchMode()
    ui.toggleBatchMode()
    expect(ids()).toEqual([])
  } finally { stop() }
})

test('batch selection: prune hidden checks even if both watcher snapshots are empty', async () => {
  const { ui, ids, toast, stop } = mount()
  try {
    ui.selectVisible()
    ui.searchKeyword = 'missing'
    await nextTick()
    expect(ui.visibleCount).toBe(0)
    expect(ids()).toEqual([])
    expect(toast.toasts).toHaveLength(0)
  } finally { stop() }
})

test.each(['replace', 'remove', 'add', 'fold'])('batch selection: an unselected row can change the select-all scope: %s', async change => {
  const { ui, props, ids, toast, stop } = mount(3)
  try {
    ui.toggleSelected('1')
    await nextTick()
    const key = ui.selectAllKey
    if (change === 'replace') props.accounts[2] = { ...row(2), created_at: 'new' }
    if (change === 'remove') props.accounts.pop()
    if (change === 'add') props.accounts.push(row(3))
    if (change === 'fold') ui.toggleCookieGroup('pair1')
    await nextTick()
    expect(ui.selectAllKey).not.toBe(key)
    expect(ids()).toEqual(['1'])
    expect(toast.toasts).toHaveLength(0)
  } finally { stop() }
})
