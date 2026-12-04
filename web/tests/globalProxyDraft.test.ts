import { afterEach, expect, mock, spyOn, test } from 'bun:test'
import { plugin } from 'bun'
import { createPinia } from 'pinia'
import { createRenderer, h, nextTick } from 'vue'
import { compileScript, parse } from 'vue/compiler-sfc'
import { operationsApi } from '../src/api/operations.ts'
import { useToastStore } from '../src/stores/toast.ts'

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
afterEach(() => { unmount?.(); mock.restore() })

async function form() {
  const input = { value: '' }, select = { value: 'auto' }
  class Host {
    constructor(readonly tag: string) {}
    parent: Host | null = null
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
    createText: () => new Host(''), createComment: () => new Host(''), remove() {}, setText() {}, setElementText() {},
  })
  const read = spyOn(operationsApi, 'proxies').mockResolvedValue(status)
  const app = renderer.createApp(Page)
  app.use(createPinia()); app.component('RouterLink', { render: () => null }); app.mount(new Host('root'))
  unmount = () => app.unmount()
  await nextTick(); read.mockClear() // Ignore the normal initial read.
  const form = nodes.find(n => n.tag === 'form')!, field = nodes.find(n => n.tag === 'proxy-field')!
  const button = nodes.find(n => n.tag === 'button' && n.props.type === 'submit')!
  const edit = async (raw: string, type = 'http', composed = raw.trim()) => {
    input.value = raw; select.value = type
    form.fire('onInput', { target: input }); form.fire('onChange', { target: select })
    field.fire('onUpdate:modelValue', composed); await nextTick()
  }
  await edit(a)
  return { read, edit, model: () => field.props.modelValue, saving: () => button.props.loading,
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
