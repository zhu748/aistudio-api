import { afterEach, expect, mock, spyOn, test } from 'bun:test'
import { plugin } from 'bun'
import { createPinia } from 'pinia'
import { createRenderer, defineComponent, h } from 'vue'
import { compileScript, parse } from 'vue/compiler-sfc'
import { accountsApi } from '../src/api/accounts.ts'
import type { AccountPreset } from '../src/types/accounts.ts'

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
function setup() {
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
    expect(post.mock.calls).toEqual(Array(2).fill([{ name: 'A', description: 'note' }]))
    expect([d.snapshotModalOpen.value, d.snapshotName.value, d.snapshotDesc.value]).toEqual([false, '', ''])
    d.snapshotModalOpen.value = true; d.snapshotName.value = '   '
    await d.handleSaveSnapshot()
    expect(post).toHaveBeenCalledTimes(2)
    d.snapshotName.value = ' A '; d.snapshotDesc.value = ' note '
    await d.handleSaveSnapshot()
    expect(post).toHaveBeenCalledTimes(3) // Another intentional same-name snapshot is valid.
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
