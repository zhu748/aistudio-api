import { afterEach, expect, spyOn, test } from 'bun:test'
import { plugin } from 'bun'
import { createPinia } from 'pinia'
import { createRenderer, h, nextTick } from 'vue'
import { matchedRouteKey } from 'vue-router'
import { compileScript, parse } from 'vue/compiler-sfc'
import { systemApi } from '../src/api/system.ts'
import { useConfirm } from '../src/composables/useConfirm.ts'
import { refreshCurrentPage } from '../src/composables/usePageRefresh.ts'

// Compile the settings view, key manager and editor; stub unrelated cards and dialogs.
plugin({ name: 'settings-nav-fixture', setup(build) {
  build.onResolve({ filter: /\.vue$/ }, ({ importer, path }) =>
    (importer.endsWith('/SettingsView.vue') && !/\/(ApiKeyManagerCard|VisualConfigEditor)\.vue$/.test(path)) ||
    /\/(ApiKeyManagerCard|VisualConfigEditor|ThinkingLevelsCard)\.vue$/.test(importer)
      ? { path, namespace: 'settings-nav-card' } : undefined)
  build.onLoad({ filter: /.*/, namespace: 'settings-nav-card' }, ({ path }) => ({
    loader: 'object',
    exports: { default: { render() { return h('section', { 'data-card': path.split('/').at(-1) }, this.$slots.actions?.()) } } },
  }))
  build.onLoad({ filter: /\/(SettingsView|ApiKeyManagerCard|VisualConfigEditor|ThinkingLevelsCard)\.vue$/ }, async ({ path }) => {
    const { descriptor } = parse(await Bun.file(path).text(), { filename: path })
    return { contents: compileScript(descriptor, { id: 'settings-nav', inlineTemplate: true }).content, loader: 'ts' }
  })
} })

const { default: Page } = await import('../src/views/SettingsView.vue')

class Host {
  parent: Host | null = null
  children: Host[] = []
  props: Record<string, unknown> = {}
  style = { display: '' }
  text = ''
  get content(): string { return this.text + this.children.map(child => child.content).join('') }
  constructor(readonly tag: string, private focused: (el: Host) => void) {}
  top = 0
  getBoundingClientRect() { return { top: this.top } }
  addEventListener() {} // v-model on the visual editor's search box
  scrollIntoView() { this.top = 0 }
  focus() {
    this.focused(this)
    this.fire('onFocus', new Event('focus'))
  }

  find(predicate: (node: Host) => boolean): Host | undefined {
    if (predicate(this)) return this
    for (const child of this.children) {
      const found = child.find(predicate)
      if (found) return found
    }
  }

  querySelector(selector: string) {
    return this.find(node => selector === `#${node.props.id}`)
  }

  contains(other: Host | null) {
    return !!this.find(node => node === other)
  }

  fire(name: string, event?: unknown) {
    const handler = this.props[name]
    if (typeof handler !== 'function') throw new Error(`Missing ${name} on ${this.tag}`)
    return handler(event)
  }
}

function remove(child: Host) {
  if (!child.parent) return
  const { children } = child.parent
  children.splice(children.indexOf(child), 1)
  child.parent = null
}

let unmount: (() => void) | undefined
let restore: (() => void) | undefined
afterEach(() => { unmount?.(); restore?.() })

async function mount(component = Page) {
  let currentFocus: Host | undefined
  const node = (tag = '') => new Host(tag, el => { currentFocus = el })
  const root = node('root')
  const renderer = createRenderer<Host, Host>({
    createElement: node,
    createText: text => Object.assign(node(), { text }),
    createComment: () => node(),
    insert(child, parent, before) {
      remove(child)
      parent.children.splice(before ? parent.children.indexOf(before) : parent.children.length, 0, child)
      child.parent = parent
    },
    remove,
    patchProp(el, key, _prev, value) { el.props[key] = value },
    setText(el, text) { el.text = text },
    setElementText(el, text) { el.text = text; el.children = [] },
    parentNode: el => el.parent,
    nextSibling: el => el.parent?.children[el.parent.children.indexOf(el) + 1] ?? null,
  })
  const read = spyOn(systemApi, 'getConfig').mockResolvedValue({
    port: 8080, auth_enabled: true, web_password_set: true, proxy_configured: false, yaml_content: '', yaml_revision: null,
  })
  restore = () => read.mockRestore()
  const app = renderer.createApp(component)
  app.use(createPinia())
  app.provide(matchedRouteKey, { value: { leaveGuards: new Set() } })
  app.mount(root)
  unmount = () => app.unmount()
  await Promise.resolve()
  await nextTick()

  const tab = (key: string) => root.querySelector(`#settings-tab-${key}`)!
  const panel = (key: string) => root.querySelector(`#settings-panel-${key}`)!
  const findCard = (name: string) => root.find(el => el.props['data-card'] === `${name}.vue`)
  const keydown = async (target: Host, key: string) => {
    let prevented = false
    target.fire('onKeydown', { key, preventDefault() { prevented = true } })
    await nextTick()
    expect(prevented).toBeTrue()
  }
  return { root, tab, panel, findCard, keydown, read, focus: () => currentFocus }
}

for (const target of ['profile', 'override', 'defaults']) {
  test(`a pending ${target} confirmation cannot mutate a document replaced by a sibling save`, async () => {
    const { tab, findCard, root, read } = await mount()
    const doc = (name: string) => ({
      port: 8080, auth_enabled: true, web_password_set: true, proxy_configured: false, yaml_revision: name,
      yaml_content: `model_defaults: {profiles: [{name: ${name}}], models: {demo: {label: ${name}}}}\n`,
    })
    tab('transport').fire('onClick')
    tab('thinking').fire('onClick')
    tab('models').fire('onClick')
    await nextTick()
    const [first, next] = ['previous', 'replacement'].map(doc)
    read.mockResolvedValueOnce(first).mockResolvedValueOnce(next)
    await findCard('KeepaliveCard')!.fire('onSaved')
    await nextTick()
    const remove = () => target === 'profile' ? findCard('ProfileCard')!.fire('onDelete')
      : target === 'override' ? findCard('ModelOverrideCard')!.fire('onDelete', 'demo')
        : root.find(n => n.props.title === '重置模型分组为官方推荐规则')!.fire('onClick')
    const dialog = useConfirm()
    const pending = remove()
    expect(dialog.isOpen.value).toBe(true)
    await findCard(target === 'profile' ? 'ReconnectCard' : 'ThinkingLevelsCard')!.fire('onSaved')
    await nextTick()
    dialog.handleConfirm()
    await pending; await nextTick()
    expect(findCard('ProfileCard')!.props.profile).toEqual({ name: 'replacement' })
    expect(findCard('ModelOverrideCard')!.props.models).toEqual({ demo: { label: 'replacement' } })
    expect(read).toHaveBeenCalledTimes(3)
    const current = remove()
    dialog.handleConfirm()
    await current; await nextTick()
    if (target === 'profile') expect(findCard('ProfileCard')).toBeUndefined()
    else expect(findCard('ModelOverrideCard')!.props.models).toEqual({})
  })
}

test('manually activated tabs move focus without mounting; focus returns to selected tab stop on exit', async () => {
  const { root, tab, panel, findCard, keydown, focus, read } = await mount()
  const general = tab('general'), transport = tab('transport'), models = tab('models')
  expect(general.props['aria-selected']).toBeTrue()
  expect(general.props['aria-controls']).toBe(panel('general').props.id)
  expect(panel('transport').props['aria-labelledby']).toBe(transport.props.id)
  expect(findCard('KeepaliveCard')).toBeUndefined()

  general.focus()
  await keydown(general, 'ArrowRight')
  expect(focus()?.props.id).toBe(transport.props.id)
  expect(transport.props.tabindex).toBe(0)
  expect(general.props['aria-selected']).toBeTrue()
  expect(findCard('KeepaliveCard')).toBeUndefined()

  await keydown(transport, 'End')
  expect(focus()?.props.id).toBe(models.props.id)
  const tablist = root.find(el => el.props.role === 'tablist')!
  tablist.fire('onFocusout', { relatedTarget: null })
  await nextTick()
  expect(models.props.tabindex).toBe(-1)
  expect(general.props.tabindex).toBe(0)
  expect(read).toHaveBeenCalledTimes(1)
})

test('visited settings cards remain mounted across switches except the online update panel', async () => {
  const { tab, findCard, panel } = await mount()
  const initial = findCard('LogConfigCard')
  expect(initial).toBeDefined()

  const content = panel('general').parent!
  content.top = -300
  tab('transport').fire('onClick')
  await nextTick()
  expect(content.top).toBe(0)
  const transport = findCard('KeepaliveCard')
  expect(transport).toBeDefined()
  expect(findCard('LogConfigCard') === initial).toBeTrue()
  expect(panel('general').style.display).toBe('none')
  expect(panel('transport').style.display).not.toBe('none')

  tab('updates').fire('onClick')
  await nextTick()
  expect(findCard('OnlineUpdate')).toBeDefined()
  tab('transport').fire('onClick')
  await nextTick()
  expect(findCard('KeepaliveCard') === transport).toBeTrue()
  expect(findCard('OnlineUpdate')).toBeUndefined()
})

test('an unread key list and an empty password-protected list do not imply public access', async () => {
  const delayed = Promise.withResolvers<never[]>()
  const keys = spyOn(systemApi, 'listApiKeys').mockReturnValueOnce(delayed.promise).mockResolvedValue([])
  try {
    const { tab, panel } = await mount()
    tab('apikeys').fire('onClick')
    await nextTick()
    const card = panel('apikeys')
    expect(card.content).not.toContain('开放访问状态')
    expect(card.content).toContain('正在读取')
    delayed.reject(new Error('offline'))
    await new Promise(resolve => setImmediate(resolve))
    expect(card.content).toContain('读取失败')
    expect(await refreshCurrentPage()).toBe(true)
    expect(card.content).toContain('模型接口仍需鉴权')
    expect(card.content).not.toContain('开放访问状态')
    tab('general').fire('onClick')
    await nextTick()
    await refreshCurrentPage()
    expect(keys).toHaveBeenCalledTimes(2)
  } finally { keys.mockRestore() }
})

test('a key deletion reloads the shared YAML revision and supersedes a pre-delete key list', async () => {
  const first = [{ name: 'fixture', id: 'mockid', key: 'mock-value', masked: true }]
  const delayed = Promise.withResolvers<typeof first>()
  const keys = spyOn(systemApi, 'listApiKeys').mockResolvedValueOnce(first)
    .mockReturnValueOnce(delayed.promise).mockResolvedValue([])
  const del = spyOn(systemApi, 'deleteApiKey').mockResolvedValue({ ok: true })
  try {
    const { tab, panel, read } = await mount()
    tab('apikeys').fire('onClick')
    await new Promise(resolve => setImmediate(resolve))
    const card = panel('apikeys')
    const refresh = refreshCurrentPage()
    const deleted = card.find(n => n.props.title === '删除 API Key')!.fire('onClick')
    useConfirm().handleConfirm()
    await new Promise(resolve => setImmediate(resolve))
    delayed.resolve(first)
    await Promise.all([deleted, refresh])
    await nextTick()
    expect(del).toHaveBeenCalledWith('mockid')
    expect(read).toHaveBeenCalledTimes(3)
    expect(card.content).toContain('模型接口仍需鉴权')
    expect(card.content).not.toContain('fixture')
  } finally { keys.mockRestore(); del.mockRestore() }
})

test('the lock filter counts only effective locks and keeps pending edits; inactive locks can be switched off', async () => {
  const { default: Card } = await import('../src/components/settings/ThinkingLevelsCard.vue')
  const row = { displayName: 'test', supportedLevels: [1, 3], defaultLevel: null, source: 'default' as const,
    level: null, locked: null, effectiveLevel: null, effectiveLocked: false,
    isImageModel: false, isVideoModel: false, isAudioModel: false }
  const models = [
    { ...row, id: 'cleared', level: 'HIGH', locked: true },
    { ...row, id: 'orphan', locked: true },
    { ...row, id: 'budget', effectiveLocked: true },
    { ...row, id: 'blank' },
    { ...row, id: 'choice', level: 'HIGH', effectiveLevel: 'HIGH', source: 'model' as const },
  ]
  const read = spyOn(systemApi, 'getThinkingLevelsConfig').mockResolvedValue({ models, unlisted: [] })
  const save = spyOn(systemApi, 'updateThinkingLevelsConfig').mockResolvedValue({ ok: true, models, unlisted: [] })
  try {
    const { root, findCard } = await mount(Card)
    const filter = findCard('SegmentedControl')!
    const item = (id: string) => root.find(node => node.tag === 'tr' && node.content.includes(id))
    const toggle = (id: string) => item(id)!.find(node => node.props.role === 'switch')!
    expect(filter.props.options).toContainEqual({ value: 'locked', label: '已锁定', count: 1 })
    filter.fire('onUpdate:modelValue', 'locked')
    await nextTick()
    expect(item('budget')).toBeDefined()
    expect(Boolean(item('cleared'))).toBe(false)
    expect(Boolean(item('orphan'))).toBe(false)
    filter.fire('onUpdate:modelValue', 'all')
    await nextTick()
    expect(item('cleared')?.content).toContain('未生效')
    expect(item('budget')?.content).not.toContain('未生效')
    expect(toggle('blank').props.disabled).toBe(true)
    expect(toggle('orphan').props.disabled).toBe(false)
    expect(toggle('budget').props.disabled).toBe(false)
    toggle('orphan').fire('onClick')
    toggle('choice').fire('onClick')
    filter.fire('onUpdate:modelValue', 'locked')
    await nextTick()
    expect(toggle('choice').props['aria-checked']).toBe(true)
    expect(toggle('orphan').props['aria-checked']).toBe(false)
    await root.find(node => node.props.variant === 'primary')!.fire('onClick')
    expect(save.mock.calls).toEqual([[{ models: [{ model: 'orphan', locked: false }, { model: 'choice', locked: true }] }]])
  } finally { read.mockRestore(); save.mockRestore() }
})
