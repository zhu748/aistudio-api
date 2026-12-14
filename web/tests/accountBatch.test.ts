import { afterEach, expect, mock, spyOn, test } from 'bun:test'
import { plugin } from 'bun'
import { createPinia, disposePinia } from 'pinia'
import { createRenderer, defineComponent, h, nextTick, proxyRefs, reactive } from 'vue'
import { createMemoryHistory, createRouter } from 'vue-router'
import { compileScript, parse } from 'vue/compiler-sfc'
import { accountsApi } from '../src/api/accounts.ts'
import { getToken, setToken } from '../src/api/client.ts'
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
})
function mount(n = 4) {
  const props = reactive({ accounts: Array.from({ length: n }, (_, i) => row(i)), activeId: '' })
  let ui!: ReturnType<typeof Table.setup>
  const pinia = createPinia()
  const renderer = createRenderer<object, object>({
    createElement: () => ({}), createText: () => ({}), createComment: () => ({}),
    insert() {}, remove() {}, setText() {}, setElementText() {}, patchProp() {},
    parentNode: () => null, nextSibling: () => null,
  })
  const app = renderer.createApp(defineComponent({ setup() {
    ui = proxyRefs(Table.setup(props, { expose() {}, emit() {} }))
    return () => h('i')
  } })).use(pinia).use(createRouter({ history: createMemoryHistory(), routes: [] }))
  app.mount({})
  const writes = spyOn(accountsApi, 'toggle').mockImplementation(async id => row(+id))
  const probes = spyOn(accountsApi, 'detectEmail').mockImplementation(async id => row(+id))
  const refresh = spyOn(accountsApi, 'list').mockResolvedValue([])
  spyOn(accountsApi, 'getActive').mockResolvedValue(null)
  spyOn(systemApi, 'getRotation').mockResolvedValue({ enabled: true, mode: '', accounts: {} })
  ui.toggleBatchMode()
  return {
    ui, props, writes, probes, refresh, toast: useToastStore(pinia), ids: () => [...ui.selectedIds],
    stop() { app.unmount(); disposePinia(pinia) },
  }
}

afterEach(() => mock.restore())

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

for (const change of ['filtered out', 'renamed', 'changed status', 'moved', 'unrelated counters']) {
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
      if (change === 'unrelated counters') row.requests++
      await nextTick()
      expect(ui.batchChanged).toBe(change !== 'unrelated counters')
      await ui.confirmBatch()
      expect(writes.mock.calls).toEqual(change === 'unrelated counters' ? [['1', false]] : [])
    } finally { stop() }
  })
}

test('one confirmed batch, four at a time, one refresh, retry only failed rows', async () => {
  const { ui, writes, refresh, ids, stop } = mount(6)
  try {
    let resolve!: (r: ReturnType<typeof row>) => void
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
    resolve(row(0))
    await saving
    expect(writes.mock.calls).toEqual(Array.from({ length: 6 }, (_, i) => [String(i), true]))
    expect(refresh).toHaveBeenCalledTimes(1)
    expect(ids()).toEqual(['1'])
    ui.previewBatch('enable')
    await ui.confirmBatch()
    expect(writes.mock.calls.slice(6)).toEqual([['1', true]])
    expect(ids()).toEqual([])
  } finally { stop() }
})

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
