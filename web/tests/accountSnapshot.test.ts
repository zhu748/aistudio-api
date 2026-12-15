import { afterEach, expect, mock, spyOn, test } from 'bun:test'
import { plugin } from 'bun'
import { createPinia } from 'pinia'
import { createRenderer, defineComponent, h } from 'vue'
import { compileScript, parse } from 'vue/compiler-sfc'
import { ApiError, getToken, setToken } from '../src/api/client.ts'
import { useToastStore } from '../src/stores/toast.ts'
import { systemApi } from '../src/api/system.ts'
import { accountsApi } from '../src/api/accounts.ts'
import type { Account, AccountPreset } from '../src/types/accounts.ts'

// Mount the actual view setup and Pinia actions; control the POST and follow-up GET separately.
plugin({ name: 'snapshot-view-test', setup(build) {
  build.onLoad({ filter: /.*/, namespace: 'snapshot-view' }, async () => {
    const path = `${import.meta.dir}/../src/views/AccountsView.vue`
    const { descriptor } = parse(await Bun.file(path).text(), { filename: path })
    return { contents: compileScript(descriptor, { id: 'snapshot' }).content, loader: 'ts' }
  })
  build.onResolve({ filter: /\.vue$/ }, ({ path, importer }) =>
    importer === 'snapshot-view:Accounts' ? { path, namespace: 'snapshot-child' } : undefined)
  build.onLoad({ filter: /.*/, namespace: 'snapshot-child' }, () => ({ contents: 'export default {}', loader: 'js' }))
} })
const { default: View } = await import('snapshot-view:Accounts')

function gate<T>() {
  let resolve!: (value: T) => void, reject!: (err: Error) => void
  const promise = new Promise<T>((a, b) => { resolve = a; reject = b })
  return { promise, resolve, reject }
}
function setup(ready = true) {
  let d!: ReturnType<typeof View.setup>
  const renderer = createRenderer<object, object>({
    createElement: () => ({}), createText: () => ({}), createComment: () => ({}),
    insert() {}, remove() {}, setText() {}, setElementText() {}, patchProp() {},
    parentNode: () => null, nextSibling: () => null,
  })
  const app = renderer.createApp(defineComponent({ setup() {
    d = View.setup({}, { expose() {} })
    return () => h('i')
  } })).use(createPinia())
  app.mount({})
  const preset: AccountPreset = { id: '1', name: 'A', description: 'note', action: 'snapshot',
    account_ids: [], target_groups: [], target_tiers: [], is_system: false }
  const post = spyOn(accountsApi, 'createSnapshotPreset').mockResolvedValue(preset)
  const list = spyOn(accountsApi, 'listPresets').mockResolvedValue([preset])
  d.accountsStore.listReady = ready
  d.snapshotModalOpen.value = true; d.snapshotName.value = ' A '; d.snapshotDesc.value = ' note '
  return { d, post, list, preset, stop: () => app.unmount() }
}
afterEach(() => mock.restore())

test('failed POST keeps untrimmed fields and can be retried; failed refresh does not undo a successful creation', async () => {
  const { d, post, list, stop } = setup()
  try {
    post.mockRejectedValueOnce(new Error('POST unavailable'))
    await d.handleSaveSnapshot()
    expect([d.snapshotModalOpen.value, d.snapshotName.value, d.snapshotDesc.value]).toEqual([true, ' A ', ' note '])
    expect(list).not.toHaveBeenCalled()
    list.mockRejectedValueOnce(new Error('GET unavailable'))
    await d.handleSaveSnapshot()
    const first = post.mock.calls[0]![0]
    expect(first.request_id).toMatch(/^[a-f0-9]{32}$/)
    expect(post.mock.calls).toEqual(Array(2).fill([{ request_id: first.request_id, name: 'A', description: 'note', expected_account_ids: [] }]))
    expect([d.snapshotModalOpen.value, d.snapshotName.value, d.snapshotDesc.value]).toEqual([false, '', ''])
    d.snapshotModalOpen.value = true; d.snapshotName.value = '   '
    await d.handleSaveSnapshot()
    expect(post).toHaveBeenCalledTimes(2)
    d.snapshotName.value = ' A '; d.snapshotDesc.value = ' note '
    await d.handleSaveSnapshot()
    expect(post).toHaveBeenCalledTimes(3) // Another intentional same-name snapshot is valid.
    expect(post.mock.calls[2]![0].request_id).not.toBe(first.request_id)
  } finally { stop() }
})

for (const stage of ['POST', 'list'] as const) {
  test.each(['duplicate', 'description', 'restore', 'reopen', 'composition'])(
    '%s while the ' + stage + ' receipt is pending', async edit => {
      const { d, post, list, preset, stop } = setup()
      const receipt = gate<AccountPreset>(), refresh = gate<AccountPreset[]>(), reading = gate<void>()
      if (stage === 'POST') post.mockReturnValueOnce(receipt.promise)
      else list.mockImplementationOnce(() => { reading.resolve(); return refresh.promise })
      try {
        const first = d.handleSaveSnapshot()
        if (stage === 'list') await reading.promise
        await d.handleSaveSnapshot()
        expect(post).toHaveBeenCalledTimes(1)
        if (edit === 'description') d.snapshotDesc.value = 'new note'
        if (edit === 'restore') { d.snapshotName.value = 'B'; d.snapshotName.value = ' A ' }
        if (edit === 'reopen') { d.snapshotModalOpen.value = false; d.snapshotModalOpen.value = true }
        if (edit === 'composition') d.trackSnapshotInput({ target: { value: '打字中' } }, d.snapshotName.value)
        receipt.resolve(preset); refresh.resolve([preset]); await first
        expect(d.snapshotModalOpen.value).toBe(edit !== 'duplicate')
        expect(d.snapshotName.value).toBe(edit === 'duplicate' ? '' : ' A ')
        expect(d.snapshotDesc.value).toBe(edit === 'duplicate' ? '' : edit === 'description' ? 'new note' : ' note ')
        expect(d.snapshotSaving.value).toBe(false)
      } finally { stop() }
    })
}

const row = (id: string, enabled = true): Account => ({
  id, enabled, name: '同名', group: id, auth_user: '0', email: null, created_at: '',
})
const conflict = () => new ApiError(409, '启用名单已变化', 'snapshot_conflict')

test('an unread or inconsistent pool cannot stand in for an empty snapshot', async () => {
  const { d, post, stop } = setup(false)
  try {
    const store = d.accountsStore
    await d.handleSaveSnapshot()
    store.accounts = [row('A'), row('B', false)]
    d.systemStore.rotationHealth = { A: { enabled: false }, B: { enabled: true } }
    store.listReady = true
    await d.handleSaveSnapshot()
    expect(post).not.toHaveBeenCalled()
    d.systemStore.rotationHealth = {}
    expect(d.canSaveSnapshot.value).toBe(true)
    store.accounts = [row('A', false), row('B', false)]
    expect(d.snapshotChanges.value).toEqual({ added: '', removed: 'A' })
    d.reviewSnapshot()
    await d.handleSaveSnapshot()
    expect(post.mock.calls[0]?.[0].expected_account_ids).toEqual([])
  } finally { stop() }
})

test('snapshot text matches server trimming without altering interior whitespace', async () => {
  const { d, post, stop } = setup()
  try {
    d.snapshotName.value = ' \u0085 '
    await d.handleSaveSnapshot()
    expect(post).not.toHaveBeenCalled()
    d.snapshotName.value = '\u0085 A\u0085B \u0085'
    d.snapshotDesc.value = ' \u0085 n  o \u0085 '
    await d.handleSaveSnapshot()
    expect(post.mock.calls[0]?.[0]).toMatchObject({ name: 'A\u0085B', description: 'n  o' })
  } finally { stop() }
})

test('use the full pool irrespective of grouping, order, names and disabled rows', async () => {
  const { d, post, preset, stop } = setup(false)
  try {
    d.accountsStore.accounts = [row('A'), row('B', false), row('C')]
    d.accountsStore.listReady = true
    d.selectedGroupKey.value = 'group:A'
    d.accountsStore.accounts = [{ ...row('C'), name: 'renamed' }, row('A')]
    post.mockResolvedValueOnce({ ...preset, account_ids: ['C', 'A'] })
    await d.handleSaveSnapshot()
    expect(post.mock.calls[0]?.[0].expected_account_ids).toEqual(['A', 'C'])
    expect(d.snapshotModalOpen.value).toBe(false)
  } finally { stop() }
})

test('equal-count swaps before submission and after review each require explicit acknowledgement', async () => {
  const { d, post, preset, stop } = setup(false)
  try {
    d.accountsStore.accounts = [row('A'), row('B')]
    d.accountsStore.listReady = true
    for (const [old, current] of [['A', 'C'], ['C', 'D']]) {
      d.accountsStore.accounts = [row('B'), row(current)]
      expect(d.snapshotChanges.value).toEqual({ added: current, removed: old })
      await d.handleSaveSnapshot()
      expect(d.canSaveSnapshot.value).toBe(false)
      d.reviewSnapshot()
      expect(post).not.toHaveBeenCalled()
      expect(d.canSaveSnapshot.value).toBe(true)
    }
    post.mockResolvedValueOnce({ ...preset, account_ids: ['B', 'D'] })
    await d.handleSaveSnapshot()
    expect(post.mock.calls).toEqual([[{
      request_id: expect.stringMatching(/^[a-f0-9]{32}$/), name: 'A', description: 'note', expected_account_ids: ['B', 'D'],
    }]])
  } finally { stop() }
})

test('a conflict needs a fresh account read, not a late poll or a successful rotation report', async () => {
  const { d, post, list, stop } = setup()
  const old = gate<Account[]>()
  const accounts = spyOn(accountsApi, 'list').mockReturnValueOnce(old.promise)
    .mockRejectedValueOnce(new Error('503')).mockResolvedValue([row('C')])
  spyOn(accountsApi, 'getActive').mockResolvedValue(null)
  spyOn(systemApi, 'getRotation').mockResolvedValue({ enabled: true, mode: '', accounts: {} })
  try {
    const stale = d.accountsStore.fetchAll('join')
    post.mockRejectedValueOnce(conflict())
    await d.handleSaveSnapshot()
    expect(accounts).toHaveBeenCalledTimes(2)
    expect(accounts.mock.calls[0]?.[0]?.aborted).toBe(true)
    old.resolve([])
    await stale
    d.reviewSnapshot()
    await d.handleSaveSnapshot()
    expect(d.accountsStore.listReady).toBe(false)
    expect(list).not.toHaveBeenCalled()
    expect(post).toHaveBeenCalledTimes(1)
    await d.readPool()
    expect(d.snapshotChanges.value).toEqual({ added: 'C', removed: '' })
    d.reviewSnapshot()
    expect(d.canSaveSnapshot.value).toBe(true)
    expect(post).toHaveBeenCalledTimes(1)
  } finally { stop() }
})

test('conflict on an earlier note preserves input made in flight, without retrying on refresh', async () => {
  const { d, post, stop } = setup()
  const held = gate<AccountPreset>()
  post.mockReturnValueOnce(held.promise)
  spyOn(accountsApi, 'list').mockResolvedValue([row('A')])
  spyOn(accountsApi, 'getActive').mockResolvedValue(null)
  spyOn(systemApi, 'getRotation').mockResolvedValue({ enabled: true, mode: '', accounts: {} })
  try {
    const pending = d.handleSaveSnapshot()
    d.snapshotDesc.value = ' new note '
    held.reject(conflict())
    await pending
    expect([d.snapshotModalOpen.value, d.snapshotName.value, d.snapshotDesc.value]).toEqual([true, ' A ', ' new note '])
    expect(d.snapshotChanges.value).toEqual({ added: 'A', removed: '' })
    d.reviewSnapshot()
    expect(post).toHaveBeenCalledTimes(1)
  } finally { stop() }
})

test('an old session conflict must not invalidate or fetch the new account list', async () => {
  const { d, post, stop } = setup()
  const held = gate<AccountPreset>()
  const read = spyOn(accountsApi, 'list')
  post.mockReturnValueOnce(held.promise)
  try {
    const pending = d.handleSaveSnapshot()
    setToken(getToken())
    d.accountsStore.syncReadSession()
    expect(d.accountsStore.listReady).toBe(false)
    d.accountsStore.listReady = true
    held.reject(conflict())
    await pending
    expect(read).not.toHaveBeenCalled()
    expect(d.accountsStore.listReady).toBe(true)
  } finally { stop() }
})

test.each([404, 405])('an older server (%i) cannot silently accept an unconditional save', async status => {
  const { d, post, list, stop } = setup()
  try {
    post.mockRestore()
    const fetch = spyOn(globalThis, 'fetch').mockResolvedValue(Response.json({}, { status }))
    await d.handleSaveSnapshot()
    expect(fetch).toHaveBeenCalledTimes(1)
    expect(fetch.mock.calls[0]?.[0]).toBe('/api/accounts/presets/snapshot/once')
    expect(fetch.mock.calls[0]?.[1]?.method).toBe('POST')
    const body = JSON.parse(String(fetch.mock.calls[0]?.[1]?.body))
    expect(body).toEqual({ request_id: expect.stringMatching(/^[a-f0-9]{32}$/), name: 'A', description: 'note', expected_account_ids: [] })
    expect(list).not.toHaveBeenCalled()
    expect(d.snapshotModalOpen.value).toBe(true)
    expect(useToastStore().toasts.at(-1)?.message).toContain('不支持')
  } finally { stop() }
})

test.each([{}, { account_ids: ['A', 'B'] }, { account_ids: ['C', 'C'] },
  { id: 'other' }, { name: 'other' }, { description: 'other' }, { is_system: true }, { target_groups: ['all'] },
  { target_groups: '' }, { target_tiers: { length: 0 } }])(
  'an incomplete or mismatched 200 response is not a successful snapshot: %p', async fields => {
    const { d, post, list, preset, stop } = setup(false)
    try {
      post.mockRestore()
      d.accountsStore.accounts = [row('A'), row('C')]
      d.accountsStore.listReady = true
      const fetch = spyOn(globalThis, 'fetch').mockImplementation(async (_, init) => {
        const req = JSON.parse(String(init?.body))
        return Object.keys(fields).length
          ? Response.json({ ...preset, id: 'preset_' + req.request_id, account_ids: ['A', 'C'], ...fields })
          : new Response('')
      })
      await d.handleSaveSnapshot()
      expect(fetch).toHaveBeenCalledTimes(1)
      expect(list).not.toHaveBeenCalled()
      expect(d.snapshotModalOpen.value).toBe(true)
      expect(useToastStore().toasts.at(-1)?.message).toContain('未能确认')
    } finally { stop() }
  },
)

test.each(['unchanged', 'whitespace', 'edit back', 'new name', 'new note', 'new list', 'new session', 'reopen'])(
  'manual retry after a lost receipt: %s', async change => {
    const { d, post, list, stop } = setup(false)
    try {
      d.accountsStore.accounts = [row('A'), row('B')]
      d.accountsStore.listReady = true
      post.mockRestore()
      const requests: Record<string, unknown>[] = []
      spyOn(globalThis, 'fetch').mockImplementation(async (_, init) => {
        const body = JSON.parse(String(init?.body))
        requests.push(body)
        if (requests.length === 1) throw new TypeError('Failed to fetch')
        return Response.json({
          id: 'preset_' + body.request_id, name: body.name, description: body.description,
          action: 'snapshot', account_ids: body.expected_account_ids.toReversed(),
          target_groups: [], target_tiers: [], is_system: false,
        })
      })
      await d.handleSaveSnapshot()
      expect(d.snapshotModalOpen.value).toBe(true)
      expect(list).not.toHaveBeenCalled()
      d.accountsStore.accounts = [row('B'), row('A')]
      if (change === 'whitespace') d.snapshotName.value = 'A'
      if (change === 'edit back') { d.snapshotDesc.value = 'another'; d.snapshotDesc.value = 'note' }
      if (change === 'new name') d.snapshotName.value = 'changed'
      if (change === 'new note') d.snapshotDesc.value = 'changed'
      if (change === 'new list') {
        d.accountsStore.accounts = [row('C'), row('B')]
        await d.handleSaveSnapshot()
        expect(requests).toHaveLength(1)
        d.reviewSnapshot()
      }
      if (change === 'new session') setToken(getToken())
      if (change === 'reopen') { d.snapshotModalOpen.value = false; d.snapshotModalOpen.value = true }
      await d.handleSaveSnapshot()
      expect(requests).toHaveLength(2)
      for (const req of requests) expect(req.request_id).toMatch(/^[a-f0-9]{32}$/)
      expect(requests[0]!.request_id === requests[1]!.request_id)
        .toBe(['unchanged', 'whitespace', 'edit back'].includes(change))
      expect(d.snapshotModalOpen.value).toBe(false)
      expect(list).toHaveBeenCalledTimes(1)
    } finally { stop() }
  },
)
