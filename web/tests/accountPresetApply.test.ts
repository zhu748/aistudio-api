import { afterEach, expect, mock, spyOn, test } from 'bun:test'
import { plugin } from 'bun'
import { createPinia } from 'pinia'
import { createRenderer, defineComponent, h } from 'vue'
import { compileScript, parse } from 'vue/compiler-sfc'
import { accountsApi } from '../src/api/accounts.ts'
import { getToken, setToken } from '../src/api/client.ts'
import { systemApi } from '../src/api/system.ts'
import { useToastStore } from '../src/stores/toast.ts'
import type { PresetPreview } from '../src/types/accounts.ts'

// Run the dialog's setup, real Pinia actions and transport. Only its child UI is stubbed.
plugin({ name: 'preset-apply-test', setup(build) {
  build.onLoad({ filter: /.*/, namespace: 'apply-modal' }, async () => {
    const path = `${import.meta.dir}/../src/components/accounts/PresetApplyModal.vue`
    const { descriptor } = parse(await Bun.file(path).text(), { filename: path })
    return { contents: compileScript(descriptor, { id: 'apply' }).content, loader: 'ts' }
  })
  build.onResolve({ filter: /\.vue$/ }, ({ path, importer }) =>
    importer === 'apply-modal:Preset' ? { path, namespace: 'apply-child' } : undefined)
  build.onLoad({ filter: /.*/, namespace: 'apply-child' }, () => ({ contents: 'export default {}', loader: 'js' }))
} })
const { default: Modal } = await import('apply-modal:Preset')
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

function setup(read: Response | Promise<Response> = response(plan)) {
  const pinia = createPinia()
  const fetch = spyOn(globalThis, 'fetch').mockResolvedValueOnce(read).mockRejectedValue(new Error('unexpected request'))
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
    d = Modal.setup({ presetId: plan.preset_id }, { emit, expose() {} })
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

test.each(['dropped', 'empty', 'not found'])('delete with %s receipt rereads presets without replaying DELETE', async kind => {
  const { d, fetch, presets, success, stop } = setup()
  try {
    await flush()
    if (kind === 'dropped') fetch.mockRejectedValueOnce(new TypeError('connection closed'))
    else fetch.mockResolvedValueOnce(kind === 'empty' ? new Response('') : response({ detail: '预设方案不存在' }, 404))
    expect(await d.store.deletePreset(plan.preset_id)).toBe(false)
    expect(fetch.mock.calls.slice(1)).toEqual([[base, expect.objectContaining({ method: 'DELETE' })]])
    expect(presets).toHaveBeenCalledTimes(1)
    expect(success()).toHaveLength(0)
  } finally { stop() }
})
