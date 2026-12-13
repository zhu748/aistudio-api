import { afterEach, expect, mock, spyOn, test } from 'bun:test'
import { plugin } from 'bun'
import { createPinia, disposePinia } from 'pinia'
import { createRenderer, h, nextTick, reactive, ref } from 'vue'
import { compileScript, parse } from 'vue/compiler-sfc'
import { setToken } from '../src/api/client.ts'
import { systemApi } from '../src/api/system.ts'
import { useApiKeyWrites } from '../src/stores/apiKeyWrites.ts'
import { useToastStore } from '../src/stores/toast.ts'
import type { ApiKeyItem } from '../src/types/system.ts'

// Run the actual settings card setup; settle mutation and follow-up reads independently.
plugin({ name: 'key-draft-test', setup(build) {
  build.onLoad({ filter: /.*/, namespace: 'key-draft-card' }, async () => {
    const path = `${import.meta.dir}/../src/components/settings/ApiKeyManagerCard.vue`
    const { descriptor } = parse(await Bun.file(path).text(), { filename: path })
    return { contents: compileScript(descriptor, { id: 'key-draft-card' }).content, loader: 'ts' }
  })
  build.onResolve({ filter: /\.vue$/ }, ({ path, importer }) =>
    importer === 'key-draft-card:card' ? { path, namespace: 'key-draft-child' } : undefined)
  build.onLoad({ filter: /.*/, namespace: 'key-draft-child' }, () => ({ contents: 'export default {}', loader: 'js' }))
} })
const { default: Card } = await import('key-draft-card:card')

const a: ApiKeyItem = { id: 'one', name: 'A', key: 'fake-a' }
const b: ApiKeyItem = { id: 'two', name: 'B', key: 'fake-b' }
const ack = { ...a, name: 'saved' }
const renderer = createRenderer<object, object>({
  createElement: () => ({}), createText: () => ({}), createComment: () => ({}),
  insert() {}, remove() {}, setText() {}, setElementText() {}, patchProp() {},
  parentNode: () => null, nextSibling: () => null,
})

let cleanup: () => void
afterEach(() => {
  cleanup?.()
  mock.restore()
  setToken('')
})

async function mount() {
  const list = spyOn(systemApi, 'listApiKeys').mockResolvedValue([a, b])
  const create = spyOn(systemApi, 'createApiKey').mockResolvedValue(ack)
  const rename = spyOn(systemApi, 'updateApiKeyName').mockResolvedValue(ack)
  const pinia = createPinia()
  const route = ref(0)
  const props = reactive({ visible: true })
  let state!: ReturnType<typeof Card.setup>
  const fixture = { setup() {
    state = Card.setup(props, { expose() {} })
    return () => h('div')
  } }
  const app = renderer.createApp({ render: () => h(fixture, { key: route.value }) }).use(pinia)
  app.mount({})
  cleanup = () => { app.unmount(); disposePinia(pinia) }
  await nextTick()
  list.mockClear()

  return {
    list, create, rename, props, writes: useApiKeyWrites(pinia),
    toasts: () => useToastStore(pinia).toasts.map(t => t.type),
    remount: async () => { route.value++; await nextTick() },
    open(mode: string, item = a) {
      const isCreate = mode === 'create'
      if (isCreate) state.openCreateModal()
      else state.openEditModal(item)
      const name = isCreate ? state.newKeyName : state.editKeyNameInput
      name.value = ' saved '
      return {
        name, custom: state.customKeyValue, busy: state.saving,
        open: isCreate ? state.createModalOpen : state.editModalOpen,
        submit: isCreate ? state.handleCreateKey : state.handleSaveEditName,
        write: isCreate ? create : rename,
      }
    },
  }
}

for (const mode of ['create', 'rename']) {
  test(`${mode}: repeated clicks cannot save twice; the receipt leaves the next draft intact`, async () => {
    const ui = await mount()
    const first = ui.open(mode)
    const receipt = Promise.withResolvers<ApiKeyItem>()
    first.write.mockReturnValueOnce(receipt.promise)
    const saving = first.submit()
    await first.submit()
    expect(first.busy.value).toBe(true)
    expect(first.write.mock.calls).toEqual(mode === 'create'
      ? [[{ name: 'saved', key: undefined }]] : [[a.id, { name: 'saved' }]])
    first.open.value = false
    const next = ui.open(mode, b)
    next.name.value = 'new draft'
    await next.submit()
    expect(next.write).toHaveBeenCalledTimes(1)
    receipt.resolve(ack)
    await saving
    expect(next.open.value).toBe(true)
    expect(next.name.value).toBe('new draft')
    expect(ui.list).toHaveBeenCalledTimes(1)
    expect(ui.toasts()).toEqual(['success'])
    await next.submit()
    expect(next.open.value).toBe(false)
    expect(next.write).toHaveBeenCalledTimes(2)
  })

  test(`${mode}: edits within the same dialog survive, even if the user restores the original value`, async () => {
    const ui = await mount()
    const input = ui.open(mode)
    const saving = input.submit()
    if (mode === 'create') input.custom.value = 'draft-custom-value'
    else { input.name.value = 'temporary'; input.name.value = ' saved ' }
    await saving
    expect(input.open.value).toBe(true)
    if (mode === 'create') expect(input.custom.value).toBe('draft-custom-value')
  })

  test(`${mode}: on error keep the draft and allow an explicit retry`, async () => {
    const ui = await mount()
    const input = ui.open(mode)
    input.write.mockRejectedValueOnce(new Error('local test failure'))
    await input.submit()
    expect(input.open.value).toBe(true)
    expect(input.name.value).toBe(' saved ')
    expect(ui.list).not.toHaveBeenCalled()
    expect(ui.toasts()).toEqual(['error'])
    await input.submit()
    expect(input.open.value).toBe(false)
    expect(input.write).toHaveBeenCalledTimes(2)
  })
}

test('reopening settings waits for an ongoing mutation and reloads only the mounted list on success', async () => {
  const ui = await mount()
  const receipt = Promise.withResolvers<ApiKeyItem>()
  ui.create.mockReturnValueOnce(receipt.promise)
  const saving = ui.open('create').submit()
  await ui.remount()
  const current = ui.open('rename')
  expect(current.busy.value).toBe(true)
  await current.submit()
  expect(ui.rename).not.toHaveBeenCalled()
  expect(ui.list).toHaveBeenCalledTimes(1)
  receipt.resolve(ack)
  await saving
  expect(ui.list).toHaveBeenCalledTimes(2)
  expect(ui.toasts()).toEqual([])
  expect(current.open.value).toBe(true)
  expect(current.busy.value).toBe(false)
})

test('after a tab switch a successful write defers the list reload until visible', async () => {
  const ui = await mount()
  const saving = ui.open('rename').submit()
  ui.props.visible = false
  await saving
  expect(ui.writes.revision).toBe(1)
  expect(ui.list).not.toHaveBeenCalled()
  ui.props.visible = true
  await nextTick()
  expect(ui.list).toHaveBeenCalledTimes(1)
})

test.each([false, true])('old session success=%p cannot report, refresh or unlock a new save', async success => {
  const ui = await mount()
  const old = Promise.withResolvers<ApiKeyItem>()
  const next = Promise.withResolvers<ApiKeyItem>()
  ui.rename.mockReturnValueOnce(old.promise).mockReturnValueOnce(next.promise)
  const previous = ui.open('rename').submit()
  setToken('replacement-fixture')
  await ui.remount()
  const current = ui.open('rename')
  expect(current.busy.value).toBe(false)
  const saving = current.submit()
  if (success) old.resolve(ack)
  else old.reject(new Error('old session failure'))
  await previous
  expect(ui.list).toHaveBeenCalledTimes(1)
  expect(ui.toasts()).toEqual([])
  expect(current.busy.value).toBe(true)
  expect(current.open.value).toBe(true)
  next.resolve(ack)
  await saving
  expect(current.busy.value).toBe(false)
  expect(current.open.value).toBe(false)
})
