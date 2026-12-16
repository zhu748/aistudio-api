import { afterEach, expect, mock, spyOn, test } from 'bun:test'
import { plugin } from 'bun'
import { createPinia, disposePinia } from 'pinia'
import { createRenderer, defineComponent, h } from 'vue'
import { compileScript, parse } from 'vue/compiler-sfc'
import { createMemoryHistory, createRouter } from 'vue-router'
import { Node, renderer as controls } from './dashboardRenderer.ts'
import { useAccountsStore } from '../src/stores/accounts.ts'
import { accountsApi } from '../src/api/accounts.ts'
import { getToken, setToken } from '../src/api/client.ts'
import { systemApi } from '../src/api/system.ts'
import { useToastStore } from '../src/stores/toast.ts'
import type { AccountPreset, PresetPreview } from '../src/types/accounts.ts'

// Run the dialogs' setup, real Pinia actions and transport. Only its child UI is stubbed.
plugin({ name: 'preset-confirmation-test', setup(build) {
  build.onLoad({ filter: /.*/, namespace: 'apply-modal' }, async ({ path: modal }) => {
    const file = modal === 'View' ? 'views/AccountsView' : 'components/accounts/Preset' + modal.replace('Render', '') + 'Modal'
    const path = `${import.meta.dir}/../src/${file}.vue`
    const { descriptor } = parse(await Bun.file(path).text(), { filename: path })
    const inlineTemplate = modal === 'View' || modal.startsWith('Render')
    return { contents: compileScript(descriptor, { id: 'apply', inlineTemplate }).content, loader: 'ts' }
  })
  build.onResolve({ filter: /\.vue$/ }, ({ path, importer }) => {
    if (!importer.startsWith('apply-modal:') || path.endsWith('/Button.vue')) return
    const modal = /Preset(Apply|Delete)Modal\.vue$/.exec(path)
    return modal ? { path: 'Render' + modal[1], namespace: 'apply-modal' } : { path, namespace: 'apply-child' }
  })
  build.onLoad({ filter: /.*/, namespace: 'apply-child' }, ({ path }) => {
    const child = path.endsWith('/Modal.vue') ? defineComponent({
      props: ['modelValue', 'canRestoreFocus'], setup(props, { slots }) {
        return () => props.modelValue ? h('dialog', { restore: props.canRestoreFocus }, [slots.default?.(), slots.footer?.()]) : null
      },
    }) : () => null
    return { exports: { default: child }, loader: 'object' }
  })
} })
const { default: Modal } = await import('apply-modal:Apply')
const { default: DeleteModal } = await import('apply-modal:Delete')
const plan: PresetPreview = {
  preset_id: 'pool@night', preset_name: 'Night', blocked: false, revision: 'a'.repeat(64),
  enabled_account_ids: ['A', 'B'], disabled_account_ids: ['C', 'D'],
  enable_ids: ['B'], disable_ids: ['D'], missing_account_ids: ['gone'],
}
const receipt = {
  preset_id: plan.preset_id, preset_name: plan.preset_name, ok: true,
  enabled_count: 2, disabled_count: 2,
  enabled_account_ids: plan.enabled_account_ids, disabled_account_ids: plan.disabled_account_ids,
}
const base = '/api/accounts/presets/pool%40night'
const response = (body: unknown, status = 200) => new Response(JSON.stringify(body), { status })
const flush = () => new Promise<void>(done => setImmediate(done))

function setup(read: Response | Promise<Response> = response(plan), deleting?: AccountPreset) {
  const pinia = createPinia()
  const fetch = spyOn(globalThis, 'fetch').mockRejectedValue(new Error('unexpected request'))
  if (!deleting) fetch.mockResolvedValueOnce(read)
  const rows = spyOn(accountsApi, 'list').mockResolvedValue([])
  const presets = spyOn(accountsApi, 'listPresets').mockResolvedValue([])
  spyOn(accountsApi, 'getActive').mockResolvedValue(null)
  spyOn(systemApi, 'getRotation').mockResolvedValue({ enabled: true, mode: '', accounts: {} })
  const emit = mock(() => {})
  let d!: ReturnType<typeof Modal.setup>
  const renderer = createRenderer<object, object>({
    createElement: () => ({}), createText: () => ({}), createComment: () => ({}),
    insert() {}, remove() {}, setText() {}, setElementText() {}, patchProp() {},
    parentNode: () => null, nextSibling: () => null,
  })
  const app = renderer.createApp(defineComponent({ setup() {
    if (deleting) {
      d = DeleteModal.setup({ preset: deleting, fallbackFocus: null, ownsVisit: () => true }, { emit, expose() {} })
      d.store.presets = [deleting]
      d.store.presetState = 'ready'
    } else d = Modal.setup({ presetId: plan.preset_id, ownsVisit: () => true }, { emit, expose() {} })
    return () => h('i')
  } })).use(pinia)
  app.mount({})
  const success = () => useToastStore(pinia).toasts.filter(item => item.type === 'success')
  return { d, fetch, rows, presets, emit, success, stop: () => app.unmount() }
}
afterEach(() => mock.restore())

test('only a separate confirmation submits the reviewed revision; double clicks do not duplicate it', async () => {
  const { d, fetch, rows, emit, success, stop } = setup()
  try {
    await flush()
    expect(d.plan.value).toEqual(plan)
    expect(fetch.mock.calls.map(([path]) => path)).toEqual([base + '/preview'])
    const held = Promise.withResolvers<Response>()
    fetch.mockReturnValueOnce(held.promise)
    const pending = d.confirm()
    await d.confirm()
    expect(fetch.mock.calls).toHaveLength(2)
    expect(fetch.mock.calls[1]).toEqual([base + '/apply/checked', expect.objectContaining({
      method: 'POST', body: JSON.stringify({ expected_revision: plan.revision }),
    })])
    held.resolve(response(receipt))
    await pending
    expect(emit.mock.calls).toEqual([['close']])
    expect(rows).toHaveBeenCalledTimes(1)
    expect(success()).toHaveLength(1)
  } finally { stop() }
})

for (const [label, patch] of Object.entries({
  'no changes': { enable_ids: [], disable_ids: [] },
  'no targets': { blocked: true, enabled_account_ids: [], enable_ids: [] },
  'missing revision': { revision: '' }, 'wrong preset': { preset_id: 'other' },
  'duplicate IDs': { enabled_account_ids: ['B', 'B'] }, 'overlap': { disabled_account_ids: ['B', 'D'] },
  'not an array': { disable_ids: 'D' }, 'missing and enabled': { missing_account_ids: ['B'] },
  'repeated change': { enable_ids: ['B', 'B'] }, 'unknown change': { disable_ids: ['E'] },
  'invalid flag': { blocked: null },
})) {
  test(`${label} cannot authorize a write`, async () => {
    const { d, fetch, stop } = setup(response({ ...plan, ...patch }))
    try {
      await flush()
      await d.confirm()
      expect(d.changes.value).toBeFalsy()
      expect(fetch).toHaveBeenCalledTimes(1)
    } finally { stop() }
  })
}

test('a conflict invalidates the old plan until a fresh preview and a new confirmation', async () => {
  const { d, fetch, rows, emit, stop } = setup()
  try {
    await flush()
    fetch.mockResolvedValueOnce(response({ code: 'preset_conflict', detail: '名单已变化' }, 409))
    await d.confirm()
    await d.confirm()
    expect(d.issue.value).toBe('名单已变化')
    expect(d.plan.value).toBeUndefined()
    expect(rows).toHaveBeenCalledTimes(1)
    const next = { ...plan, enable_ids: ['A'], revision: 'b'.repeat(64) }
    fetch.mockResolvedValueOnce(response(next))
    await d.preview()
    expect(fetch.mock.calls.map(([path]) => path)).toEqual([base + '/preview', base + '/apply/checked', base + '/preview'])
    expect(emit).not.toHaveBeenCalled()
    fetch.mockResolvedValueOnce(response(receipt))
    await d.confirm()
    expect(fetch.mock.calls[3]![1]?.body).toBe(JSON.stringify({ expected_revision: next.revision }))
    expect(emit).toHaveBeenCalledTimes(1)
  } finally { stop() }
})

for (const [label, result] of Object.entries({
  'unsupported service': () => response({}, 405), 'missing receipt': () => new Response(''),
  'failed receipt': () => response({ ...receipt, ok: false }), 'wrong ID': () => response({ ...receipt, preset_id: 'P' }),
  'wrong total': () => response({ ...receipt, disabled_count: 0 }),
  'changed enabled IDs': () => response({ ...receipt, enabled_account_ids: ['B', 'C'] }),
  'changed disabled IDs': () => response({ ...receipt, disabled_account_ids: ['D', 'D'] }),
  'missing preset': () => response({ code: 'preset_not_found' }, 404),
})) {
  test(`${label}: refresh the pool without assuming success or retrying`, async () => {
    const { d, fetch, rows, presets, emit, success, stop } = setup()
    try {
      await flush()
      fetch.mockResolvedValueOnce(result())
      await d.confirm()
      expect(d.issue.value).toBeTruthy()
      expect(d.plan.value).toBeUndefined()
      await d.confirm()
      expect(fetch).toHaveBeenCalledTimes(2)
      expect(emit).not.toHaveBeenCalled()
      expect(success()).toHaveLength(0)
      expect(rows).toHaveBeenCalledTimes(1)
      expect(presets).toHaveBeenCalledTimes(label === 'missing preset' ? 1 : 0)
    } finally { stop() }
  })
}

test('a closed preview cannot authorize a write even if the response arrives late', async () => {
  const held = Promise.withResolvers<Response>()
  const { d, fetch, stop } = setup(held.promise)
  stop()
  expect(fetch.mock.calls[0]![1]?.signal?.aborted).toBe(true)
  held.resolve(response(plan))
  await flush()
  await d.confirm()
  expect(d.plan.value).toBeUndefined()
  expect(fetch).toHaveBeenCalledTimes(1)
})

test('changing sessions discards prior confirmations, pending writes and refreshes', async () => {
  const { d, fetch, rows, emit, success, stop } = setup()
  try {
    await flush()
    const held = Promise.withResolvers<Response>()
    fetch.mockReturnValueOnce(held.promise)
    const pending = d.confirm()
    setToken(getToken())
    d.store.syncReadSession()
    expect(d.store.applyingPresetId).toBeNull()
    await d.confirm()
    held.resolve(response(receipt))
    await pending
    expect(fetch).toHaveBeenCalledTimes(2)
    expect(rows).not.toHaveBeenCalled()
    expect(emit).not.toHaveBeenCalled()
    expect(success()).toHaveLength(0)
  } finally { stop() }
})

const target: AccountPreset = {
  id: plan.preset_id, name: 'Night', description: 'V1', action: 'snapshot', is_system: false,
  account_ids: ['A', 'unavailable'], target_groups: [], target_tiers: [], delete_revision: '1'.repeat(32),
}
const deleted = { ok: true, preset_id: target.id, revision: target.delete_revision }
const twin = { ...target, id: 'other', delete_revision: '2'.repeat(32) }
const replacing = { ...target, delete_revision: '3'.repeat(32) }

test('delete pins one reviewed preset, keeps same-name siblings and waits for fresh absence before success', async () => {
  const { d, fetch, presets, success, emit, stop } = setup(undefined, target)
  try {
    d.store.presets = [{ ...target }, twin]
    expect(d.selectors.value).toEqual([{ label: '账号 ID', values: target.account_ids }])
    const held = Promise.withResolvers<AccountPreset[]>()
    presets.mockReturnValueOnce(held.promise)
    fetch.mockResolvedValueOnce(response(deleted))
    const pending = d.confirm()
    await d.confirm()
    await flush()
    expect(d.store.deletingPresetId).toBe(target.id)
    expect(success()).toHaveLength(0)
    expect(await d.store.deletePreset(twin)).toBe(false)
    expect(await d.store.applyPreset(plan)).toBe(false)
    expect(fetch.mock.calls).toEqual([[base + '/delete/checked', expect.objectContaining({
      method: 'POST', body: JSON.stringify({ expected_revision: target.delete_revision }),
    })]])
    held.resolve([twin])
    await pending
    expect(d.store.presets).toEqual([twin])
    expect(d.store.deletingPresetId).toBeNull()
    expect(emit.mock.calls).toEqual([['close']])
    expect(success()).toHaveLength(1)
  } finally { stop() }
})

for (const [label, answer] of Object.entries({
  dropped: () => Promise.reject(new TypeError('connection closed')),
  empty: () => new Response(''), refused: () => response({ ...deleted, ok: false }),
  'missing preset': () => response({ code: 'preset_not_found' }, 404),
  'old server': () => response({}, 405),
  'wrong status': () => response(deleted, 202),
  'wrong id': () => response({ ...deleted, preset_id: twin.id }),
  'wrong revision': () => response({ ...deleted, revision: replacing.delete_revision }),
  'stale target': () => response({ detail: '请核对' }, 409),
  'read failed': () => response(deleted), 'same id reappeared': () => response(deleted),
})) {
  test(`delete with ${label} rereads presets without replay or false success`, async () => {
    const { d, fetch, presets, success, emit, stop } = setup(undefined, target)
    try {
      fetch.mockImplementationOnce(async () => answer())
      if (label === 'read failed') presets.mockRejectedValueOnce(new Error('offline'))
      else if (label === 'same id reappeared') presets.mockResolvedValueOnce([replacing])
      await d.confirm()
      expect(d.issue.value).toBeTruthy()
      await d.confirm()
      expect(fetch.mock.calls).toEqual([[base + '/delete/checked', expect.objectContaining({ method: 'POST' })]])
      expect(presets).toHaveBeenCalledTimes(1)
      expect(success()).toHaveLength(0)
      expect(emit).not.toHaveBeenCalled()
      expect(d.store.deletingPresetId).toBeNull()
    } finally { stop() }
  })
}

test.each(['closed', 'prior session', 'legacy', 'invalid', 'system', 'missing', 'replaced', 'read failed'])(
  'delete: %s cannot submit a confirmation', async kind => {
    const row = { ...target }
    if (kind === 'legacy') delete row.delete_revision
    if (kind === 'invalid') row.delete_revision = 'short'
    if (kind === 'system') row.is_system = true
    const { d, fetch, stop } = setup(undefined, row)
    try {
      if (kind === 'missing') d.store.presets = [twin]
      if (kind === 'replaced') d.store.presets = [replacing]
      if (kind === 'read failed') d.store.presetState = 'error'
      if (kind === 'prior session') setToken(getToken())
      if (kind === 'closed') stop()
      await d.confirm()
      expect(fetch).not.toHaveBeenCalled()
    } finally { if (kind !== 'closed') stop() }
  },
)

test('a previous session cannot unlock a new delete or publish an old receipt', async () => {
  const { d, fetch, presets, success, emit, stop } = setup(undefined, target)
  try {
    const held = Promise.withResolvers<Response>()
    fetch.mockReturnValueOnce(held.promise)
    const pending = d.confirm()
    setToken(getToken())
    d.store.syncReadSession()
    expect(d.store.deletingPresetId).toBeNull()
    d.store.deletingPresetId = twin.id
    held.resolve(response(deleted))
    await pending
    expect(d.store.deletingPresetId).toBe(twin.id)
    expect(presets).not.toHaveBeenCalled()
    expect(success()).toHaveLength(0)
    expect(emit).not.toHaveBeenCalled()
  } finally { stop() }
})

test('preset listing rejects ambiguous IDs, malformed selectors and partial status', async () => {
  const fetch = spyOn(globalThis, 'fetch')
  for (const result of [response([target, target]), response([{ ...target, account_ids: [1] }]),
    response({}), response([target], 206)]) {
    fetch.mockResolvedValueOnce(result)
    await expect(accountsApi.listPresets()).rejects.toBeInstanceOf(Error)
  }
  fetch.mockResolvedValueOnce(response([{ ...target, delete_revision: undefined }]))
  expect(await accountsApi.listPresets()).toHaveLength(1)
})

// Render AccountsView, both preset dialogs and the actual buttons through
// one uninterrupted mount. The dialog shell's focus rules run separately.
const { default: View } = await import('apply-modal:View')

async function visit() {
  const path = '/accounts'
  const router = createRouter({ history: createMemoryHistory(), routes: [
    { path, component: {} }, { path: '/settings', component: {} },
  ] })
  for (const position of [1, 2, 3]) await router.push({ path: position === 2 ? '/settings' : path, state: { position } })
  const root = new Node('root')
  const pinia = createPinia(), store = useAccountsStore(pinia)
  store.presets = [target]
  store.listReady = true
  store.presetState = 'ready'
  const preview = spyOn(accountsApi, 'previewPreset').mockResolvedValue(plan)
  const apply = spyOn(accountsApi, 'applyPreset').mockResolvedValue(receipt)
  const remove = spyOn(accountsApi, 'deletePreset').mockResolvedValue(undefined)
  const list = spyOn(accountsApi, 'listPresets').mockResolvedValue([])
  const rows = spyOn(accountsApi, 'list').mockResolvedValue([])
  spyOn(accountsApi, 'getActive').mockResolvedValue(null)
  spyOn(systemApi, 'getRotation').mockResolvedValue({ enabled: true, mode: '', accounts: {} })
  const app = controls.createApp(View).use(pinia).use(router)
  app.mount(root)
  const button = (label: string) => root.find('button').find(n => n.label.trim() === label || n.props['aria-label'] === label)!
  async function click(label: string) {
    const node = button(label)
    ;(node.props.onClick as (e: Event) => void)(new Event('click'))
    await flush()
  }
  function jump(delta: number) {
    return new Promise<void>(resolve => {
      const off = router.afterEach(() => { off(); resolve() })
      router.go(delta)
    })
  }
  return {
    root, router, click, jump, preview, apply, remove, list, rows, button,
    dialog: () => root.find('dialog')[0],
    stop() { app.unmount(); disposePinia(pinia) },
  }
}

for (const [action, open, confirm] of [
  ['apply', target.name, '确认应用'], ['remove', '删除方案 Night，ID pool@night', '确认删除'],
] as const) {
  test(action + ': identical destinations retire the old decision and its focus, not the list', async () => {
    const ui = await visit()
    try {
      const opener = ui.button(open)
      for (const delta of [-2, 2]) {
        await ui.click(open)
        expect(ui.button(confirm).props.disabled).toBe(false)
        const old = ui.dialog()
        await ui.jump(delta)
        expect(ui.root.find('dialog').length).toBe(0)
        expect(ui.button(open)).toBe(opener)
        expect((old.props.restore as () => boolean)()).toBe(false)
      }
      expect(ui[action]).not.toHaveBeenCalled()
      expect(ui.list).not.toHaveBeenCalled()
      expect(ui.rows).not.toHaveBeenCalled()
    } finally { ui.stop() }
  })

  test(action + ': replace and rejected travel keep the decision, but guard time cannot submit', async () => {
    const ui = await visit()
    try {
      await ui.click(open)
      const original = ui.dialog()
      await ui.router.replace({ path: '/accounts', query: { tab: 'b' }, state: { position: 3 } })
      const held = Promise.withResolvers<boolean>()
      const off = ui.router.beforeEach(() => held.promise)
      const pending = ui.jump(-2)
      await ui.click(confirm)
      expect(ui[action]).not.toHaveBeenCalled()
      held.resolve(false)
      await pending
      off()
      expect(ui.dialog()).toBe(original)
      expect((original.props.restore as () => boolean)()).toBe(true)
      await ui.click(confirm)
      expect(ui[action]).toHaveBeenCalledTimes(1)
      expect(ui.root.find('dialog').length).toBe(0)
    } finally { ui.stop() }
  })

  test(action + ': a submitted write outlives the dialog and still refreshes once', async () => {
    const ui = await visit()
    const held = Promise.withResolvers<void>()
    if (action === 'apply') ui.apply.mockImplementationOnce(async () => { await held.promise; return receipt })
    else ui.remove.mockReturnValueOnce(held.promise)
    try {
      await ui.click(open)
      await ui.click(confirm)
      expect(ui[action]).toHaveBeenCalledTimes(1)
      await ui.jump(-2)
      expect(ui.root.find('dialog').length).toBe(0)
      expect(ui.button(open).props.disabled).toBe(true)
      await ui.click('保存当前方案')
      const draft = ui.root.find('input')[0]!
      draft.value = 'new draft'
      draft.dispatchEvent(new Event('input'))
      held.resolve()
      await flush()
      expect(ui[action]).toHaveBeenCalledTimes(1)
      expect(action === 'apply' ? ui.rows : ui.list).toHaveBeenCalledTimes(1)
      expect(ui.root.find('input')[0]).toBe(draft)
      expect(draft.value).toBe('new draft')
    } finally { ui.stop() }
  })
}

test('a late preview after Back is aborted and cannot replace the newly opened plan', async () => {
  const ui = await visit()
  const held = Promise.withResolvers<PresetPreview>()
  ui.preview.mockReturnValueOnce(held.promise)
  try {
    await ui.click(target.name)
    await ui.jump(-2)
    expect(ui.preview.mock.calls[0]![1].aborted).toBe(true)
    await ui.click(target.name)
    held.resolve({ ...plan, preset_name: 'Old' })
    await flush()
    expect(ui.dialog().label).toContain('Night')
    expect(ui.dialog().label).not.toContain('Old')
    expect(ui.preview).toHaveBeenCalledTimes(2)
    expect(ui.apply).not.toHaveBeenCalled()
  } finally { ui.stop() }
})

test('guard time cannot start a new decision from the outgoing list', async () => {
  const ui = await visit()
  const held = Promise.withResolvers<boolean>()
  try {
    ui.router.beforeEach(() => held.promise)
    const pending = ui.jump(-2)
    await ui.click(target.name)
    await ui.click('删除方案 Night，ID pool@night')
    expect(ui.root.find('dialog').length).toBe(0)
    expect(ui.preview).not.toHaveBeenCalled()
    held.resolve(false)
    await pending
    await ui.click(target.name)
    expect(ui.preview).toHaveBeenCalledTimes(1)
  } finally { ui.stop() }
})

test('a snapshot draft survives same-view history traversal, even during save', async () => {
  const ui = await visit()
  const held = Promise.withResolvers<AccountPreset>()
  const post = spyOn(accountsApi, 'createSnapshotPreset').mockReturnValueOnce(held.promise)
  try {
    await ui.click('保存当前方案')
    const draft = ui.root.find('input')[0]!
    const type = (text: string) => { draft.value = text; draft.dispatchEvent(new Event('input')) }
    type('first')
    await ui.jump(-2)
    expect(draft.value).toBe('first')
    expect(ui.button('确认保存').props.disabled).toBe(false)
    await ui.click('确认保存')
    type('edited')
    await ui.jump(2)
    held.resolve(target)
    await flush()
    expect(post).toHaveBeenCalledTimes(1)
    expect(ui.root.find('input')[0]).toBe(draft)
    expect(draft.value).toBe('edited')
  } finally { ui.stop() }
})
