import { installGlobals } from './browserGlobals.ts'
import { afterEach, expect, spyOn, test } from 'bun:test'
import { plugin } from 'bun'
import { createPinia } from 'pinia'
import { createRenderer, h, isVNode, nextTick, ref, shallowReactive, shallowRef, type Component } from 'vue'
import { matchedRouteKey, routeLocationKey } from 'vue-router'
import { createSettingsReturn, provideSettingsReturn } from '../src/composables/settingsReturn.ts'
import { compileScript, parse } from 'vue/compiler-sfc'
import { systemApi } from '../src/api/system.ts'
import { parseConfig } from '../src/components/config/configYamlDraft.ts'
import { operationsApi } from '../src/api/operations.ts'
import { ApiError, getToken, setToken } from '../src/api/client.ts'
import { useToastStore } from '../src/stores/toast.ts'
import { useConfirm } from '../src/composables/useConfirm.ts'
import { refreshCurrentPage, refreshSuperseded, useRefreshFeedback } from '../src/composables/usePageRefresh.ts'

// Compile the settings view, key manager and editor; tests can opt into real sibling cards.
const siblings = new Map<string, Component>()
plugin({ name: 'settings-nav-fixture', setup(build) {
  build.onResolve({ filter: /\.vue$/ }, ({ importer, path }) =>
    (importer.endsWith('/SettingsView.vue') && !/\/(ApiKeyManagerCard|VisualConfigEditor)\.vue$/.test(path)) ||
    (/\/(ProfileCard|ModelOverrideCard)\.vue$/.test(importer) && !path.endsWith('/AddModelOverride.vue')) ||
    /\/(ApiKeyManagerCard|VisualConfigEditor|AddModelOverride|ThinkingLevelsCard|ReconnectCard|KeepaliveCard|LogConfigCard|ConfigInput|ConfigSelect|ConfigTagList)\.vue$/.test(importer)
      ? { path, namespace: 'settings-nav-card' } : undefined)
  build.onLoad({ filter: /.*/, namespace: 'settings-nav-card' }, ({ path }) => ({
    loader: 'object',
    exports: { default: { inject: ['siblings'], render() {
      const name = path.split('/').at(-1)!
      const card = this.siblings.get(name)
      return card ? h(card) : h('section', { 'data-card': name }, name === 'Button.vue' ? this.$slots.default?.() : this.$slots.actions?.())
    } } },
  }))
  build.onLoad({ filter: /\/(SettingsView|ApiKeyManagerCard|VisualConfigEditor|ProfileCard|ModelOverrideCard|AddModelOverride|ThinkingLevelsCard|ReconnectCard|KeepaliveCard|LogConfigCard|ConfigInput|ConfigSelect|ConfigTagList)\.vue$/ }, async ({ path }) => {
    const { descriptor } = parse(await Bun.file(path).text(), { filename: path })
    return { contents: compileScript(descriptor, { id: 'settings-nav', inlineTemplate: true }).content, loader: 'ts' }
  })
} })

const { default: Page } = await import('../src/views/SettingsView.vue')

class Host extends EventTarget {
  parent: Host | null = null
  children: Host[] = []
  props: Record<string, unknown> = {}
  style = { display: '' }
  text = ''
  get content(): string { return this.text + this.children.map(child => child.content).join('') }
  constructor(readonly tag: string, private focused: (el: Host) => void) { super() }
  scrollLeft = 0
  scrollTop = 0
  top = 0
  getBoundingClientRect() { return { top: this.top } }
  headerBottom = 0
  get scrollPadding() { return this.headerBottom ? 96 : 0 }
  get ownerDocument() {
    return {
      querySelector: (selector: string) => selector === 'header.sticky' && this.headerBottom
        ? { getBoundingClientRect: () => ({ bottom: this.headerBottom }) } : null,
      defaultView: {
        getComputedStyle: () => ({ scrollPaddingTop: this.scrollPadding ? this.scrollPadding + 'px' : 'auto' }),
        scrollBy: ({ top }: { top: number }) => { this.top -= top },
      },
    }
  }
  value = ''
  selectionStart = 0
  selectionEnd = 0
  selectionDirection = 'none'
  setSelectionRange(start: number, end: number, direction = 'none') {
    this.selectionStart = start
    this.selectionEnd = end
    this.selectionDirection = direction
  }
  setRangeText(text: string, start: number, end: number, mode: string) {
    this.value = this.value.slice(0, start) + text + this.value.slice(end)
    if (mode === 'end') this.setSelectionRange(start + text.length, start + text.length)
  }
  getRootNode() { return this }
  type(value: string) {
    this.value = value
    this.dispatchEvent(new Event('input'))
    if (this.props.onInput) this.fire('onInput', { target: this })
  }
  scrollIntoView() { this.top = this.scrollPadding }
  focus() {
    this.focused(this)
    if (this.props.onFocus) this.fire('onFocus', new Event('focus'))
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
afterEach(() => { unmount?.(); restore?.(); siblings.clear() })

async function mount(component: Component = Page, props: Record<string, unknown> = {}, nav?: ReturnType<typeof settingsHistory>) {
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
    patchProp(el, key, _prev, value) {
      el.props[key] = value
      if (el.tag === 'input' && key === 'value') el.value = String(value)
    },
    setText(el, text) { el.text = text },
    setElementText(el, text) { el.text = text; el.children = [] },
    parentNode: el => el.parent,
    nextSibling: el => el.parent?.children[el.parent.children.indexOf(el) + 1] ?? null,
  })
  const read = spyOn(systemApi, 'getConfig').mockResolvedValue({
    port: 8080, auth_enabled: true, web_password_set: true, proxy_configured: false, yaml_content: '', yaml_revision: null,
  })
  restore = () => { read.mockRestore(); nav?.dispose() }
  const reports: boolean[] = []
  let bar: ReturnType<typeof useRefreshFeedback> | undefined
  const route = ref(0)
  const app = renderer.createApp({
    setup() {
      const entry = nav && provideSettingsReturn(nav.slot)
      if (nav && entry) bar = useRefreshFeedback([() => nav.route.name, entry.key, entry.active], ok => reports.push(ok))
      return () => nav?.route.name === 'accounts' ? null : h(component, { ...props, key: entry?.key.value ?? route.value })
    },
  })
  if (nav) app.provide(routeLocationKey, nav.route)
  app.use(createPinia())
  app.provide('siblings', siblings)
  const guards = { leaveGuards: new Set(), updateGuards: new Set() }
  app.provide(matchedRouteKey, { value: guards })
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
  return { root, tab, panel, findCard, keydown, read, reports, bar, focus: () => currentFocus,
    guards, remount: async () => { route.value++; await nextTick(); await settingsTick() },
  }
}

for (const target of ['profile', 'override', 'defaults']) {
  test(`a pending ${target} confirmation cannot mutate a document replaced by a sibling save`, async () => {
    const { tab, findCard, root, read } = await mount()
    const doc = (name: string) => ({
      port: 8080, auth_enabled: true, web_password_set: true, proxy_configured: false, yaml_revision: (name === 'previous' ? 'a' : 'b').repeat(64),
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

// The layout outlives the routed page. A new query object also represents
// a direct browser jump between distinct entries with identical URLs.
function settingsHistory() {
  const previous = Object.getOwnPropertyDescriptor(globalThis, 'window')
  const history = { state: { position: 1, current: '/settings' } }
  const scrolled: number[] = []
  const viewport = Object.assign(new EventTarget(), {
    history, scrollY: 0, scrollTo({ top }: { top: number }) { scrolled.push(top) },
  })
  Object.defineProperty(globalThis, 'window', { configurable: true, value: viewport })
  const route = shallowReactive({ name: 'settings', fullPath: '/settings', query: {} })
  const slot = createSettingsReturn()
  return {
    route, slot, scrolled, viewport,
    async go(position: number, path = '/settings', push = false) {
      slot.commit(position, push ? history.state.position : position)
      history.state = { position, current: path }
      route.fullPath = path
      route.name = path === '/accounts' ? 'accounts' : 'settings'
      route.query = {}
      await nextTick()
      viewport.scrollY = 0 // router reset against the loading placeholder
      await settingsTick()
    },
    dispose() {
      if (previous) Object.defineProperty(globalThis, 'window', previous)
      else Reflect.deleteProperty(globalThis, 'window')
    },
  }
}

test.each([
  ['thinking', 'ThinkingLevelsCard'],
  ['transport', 'KeepaliveCard'],
  ['updates', 'OnlineUpdate'],
])('Back reopens only the active %s category, not the focused tab or visited cards', async (key, card) => {
  const nav = settingsHistory()
  const { tab, panel, findCard, read, keydown } = await mount(Page, {}, nav)
  tab(key).fire('onClick')
  await nextTick()
  const initial = findCard(card)
  expect(initial).toBeDefined()
  await keydown(tab(key), 'Home')
  expect(tab('general').props.tabindex).toBe(0)
  await nav.go(2, '/accounts', true)
  expect(tab(key)).toBeUndefined()
  await nav.go(1)
  expect(tab(key).props['aria-selected']).toBeTrue()
  expect(tab(key).props.tabindex).toBe(0)
  expect(tab('general').props.tabindex).toBe(-1)
  expect(panel(key).style.display).not.toBe('none')
  expect(findCard('LogConfigCard')).toBeUndefined()
  expect(findCard(card)).toBeDefined()
  expect(findCard(card) === initial).toBeFalse()
  expect(read).toHaveBeenCalledTimes(2)
  expect(await refreshCurrentPage()).toBeTrue()
  expect(read).toHaveBeenCalledTimes(3)
  expect(tab(key).props['aria-selected']).toBeTrue()
  tab('general').fire('onClick')
  await nextTick()
  expect(findCard('LogConfigCard')).toBeDefined()
})

test('identical settings URLs have independent categories, including direct jumps and a new branch', async () => {
  const nav = settingsHistory()
  const { tab, read, findCard } = await mount(Page, {}, nav)
  tab('thinking').fire('onClick')
  await nav.go(2, '/accounts', true)
  await nav.go(3, '/settings', true)
  expect(tab('general').props['aria-selected']).toBeTrue()
  tab('updates').fire('onClick')
  await nextTick()
  await nav.go(1)
  expect(tab('thinking').props['aria-selected']).toBeTrue()
  expect(findCard('OnlineUpdate')).toBeUndefined()
  tab('transport').fire('onClick')
  await nav.go(3)
  expect(tab('updates').props['aria-selected']).toBeTrue()
  await nav.go(1)
  expect(tab('transport').props['aria-selected']).toBeTrue()
  expect(read).toHaveBeenCalledTimes(5) // Each distinct visit must read its own configuration.
  await nav.go(2, '/accounts')
  await nav.go(3, '/settings', true)
  expect(tab('general').props['aria-selected']).toBeTrue()
  await nav.go(2, '/accounts')
  await nav.go(1)
  expect(tab('transport').props['aria-selected']).toBeTrue()
})

test('both leaving and jumping to another settings entry protect a dirty editor', async () => {
  const nav = settingsHistory()
  const { tab, panel, guards } = await mount(Page, {}, nav)
  tab('models').fire('onClick')
  await nextTick()
  panel('models').find(n => n.props['data-card'] === 'SegmentedControl.vue')!.fire('onUpdate:modelValue', 'yaml')
  await nextTick()
  const editor = panel('models').find(n => n.tag === 'textarea')!
  editor.type('name: unsaved')
  await nextTick()
  const dialog = useConfirm()
  for (const group of [guards.leaveGuards, guards.updateGuards]) {
    expect(group.size).toBe(1)
    const [guard] = group
    const result = guard()
    expect(dialog.isOpen.value).toBeTrue()
    dialog.handleCancel()
    expect(await result).toBeFalse()
    expect(editor.value).toContain('unsaved')
  }
  const [jump] = guards.updateGuards
  const accepted = jump()
  dialog.handleConfirm()
  expect(await accepted).toBeTrue()
  await nav.go(3, '/settings', true)
  expect(tab('general').props['aria-selected']).toBeTrue()
  await nav.go(1)
  expect(tab('models').props['aria-selected']).toBeTrue()
  expect(panel('models').find(n => n.tag === 'textarea')).toBeUndefined()
})

test('a retired session cannot block the login redirect with its old YAML draft', async () => {
  const nav = settingsHistory()
  const { tab, panel, guards } = await mount(Page, {}, nav)
  tab('models').fire('onClick')
  await nextTick()
  panel('models').find(n => n.props['data-card'] === 'SegmentedControl.vue')!.fire('onUpdate:modelValue', 'yaml')
  await nextTick()
  const editor = panel('models').find(n => n.tag === 'textarea')!
  editor.type('name: unsaved')
  await nextTick()

  const token = getToken()
  const dialog = useConfirm()
  try {
    // A 401 or explicit logout retires the old editor before navigating to /login.
    setToken('')
    const [leave] = guards.leaveGuards
    const result = leave()
    expect(dialog.isOpen.value).toBeFalse()
    expect(await result).toBeTrue()
  } finally {
    dialog.handleCancel()
    setToken(token)
  }
})

test('a failed read does not reset a restored editor; retry uses the latest config', async () => {
  const nav = settingsHistory()
  const { tab, panel, read } = await mount(Page, {}, nav)
  tab('models').fire('onClick')
  await nav.go(2, '/accounts', true)
  read.mockRejectedValueOnce(new Error('offline'))
  await nav.go(1)
  expect(tab('models').props['aria-selected']).toBeTrue()
  expect(panel('models').content).toContain('暂时无法读取配置')
  expect(await refreshCurrentPage()).toBeTrue()
  await nextTick()
  expect(panel('models').content).not.toContain('暂时无法读取配置')
  expect(tab('models').props['aria-selected']).toBeTrue()
  expect(read).toHaveBeenCalledTimes(3)
})

test.each(['other path', 'replacement', 'new login', 'evicted'])('%s cannot restore a previous category', async mode => {
  const nav = settingsHistory()
  const { tab } = await mount(Page, {}, nav)
  try {
    tab('updates').fire('onClick')
    await nav.go(mode === 'replacement' ? 1 : 2, '/accounts')
    if (mode === 'new login') setToken('next-session')
    if (mode === 'evicted') {
      for (let position = 3; position <= 9; position += 2) {
        await nav.go(position, '/settings', true)
        tab('transport').fire('onClick')
        await nav.go(position + 1, '/accounts', true)
      }
    }
    await nav.go(1, mode === 'other path' ? '/settings?tab=thinking' : '/settings')
    expect(tab('general').props['aria-selected']).toBeTrue()
    expect(tab('general').props.tabindex).toBe(0)
  } finally {
    if (mode === 'new login') setToken('')
  }
})

test('the same URL restores independent offsets once, after rendering the right editor', async () => {
  const nav = settingsHistory()
  const { tab, read, findCard } = await mount(Page, {}, nav)
  const rendered: string[] = []
  nav.viewport.scrollTo = ({ top }) => {
    rendered.push(top + ':' + findCard('ProfileCard')?.props.profile.name)
  }
  tab('models').fire('onClick')
  await nextTick()
  nav.viewport.scrollY = 3807
  await nav.go(2, '/accounts', true)
  await nav.go(3, '/settings', true)
  tab('models').fire('onClick')
  await nextTick()
  nav.viewport.scrollY = 450

  const first = Promise.withResolvers<typeof updated>()
  read.mockReturnValueOnce(first.promise)
  await nav.go(1)
  expect(rendered).toEqual([])
  first.resolve({ ...updated, yaml_content: 'model_defaults: {profiles: [{name: fresh}]}' })
  await settingsTick()
  expect(rendered).toEqual(['3807:fresh'])
  await refreshCurrentPage()
  expect(rendered).toHaveLength(1)
  await nav.go(3)
  expect(rendered).toEqual(['3807:fresh', '450:undefined'])
  expect(read).toHaveBeenCalledTimes(5)
})

async function returningToModels() {
  const nav = settingsHistory()
  const { tab, read } = await mount(Page, {}, nav)
  tab('models').fire('onClick')
  await nextTick()
  nav.viewport.scrollY = 5435
  await nav.go(2, '/accounts', true)
  const pending = Promise.withResolvers<typeof updated>()
  read.mockReturnValueOnce(pending.promise)
  await nav.go(1)
  expect(nav.scrolled).toEqual([])
  return { ...nav, tab, pending }
}

test('a rapid Forward and Back retains the intended offset; the displaced read cannot consume it', async () => {
  const { go, pending, scrolled } = await returningToModels()
  await go(2, '/accounts')
  pending.resolve(updated)
  await settingsTick()
  expect(scrolled).toEqual([])
  await go(1)
  expect(scrolled).toEqual([5435])
})

test.each(['wheel', 'pointerdown', 'touchstart', 'keydown', 'click', 'scroll', 'tab', 'retry', 'position', 'path', 'session'])(
  '%s retires a pending scroll before any later render', async mode => {
    const { tab, pending, scrolled, viewport } = await returningToModels()
    try {
      if (mode === 'tab') {
        tab('updates').fire('onClick')
        tab('models').fire('onClick')
      } else if (mode === 'session') setToken('other')
      else if (mode === 'position') viewport.history.state.position++
      else if (mode === 'path') viewport.history.state.current = '/settings?other'
      else if (mode === 'retry') pending.reject(new Error('offline'))
      else {
        if (mode === 'scroll') viewport.scrollY = 10
        viewport.dispatchEvent(new Event(mode))
        viewport.scrollY = 0
      }
      if (mode !== 'retry') pending.resolve(updated)
      await settingsTick()
      await refreshCurrentPage()
      expect(scrolled).toEqual([])
    } finally {
      if (mode === 'session') setToken('')
    }
  })

test.each([false, true])('key list owns its layout even if the overview fails (key read fails: %p)', async fails => {
  const nav = settingsHistory()
  const keys = spyOn(systemApi, 'listApiKeys').mockResolvedValue([])
  try {
    const { tab, read } = await mount(Page, {}, nav)
    tab('apikeys').fire('onClick')
    await settingsTick()
    nav.viewport.scrollY = 700
    await nav.go(2, '/accounts', true)
    const pending = Promise.withResolvers<never[]>()
    keys.mockReturnValueOnce(pending.promise)
    read.mockRejectedValueOnce(new Error('overview unavailable'))
    await nav.go(1)
    expect(nav.scrolled).toEqual([])
    if (fails) pending.reject(new Error('keys unavailable'))
    else pending.resolve([])
    await settingsTick()
    await refreshCurrentPage()
    expect(nav.scrolled).toEqual(fails ? [] : [700])
  } finally { keys.mockRestore() }
})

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

test.each([
  [-12, 77, 96],
  [0, 77, 96],
  [12, 77, 96],
  [76.5, 77, 96.5],
  [77, 77, 77],
  [90, 77, 90],
  [90, 121.5, 122],
])('activating a new category reveals a covered panel (top %p, header %p)', async (top, bottom, expected) => {
  const { tab, panel, keydown, focus, read } = await mount()
  const content = panel('general').parent!
  content.top = top
  content.headerBottom = bottom
  tab('general').fire('onClick')
  await keydown(tab('general'), 'ArrowDown')
  expect(content.top).toBe(top)
  tab('transport').fire('onClick')
  await nextTick()
  expect(content.top).toBe(expected)
  expect(focus()).toBe(tab('transport'))
  expect(tab('transport').props['aria-selected']).toBeTrue()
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

const listedKey = { id: 'id-1', name: 'listed fixture', key: 'masked stub', masked: true }

test.each(['empty', 'failure'] as const)('discard the key table on refresh: %s', async outcome => {
  const { default: Card } = await import('../src/components/settings/ApiKeyManagerCard.vue')
  const card = shallowRef<InstanceType<typeof Card>>()
  const list = spyOn(systemApi, 'listApiKeys').mockResolvedValue([listedKey])
  try {
    const { root } = await mount(Card, { visible: true, ref: card })
    const empty = outcome === 'empty'
    const table = root.find(n => n.tag === 'table')!
    expect(table.content).toContain(listedKey.name)
    if (empty) list.mockResolvedValueOnce([])
    else list.mockRejectedValueOnce(new Error('offline'))
    expect(await refreshCurrentPage()).toBe(empty)
    expect(root.find(n => n.tag === 'table')).toBeUndefined()
    expect(root.content).toContain(empty ? '尚未配置' : '读取失败')

    // Production can share a cached header's children with the mounted
    // table. Dev clones them, so also check for a cached header itself.
    function retained(item: unknown): boolean {
      if (Array.isArray(item)) return item.some(retained)
      if (!isVNode(item)) return false
      return item.type === 'thead' || (item.el instanceof Host && table.contains(item.el)) || retained(item.children)
    }
    expect(retained(card.value!.$.renderCache)).toBe(false)

    expect(await refreshCurrentPage()).toBe(true)
    const header = root.find(n => n.tag === 'thead')!.find(n => n.tag === 'tr')!
    const cells = header.children.filter(n => n.tag === 'th')
    expect(cells.map(n => n.content.trim())).toEqual(['备注名称', 'API 密钥 (Token)', '创建时间', '操作'])
    expect(cells.every(n => n.props.scope === 'col')).toBe(true)
    expect(cells.map(n => String(n.props.class).includes('text-right'))).toEqual([false, false, false, true])
    expect(root.content).toContain(listedKey.name)
  } finally { list.mockRestore() }
})

test.each([
  ['missing value', { name: 'incomplete' }],
  ['invalid value', { ...listedKey, key: [] }],
  ['blank value', { ...listedKey, key: ' ' }],
  ['missing row', null],
  ['invalid name', { ...listedKey, name: 2 }],
  ['invalid id', { ...listedKey, id: {} }],
  ['invalid timestamp', { ...listedKey, created_at: false }],
  ['invalid source', { ...listedKey, source: 'unknown' }],
  ['invalid mask', { ...listedKey, masked: 'true' }],
] as const)('a key list with a late %s rejects the entire read and can recover', async (_, invalid) => {
  const list = spyOn(systemApi, 'listApiKeys').mockResolvedValue([listedKey])
  try {
    const { tab, panel } = await mount()
    tab('apikeys').fire('onClick')
    await settingsTick()
    const card = panel('apikeys')
    expect(card.content).toContain(listedKey.name)
    list.mockResolvedValueOnce([{ ...listedKey, name: 'partial fixture' }, invalid] as never)
    expect(await refreshCurrentPage()).toBe(false)
    await settingsTick()
    expect(card.content).toContain('读取失败')
    expect(card.content).not.toContain('尚未配置')
    expect(card.find(n => n.tag === 'table')).toBeUndefined()
    expect(await refreshCurrentPage()).toBe(true)
    expect(card.content).toContain(listedKey.name)
    expect(card.content).not.toContain('读取失败')
  } finally { list.mockRestore() }
})

test('a returning key list labels old rows until the new response and keeps the same controls available', async () => {
  const next = Promise.withResolvers<typeof listedKey[]>()
  const list = spyOn(systemApi, 'listApiKeys').mockResolvedValueOnce([listedKey]).mockReturnValueOnce(next.promise)
  try {
    const { tab, panel } = await mount()
    tab('apikeys').fire('onClick')
    await settingsTick()
    const card = panel('apikeys')
    const action = (title: string) => card.find(n => n.props.title === title)
    tab('general').fire('onClick')
    await nextTick()
    tab('apikeys').fire('onClick')
    await settingsTick()
    expect(card.content).toContain('上次读取')
    expect(card.content).toContain(listedKey.name)
    expect(action('删除 API Key')!.props.disabled).toBe(true)
    expect(action('修改备注名')!.props.disabled).toBeFalsy()
    next.resolve([{ ...listedKey, name: 'new label' }])
    await settingsTick()
    expect(card.content).not.toContain('上次读取')
    expect(card.content).not.toContain(listedKey.name)
    expect(card.content).toContain('new label')
    expect(action('删除 API Key')!.props.disabled).toBe(false)
    expect(list).toHaveBeenCalledTimes(2)
  } finally { next.resolve([]); list.mockRestore() }
})

test('a failed read forgets reveals; retry accepts legacy rows, read-only sources and real empty results', async () => {
  const shown = { ...listedKey, masked: false, key: 'not-a-real-key-value' }
  const list = spyOn(systemApi, 'listApiKeys').mockResolvedValueOnce([shown]).mockRejectedValueOnce(new Error('offline'))
    .mockResolvedValueOnce([shown, { name: 'legacy', key: 'stub', created_at: null },
      { ...listedKey, id: 'id-2', source: 'env' }]).mockResolvedValueOnce([])
  try {
    const { tab, panel } = await mount()
    tab('apikeys').fire('onClick')
    await settingsTick()
    const card = panel('apikeys')
    const action = (title: string) => card.find(n => n.props.title === title)
    action('显示完整密钥')!.fire('onClick')
    await nextTick()
    expect(action('隐藏密钥')).toBeDefined()
    expect(await refreshCurrentPage()).toBe(false)
    expect(await refreshCurrentPage()).toBe(true)
    expect(card.content).toContain('legacy')
    expect(card.content).toContain('只读')
    expect(!!action('隐藏密钥')).toBe(false)
    expect(action('显示完整密钥')).toBeDefined()
    expect(await refreshCurrentPage()).toBe(true)
    expect(card.content).toContain('尚未配置客户端 API Key')
  } finally { list.mockRestore() }
})

test.each(['masked', 'removed', 'empty'])('a %s row must be revealed again after it returns', async state => {
  const shown = { ...listedKey, masked: false }
  const other = { ...listedKey, id: 'other' }
  const changed = state === 'masked' ? [listedKey] : state === 'removed' ? [other] : []
  const list = spyOn(systemApi, 'listApiKeys').mockResolvedValueOnce([shown]).mockResolvedValueOnce([shown])
    .mockResolvedValueOnce(changed).mockResolvedValueOnce([shown])
  try {
    const { tab, panel } = await mount()
    tab('apikeys').fire('onClick')
    await settingsTick()
    const action = (title: string) => panel('apikeys').find(n => n.props.title === title)
    action('显示完整密钥')!.fire('onClick')
    expect(await refreshCurrentPage()).toBe(true)
    expect(action('隐藏密钥')).toBeDefined()
    expect(await refreshCurrentPage()).toBe(true)
    expect(await refreshCurrentPage()).toBe(true)
    expect(!!action('显示完整密钥')).toBe(true)
  } finally { list.mockRestore() }
})

test.each(['category', 'route', 'refresh'])('%s aborts the obsolete key GET but not its replacement', async action => {
  const nav = settingsHistory()
  const old = Promise.withResolvers<Response>(), next = Promise.withResolvers<Response>()
  const send = spyOn(globalThis, 'fetch').mockReturnValueOnce(old.promise).mockReturnValueOnce(next.promise)
  try {
    const { tab, panel } = await mount(Page, {}, nav)
    tab('apikeys').fire('onClick')
    await nextTick()
    const signal = send.mock.calls[0][1]?.signal
    expect(signal?.aborted).toBe(false)
    let refresh
    if (action === 'refresh') refresh = refreshCurrentPage()
    else if (action === 'category') {
      tab('general').fire('onClick')
      await nextTick()
      expect(signal?.aborted).toBe(true)
      tab('apikeys').fire('onClick')
      await nextTick()
    } else {
      await nav.go(2, '/accounts', true)
      expect(signal?.aborted).toBe(true)
      await nav.go(1)
    }
    expect(send.mock.calls.map(([url]) => url)).toEqual(['/api-keys', '/api-keys'])
    expect(signal?.aborted).toBe(true)
    old.reject(new Error('late failure'))
    await settingsTick()
    const card = panel('apikeys')
    expect(card.content).toContain('正在读取')
    expect(send.mock.calls[1][1]?.signal?.aborted).toBe(false)
    next.resolve(Response.json([]))
    if (refresh) expect(await refresh).toBe(true)
    await settingsTick()
    expect(card.content).toContain('尚未配置客户端 API Key')
    expect(useToastStore().toasts).toHaveLength(0)
  } finally {
    old.resolve(Response.json([]))
    next.resolve(Response.json([]))
    send.mockRestore()
  }
})

test('a key reader ignoring cancellation cannot replace the new session list or report refresh', async () => {
  const delayed = Promise.withResolvers<never[]>()
  const list = spyOn(systemApi, 'listApiKeys').mockResolvedValue([])
    .mockResolvedValueOnce([]).mockReturnValueOnce(delayed.promise)
    .mockResolvedValueOnce([{ name: 'current', key: '••••', masked: true }])
  try {
    const { tab, panel, remount } = await mount()
    tab('apikeys').fire('onClick')
    await settingsTick()
    const refresh = refreshCurrentPage()
    setToken('')
    await remount()
    tab('apikeys').fire('onClick')
    await settingsTick()
    expect(list.mock.calls[1][0]?.aborted).toBe(true)
    delayed.resolve([])
    expect(await refresh).toBe(refreshSuperseded)
    expect(panel('apikeys').content).toContain('current')
    expect(useToastStore().toasts).toHaveLength(0)
  } finally { delayed.resolve([]); list.mockRestore() }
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
    const { root, findCard } = await mount(Card, { yamlWrites: 0, visible: true })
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

const settingsTick = () => new Promise(resolve => setImmediate(resolve))
const levelSnapshot = (level: string, locked: boolean) => ({
  models: [{ id: 'demo', displayName: 'demo', supportedLevels: [1, 2, 3], defaultLevel: null, source: 'model' as const,
    level, locked, effectiveLevel: level, effectiveLocked: locked, isImageModel: false, isVideoModel: false, isAudioModel: false }],
  unlisted: [],
})
const initialLevels = levelSnapshot('LOW', false), savedLevels = levelSnapshot('HIGH', true)
const grace = (n: number, version: string) => ({
  disconnect_grace_seconds: n, source: 'yaml' as const, base_revision: version.repeat(64),
})

async function mountEditor(source?: string, nav?: ReturnType<typeof settingsHistory>) {
  siblings.set('ThinkingLevelsCard.vue', (await import('../src/components/settings/ThinkingLevelsCard.vue')).default)
  siblings.set('ReconnectCard.vue', (await import('../src/components/settings/ReconnectCard.vue')).default)
  const { read, panel, tab, findCard, reports, bar, keydown, guards, focus } = await mount(Page, {}, nav)
  const roots = ['Document', 'ShadowRoot'].map(key => [key, Object.getOwnPropertyDescriptor(globalThis, key)] as const)
  for (const [key] of roots) Object.defineProperty(globalThis, key, { configurable: true, value: class {} })
  const config = { port: 8080, auth_enabled: true, web_password_set: true, proxy_configured: false,
    yaml_revision: 'a'.repeat(64), yaml_content: source ?? 'network: {disconnect_grace_seconds: 30}\nmodel_defaults: {models: {demo: {generation_config_defaults: {thinking_config: {level: LOW}}}}}\n' }
  read.mockResolvedValue(config)
  await refreshCurrentPage()
  const levels = spyOn(systemApi, 'getThinkingLevelsConfig').mockResolvedValue(initialLevels)
  const reconnect = spyOn(systemApi, 'getReconnectConfig').mockResolvedValue(grace(30, 'c'))
  const write = spyOn(systemApi, 'updateConfigYaml').mockImplementation(async yaml_content => {
    const yaml_revision = 'b'.repeat(64)
    read.mockResolvedValue({ ...config, yaml_content, yaml_revision })
    return { ok: true, message: 'ok', yaml_revision }
  })
  const before = restore
  restore = () => {
    before?.(); levels.mockRestore(); reconnect.mockRestore(); write.mockRestore()
    for (const [key, desc] of roots) {
      if (desc) Object.defineProperty(globalThis, key, desc)
      else Reflect.deleteProperty(globalThis, key)
    }
  }
  const show = async (name: string) => { tab(name).fire('onClick'); await settingsTick() }
  const thinking = () => panel('thinking')
  const primary = (name: string) => panel(name).find(n => n.props.variant === 'primary')!
  const selection = () => thinking().find(n => n.tag === 'select')!
  const locked = () => thinking().find(n => n.props.role === 'switch')!.props['aria-checked']
  async function openYaml() {
    await show('models')
    panel('models').find(n => n.props['data-card'] === 'SegmentedControl.vue')!.fire('onUpdate:modelValue', 'yaml')
    await nextTick()
    return panel('models').find(n => n.tag === 'textarea')!
  }
  async function saveYaml() {
    const editor = await openYaml()
    const updated = config.yaml_content.replace('30', '87').replace('generation_config_defaults:', 'lock_generation_config_indexes: [16], generation_config_defaults:').replace('LOW', 'HIGH')
    editor.type(updated)
    await nextTick()
    await primary('models').fire('onClick')
    await settingsTick()
    expect(write).toHaveBeenCalledWith(updated, config.yaml_revision)
  }
  return { show, thinking, selection, locked, primary, panel, openYaml, saveYaml, levels, reconnect, write, read, reports, bar, keydown, tab, guards, focus }
}

async function keyVisit(top = 410, left = 135) {
  const nav = settingsHistory()
  const ui = await mountEditor(undefined, nav)
  const keys = spyOn(systemApi, 'listApiKeys').mockResolvedValue([listedKey])
  const before = restore
  restore = () => { keys.mockRestore(); before?.() }
  const table = () => ui.panel('apikeys').find(n => n.tag === 'table')?.parent
  await ui.show('apikeys')
  table()!.scrollLeft = left
  nav.viewport.scrollY = top
  await nav.go(2, '/accounts', true)
  return { ...ui, ...nav, keys, table }
}

test.each([[410, 135], [0, 75], [230, -47]])('a fresh key list restores offsets once (top %p, left %p)', async (top, left) => {
  const { go, keys, read, table, scrolled } = await keyVisit(top, left)
  const pending = Promise.withResolvers<typeof listedKey[]>()
  keys.mockReturnValueOnce(pending.promise)
  read.mockRejectedValueOnce(new Error('overview unavailable'))
  await go(1)
  expect(table()).toBeUndefined()
  expect(scrolled).toEqual([])
  pending.resolve([{ ...listedKey, name: 'new response' }])
  await settingsTick()
  expect(table()!.content).toContain('new response')
  expect(table()!.scrollLeft).toBe(left)
  table()!.scrollLeft = 12
  await refreshCurrentPage()
  expect(table()!.scrollLeft).toBe(12)
  expect(scrolled).toEqual(top ? [top] : [])
  expect(keys).toHaveBeenCalledTimes(3)
})

test('rapid travel between two key lists preserves independent pending offsets', async () => {
  const { go, keys, table, show, viewport, scrolled } = await keyVisit()
  await go(3, '/settings', true)
  await show('apikeys')
  table()!.scrollLeft = 31
  viewport.scrollY = 90
  const pending = Promise.withResolvers<typeof listedKey[]>()
  keys.mockReturnValueOnce(pending.promise)
  await go(1)
  await go(3)
  pending.resolve([])
  await settingsTick()
  expect(table()!.scrollLeft).toBe(31)
  await go(1)
  expect(table()!.scrollLeft).toBe(135)
  expect(scrolled).toEqual([90, 410])
})

test('mounted thinking and key tables do not overwrite one another on category changes', async () => {
  const { go, table, show, thinking } = await keyVisit()
  const levels = () => thinking().find(n => n.tag === 'table')!.parent!
  await go(1)
  await show('thinking')
  levels().scrollLeft = 45
  await show('apikeys')
  table()!.scrollLeft = 40
  await go(2, '/accounts')
  await go(1)
  expect(table()!.scrollLeft).toBe(40)
  await show('thinking')
  expect(levels().scrollLeft).toBe(0)
  levels().scrollLeft = 63
  await go(2, '/accounts')
  await go(1)
  expect(levels().scrollLeft).toBe(63)
  await show('apikeys')
  expect(table()!.scrollLeft).toBe(0)
})

test.each(['blur', 'touchstart', 'tab', 'empty', 'error'])('a key table return interrupted by %s does not move a later result', async reason => {
  const { go, keys, table, show, viewport, scrolled } = await keyVisit()
  const pending = Promise.withResolvers<typeof listedKey[]>()
  keys.mockReturnValueOnce(pending.promise)
  await go(1)
  if (reason === 'tab') {
    await show('general')
    await show('apikeys')
  } else if (reason === 'blur' || reason === 'touchstart') viewport.dispatchEvent(new Event(reason))
  if (reason === 'error') pending.reject(new Error('offline'))
  else pending.resolve(reason === 'empty' ? [] : [listedKey])
  await settingsTick()
  if (reason === 'empty' || reason === 'error') expect(table()).toBeUndefined()
  else expect(table()!.scrollLeft).toBe(0)
  await refreshCurrentPage()
  expect(table()!.scrollLeft).toBe(0)
  // An empty successful read lets the browser clamp the outer page.
  expect(scrolled).toEqual(reason === 'empty' ? [410] : [])
})

async function levelVisit(top = 460, left = 150) {
  const nav = settingsHistory()
  const ui = await mountEditor(undefined, nav)
  await ui.show('thinking')
  const table = () => ui.thinking().find(n => n.tag === 'table')!.parent!
  table().scrollLeft = left
  nav.viewport.scrollY = top
  await nav.go(2, '/accounts', true)
  return { ...ui, ...nav, table }
}

test.each([[460, 150], [0, 120], [360, -82]])('restore thinking offsets once (top %p, left %p)', async (top, left) => {
  const { table, levels, go, scrolled, selection, locked } = await levelVisit(top, left)
  const pending = Promise.withResolvers<typeof savedLevels>()
  levels.mockReturnValueOnce(pending.promise)
  await go(1)
  expect(scrolled).toEqual([])
  pending.resolve(savedLevels)
  await settingsTick()
  expect([table().scrollLeft, selection().props.value, locked()]).toEqual([left, 'HIGH', true])
  table().scrollLeft = 0
  await refreshCurrentPage()
  expect([table().scrollLeft, selection().props.value, locked()]).toEqual([0, 'LOW', false])
  expect(scrolled).toEqual(top ? [top] : [])
  expect(levels).toHaveBeenCalledTimes(3)
})

test('rapid traversal keeps each thinking table offset until its own directory arrives', async () => {
  const { table, levels, go, scrolled, viewport, show, selection } = await levelVisit()
  await go(3, '/settings', true)
  await show('thinking')
  table().scrollLeft = 34
  viewport.scrollY = 200
  const pending = Promise.withResolvers<typeof savedLevels>()
  levels.mockReturnValueOnce(pending.promise)
  await go(1)
  await go(3)
  expect(table().scrollLeft).toBe(34)
  pending.resolve(savedLevels)
  await settingsTick()
  expect(selection().props.value).toBe('LOW')
  await go(1)
  expect(table().scrollLeft).toBe(150)
  expect(scrolled).toEqual([200, 460])
})

test.each(['blur', 'wheel', 'tab', 'input', 'error', 'incomplete'])(
  '%s while waiting for thinking cancels both axes, including on a later retry', async reason => {
    const { table, levels, go, scrolled, viewport, show } = await levelVisit()
    const pending = Promise.withResolvers<typeof savedLevels>()
    levels.mockReturnValueOnce(pending.promise)
    await go(1)
    if (reason === 'tab') {
      await show('general')
      await show('thinking')
    } else viewport.dispatchEvent(new Event(reason))
    if (reason === 'error') pending.reject(new Error('offline'))
    else if (reason === 'incomplete') pending.resolve({ models: [] } as never)
    else pending.resolve(savedLevels)
    await settingsTick()
    await refreshCurrentPage()
    expect([scrolled, table().scrollLeft]).toEqual([[], 0])
  },
)

test('an inactive thinking table never lends its offset to a new category or visit', async () => {
  const { table, go, show, tab, viewport, scrolled } = await levelVisit()
  await go(1)
  await show('general')
  viewport.scrollY = 250
  await go(2, '/accounts')
  await go(1)
  expect(tab('general').props['aria-selected']).toBeTrue()
  await show('thinking')
  expect([scrolled, table().scrollLeft]).toEqual([[460, 250], 0])
})

test.each([true, false])('only the new category owns refresh feedback (old read first: %p)', async oldFirst => {
  const { show, levels, read, bar, reports, keydown, tab, thinking } = await mountEditor(undefined, settingsHistory())
  await show('thinking')
  const old = Promise.withResolvers<never>(), next = Promise.withResolvers<typeof updated>()
  levels.mockReturnValueOnce(old.promise)
  const first = bar!.refresh()
  await keydown(tab('thinking'), 'ArrowRight')
  await show('thinking')
  expect(bar!.refreshing.value).toBeTrue() // Focus or reselect does not abandon the batch.
  await show('models')
  expect(bar!.refreshing.value).toBeFalse()
  read.mockReturnValueOnce(next.promise)
  const second = bar!.refresh()
  expect(bar!.refreshing.value).toBeTrue()
  if (oldFirst) {
    old.reject(new Error('offline')); await first
    expect([bar!.refreshing.value, reports]).toEqual([true, []])
  }
  next.resolve(updated); await second
  expect([bar!.refreshing.value, reports]).toEqual([false, [true]])
  if (!oldFirst) { old.reject(new Error('offline')); await first }
  await show('thinking')
  expect(thinking().find(n => n.props.role === 'alert')).toBeDefined()
  expect([bar!.refreshing.value, reports, useToastStore().toasts]).toEqual([false, [true], []])
})

test('an abandoned visit cannot post even a detailed failure after switching away and back', async () => {
  const { show, levels, read, bar, reports, primary, selection } = await mountEditor(undefined, settingsHistory())
  await show('thinking')
  selection().fire('onChange', { target: { value: 'MEDIUM' } })
  const old = Promise.withResolvers<never>()
  levels.mockReturnValueOnce(old.promise); read.mockReturnValueOnce(old.promise)
  const first = bar!.refresh()
  await show('models'); await show('thinking')
  old.reject(new Error('previous visit')); await first
  expect([bar!.refreshing.value, reports, useToastStore().toasts]).toEqual([false, [], []])
  expect([selection().props.value, primary('thinking').props.disabled]).toEqual(['MEDIUM', true])
  await bar!.refresh()
  expect([reports, primary('thinking').props.disabled]).toEqual([[true], false])
})

test('even identical settings entries have distinct feedback and join only their own first config read', async () => {
  const nav = settingsHistory()
  const { read, bar, reports } = await mount(Page, {}, nav)
  const old = Promise.withResolvers<never>(), fresh = Promise.withResolvers<typeof updated>()
  read.mockReturnValueOnce(old.promise).mockReturnValueOnce(fresh.promise)
  const first = bar!.refresh()
  await nav.go(3, '/settings', true)
  expect([bar!.refreshing.value, read.mock.calls[1]![0]?.aborted]).toEqual([false, true])
  const second = bar!.refresh()
  old.reject(new Error('offline')); await first
  expect([bar!.refreshing.value, read.mock.calls.length, reports]).toEqual([true, 3, []])
  fresh.resolve(updated); await second
  expect(reports).toEqual([true])
  await bar!.refresh()
  expect(read).toHaveBeenCalledTimes(4) // No caching once the shared read is complete.
})

test('only the same visit shares the initial directory GET, even if an obsolete reader ignores abort', async () => {
  const { show, levels, locked } = await mountEditor()
  const first = Promise.withResolvers<typeof initialLevels>(), latest = Promise.withResolvers<typeof savedLevels>()
  levels.mockReturnValueOnce(first.promise).mockReturnValueOnce(latest.promise)
  await show('thinking')
  const joined = refreshCurrentPage()
  expect(levels).toHaveBeenCalledTimes(1)
  await show('models'); await show('thinking')
  const next = refreshCurrentPage()
  expect(levels.mock.calls[0]![1]?.aborted).toBeTrue()
  first.resolve(initialLevels)
  expect(await joined).toBe(refreshSuperseded)
  const again = refreshCurrentPage()
  expect(levels).toHaveBeenCalledTimes(2)
  latest.resolve(savedLevels)
  expect(await Promise.all([next, again])).toEqual([true, true])
  expect(locked()).toBeTrue()
})

test('a sibling write replaces a pre-save config read; a refresh in another tab joins the verification', async () => {
  const { read, tab, findCard } = await mount()
  tab('transport').fire('onClick'); await nextTick()
  const old = Promise.withResolvers<never>(), fresh = Promise.withResolvers<typeof updated>()
  read.mockReturnValueOnce(old.promise).mockReturnValueOnce(fresh.promise)
  const first = refreshCurrentPage()
  const saved = findCard('KeepaliveCard')!.fire('onSaved')
  tab('general').fire('onClick'); await nextTick()
  const second = refreshCurrentPage()
  expect(read).toHaveBeenCalledTimes(3)
  expect(read.mock.calls.slice(1).map(([signal]) => signal?.aborted)).toEqual([true, false])
  fresh.resolve(updated); await saved
  old.reject(new Error('offline'))
  expect(await Promise.all([first, second])).toEqual([refreshSuperseded, true])
  expect(useToastStore().toasts).toHaveLength(0)
})

test('rejoining an ongoing verification also opts into its error detail', async () => {
  const { read, tab, findCard } = await mount()
  tab('transport').fire('onClick'); await nextTick()
  const verify = Promise.withResolvers<never>()
  read.mockReturnValueOnce(verify.promise)
  const saved = findCard('KeepaliveCard')!.fire('onSaved')
  tab('general').fire('onClick'); await nextTick()
  const joined = refreshCurrentPage()
  verify.reject(new Error('verification failed'))
  expect(await joined).toBeFalse()
  await saved
  expect(read).toHaveBeenCalledTimes(2)
  expect(useToastStore().toasts.map(t => t.message)).toEqual(['verification failed'])
})

test('changing categories cannot cancel or duplicate the post-PUT check after a lost receipt', async () => {
  const { show, selection, primary, levels, locked } = await mountEditor()
  const ack = Promise.withResolvers<never>(), verify = Promise.withResolvers<typeof initialLevels>()
  const put = spyOn(systemApi, 'updateThinkingLevelsConfig').mockReturnValue(ack.promise)
  try {
    await show('thinking')
    selection().fire('onChange', { target: { value: 'MEDIUM' } })
    const saving = primary('thinking').fire('onClick')
    selection().fire('onChange', { target: { value: 'HIGH' } })
    levels.mockReturnValueOnce(verify.promise)
    const during = refreshCurrentPage()
    await show('models')
    ack.reject(new Error('lost')); await saving; await settingsTick()
    await show('thinking')
    const after = refreshCurrentPage()
    expect([put.mock.calls.length, levels.mock.calls.length, levels.mock.calls[1]![1]?.aborted]).toEqual([1, 2, false])
    verify.resolve(levelSnapshot('MEDIUM', true))
    expect(await Promise.all([during, after])).toEqual([true, true])
    expect([selection().props.value, locked(), primary('thinking').props.disabled]).toEqual(['HIGH', true, false])
  } finally { put.mockRestore() }
})

test('a failed first thinking read remains distinct from loading, an empty directory and a search miss', async () => {
  const { show, thinking, primary, levels } = await mountEditor()
  const first = Promise.withResolvers<typeof initialLevels>()
  levels.mockReturnValueOnce(first.promise)
  await show('thinking')
  const card = thinking()
  expect(card.find(n => n.props.role === 'status')?.content).toContain('正在读取')
  expect(primary('thinking').props.loading).toBeFalse()
  expect(card.find(n => n.tag === 'table')).toBeUndefined()
  first.reject(new ApiError(503, 'offline'))
  await settingsTick()
  await show('general'); await show('thinking')
  expect(card.find(n => n.props.role === 'alert')?.content).toContain('尚未取得')
  expect(card.content).not.toContain('无匹配模型')
  expect(levels).toHaveBeenCalledTimes(1)
  levels.mockResolvedValueOnce({ models: [], unlisted: ['retired'] })
  await card.find(n => n.props['data-card'] === 'Button.vue' && n.content.includes('重试读取'))!.fire('onClick')
  await nextTick()
  expect(card.content).toContain('目录中暂无模型')
  expect(card.content).toContain('retired')
  expect(card.find(n => n.props.role === 'alert')).toBeUndefined()
  expect(levels.mock.calls.map(([force]) => force)).toEqual([false, false])
  expect(await refreshCurrentPage()).toBeTrue()
  card.find(n => n.tag === 'input')!.type('unknown')
  await nextTick()
  expect(card.content).toContain('无匹配模型')
})

test('a hidden thinking card does not join another category’s page refresh or discard its draft', async () => {
  const { show, selection, levels } = await mountEditor()
  await show('thinking')
  selection().fire('onChange', { target: { value: 'MEDIUM' } })
  await show('models')
  levels.mockRejectedValueOnce(new Error('offline'))
  expect(await refreshCurrentPage()).toBeTrue()
  await show('thinking')
  expect(levels).toHaveBeenCalledTimes(1)
  expect(selection().props.value).toBe('MEDIUM')
  expect(await refreshCurrentPage()).toBeFalse()
})

test('an incomplete thinking response cannot partially replace a row, consume a draft or enable Save', async () => {
  const { show, selection, locked, levels, thinking, primary } = await mountEditor()
  const put = spyOn(systemApi, 'updateThinkingLevelsConfig')
  try {
    await show('thinking')
    selection().fire('onChange', { target: { value: 'MEDIUM' } })
    const server = levelSnapshot('MEDIUM', true)
    const row = server.models[0]!
    const bad = (patch: object) => ({ models: [row, { ...row, id: 'other', ...patch }], unlisted: [] })
    for (const value of [
      null, {}, { models: [] }, { ...server, ok: false }, { ...server, unlisted: [1] }, { ...server, unlisted: ['old', 'old'] }, { models: [null], unlisted: [] },
      bad({ id: ' ' }), bad({ id: 'models/DEMO' }), bad({ displayName: {} }), bad({ source: 'unknown' }),
      bad({ supportedLevels: null }), bad({ supportedLevels: [1, '2'] }), bad({ supportedLevels: [2, 2] }),
      bad({ defaultLevel: 1.25 }), bad({ level: false }), bad({ locked: 0 }), bad({ effectiveLevel: [] }),
      bad({ effectiveLocked: null }), bad({ isAudioModel: 'false' }),
    ]) {
      levels.mockResolvedValueOnce(value as never)
      expect(await refreshCurrentPage()).toBeFalse()
      expect(thinking().find(n => n.props.role === 'alert')?.content).toContain('上次读取')
      expect([selection().props.value, locked(), primary('thinking').props.disabled]).toEqual(['MEDIUM', false, true])
      await primary('thinking').fire('onClick')
    }
    expect(put).not.toHaveBeenCalled()
    levels.mockResolvedValueOnce(savedLevels)
    expect(await refreshCurrentPage()).toBeTrue()
    expect([selection().props.value, locked(), primary('thinking').props.disabled]).toEqual(['MEDIUM', true, false])
  } finally { put.mockRestore() }
})

test('future thinking codes, an empty label and a null lock are still displayable', async () => {
  const { show, thinking, levels } = await mountEditor()
  levels.mockResolvedValueOnce({
    models: [{ ...initialLevels.models[0]!, displayName: '', supportedLevels: [1, 7], defaultLevel: 7,
      level: null, locked: null, effectiveLevel: 'FUTURE', source: 'profile' }],
    unlisted: [],
  })
  await show('thinking')
  expect(thinking().content).toContain('FUTURE')
  expect(thinking().find(n => n.tag === 'option' && n.props.value === '7')).toBeDefined()
})

test('a slow forced directory refresh blocks writes and its superseded failure is silent', async () => {
  const { show, selection, locked, levels, thinking, primary } = await mountEditor()
  await show('thinking')
  const slow = Promise.withResolvers<typeof initialLevels>()
  const put = spyOn(systemApi, 'updateThinkingLevelsConfig')
  try {
    selection().fire('onChange', { target: { value: 'MEDIUM' } })
    levels.mockReturnValueOnce(slow.promise).mockResolvedValue(savedLevels)
    const forced = thinking().find(n => String(n.props.title).startsWith('跳过缓存'))!.fire('onClick')
    await nextTick()
    expect(primary('thinking').props.disabled).toBeTrue()
    await primary('thinking').fire('onClick')
    expect(put).not.toHaveBeenCalled()
    expect(await refreshCurrentPage()).toBeTrue()
    expect(levels.mock.calls.map(([force]) => force)).toEqual([false, true, false])
    expect(levels.mock.calls[1]![1]?.aborted).toBeTrue()
    slow.reject(new Error('obsolete'))
    await forced; await nextTick()
    expect([selection().props.value, locked(), primary('thinking').props.disabled]).toEqual(['MEDIUM', true, false])
    expect(useToastStore().toasts).toHaveLength(0)
  } finally { put.mockRestore() }
})

test.each(['no flag', 'false flag', 'missing list', 'bad row'])('a thinking PUT with %s is not proof of success', async kind => {
  const { show, selection, primary, levels } = await mountEditor()
  const bad = kind === 'no flag' ? savedLevels : kind === 'false flag' ? { ...savedLevels, ok: false }
    : kind === 'missing list' ? { ok: true, models: [] } : { ok: true, models: [null], unlisted: [] }
  const put = spyOn(systemApi, 'updateThinkingLevelsConfig').mockResolvedValue(bad as never)
  try {
    await show('thinking')
    selection().fire('onChange', { target: { value: 'MEDIUM' } })
    levels.mockRejectedValueOnce(new Error('offline'))
    await primary('thinking').fire('onClick')
    await settingsTick()
    expect(levels.mock.calls.map(([force]) => force)).toEqual([false, false])
    expect(useToastStore().toasts.some(t => t.type === 'success')).toBeFalse()
    expect([selection().props.value, primary('thinking').props.disabled]).toEqual(['MEDIUM', true])
    expect(await refreshCurrentPage()).toBeTrue()
    expect([selection().props.value, primary('thinking').props.disabled]).toEqual(['MEDIUM', false])
    expect(put).toHaveBeenCalledTimes(1)
  } finally { put.mockRestore() }
})

test('a page refresh queued during a lost thinking receipt performs only one read and keeps later edits', async () => {
  const { show, selection, primary, levels } = await mountEditor()
  const ack = Promise.withResolvers<never>()
  const put = spyOn(systemApi, 'updateThinkingLevelsConfig').mockReturnValue(ack.promise)
  try {
    await show('thinking')
    selection().fire('onChange', { target: { value: 'MEDIUM' } })
    const saving = primary('thinking').fire('onClick')
    selection().fire('onChange', { target: { value: 'HIGH' } })
    const refresh = refreshCurrentPage()
    expect(levels).toHaveBeenCalledTimes(1)
    levels.mockResolvedValue(levelSnapshot('MEDIUM', false))
    ack.reject(new Error('offline'))
    await saving
    expect(await refresh).toBeTrue()
    expect([selection().props.value, primary('thinking').props.disabled]).toEqual(['HIGH', false])
    expect(levels).toHaveBeenCalledTimes(2)
    expect(put.mock.calls).toEqual([[{ models: [{ model: 'demo', level: 'MEDIUM' }] }]])
  } finally { put.mockRestore() }
})

test('reused thinking rows still update the active lock, paused choice and row reset after a filter change', async () => {
  const { show, thinking, levels, selection, locked, primary } = await mountEditor()
  await show('thinking')
  selection().fire('onChange', { target: { value: 'MEDIUM' } })
  thinking().find(n => n.props.role === 'switch')!.fire('onClick')
  await nextTick()
  expect(locked()).toBeTrue()
  const input = thinking().find(n => n.tag === 'input')!
  input.type('unmatched'); await nextTick()
  input.type('demo'); await nextTick()
  expect([selection().props.value, locked()]).toEqual(['MEDIUM', true])
  levels.mockResolvedValueOnce({ ...initialLevels, models: [{ ...initialLevels.models[0]!, supportedLevels: [1] }] })
  expect(await refreshCurrentPage()).toBeTrue()
  expect(thinking().content).toContain('原选档位 MEDIUM')
  expect([selection().props.value, locked()]).toEqual(['LOW', true])
  thinking().find(n => n.props.title === '撤销此行的未保存更改')!.fire('onClick')
  await nextTick()
  expect(thinking().content).not.toContain('原选档位')
  expect([locked(), primary('thinking').props.disabled]).toEqual([false, true])
})

test('a prior session cannot restore a late thinking receipt or trigger a verification read', async () => {
  const { show, selection, levels, primary } = await mountEditor()
  const ack = Promise.withResolvers<never>()
  const put = spyOn(systemApi, 'updateThinkingLevelsConfig').mockReturnValue(ack.promise)
  try {
    await show('thinking')
    selection().fire('onChange', { target: { value: 'MEDIUM' } })
    const saving = primary('thinking').fire('onClick')
    const refresh = refreshCurrentPage()
    setToken('')
    ack.reject(new Error('obsolete'))
    await saving; await refresh
    await primary('thinking').fire('onClick')
    expect(put).toHaveBeenCalledTimes(1)
    expect(levels).toHaveBeenCalledTimes(1)
    expect(useToastStore().toasts).toHaveLength(0)
  } finally { put.mockRestore() }
})

const profileSource = `# operator note
model_defaults:
  profiles:
    - name: Other
    - match: { prefixes: [DeMo-], contains: [Photo], exact: [Snapshot] }
      custom: 0012 # keep
    - name: Other
  models: { unrelated: { custom: "off" } }
`

async function profileEditor(source = profileSource) {
  const actions = await mountEditor(source)
  await actions.show('models')
  const root = actions.panel('models')
  const card = (index: number) => root.find(n => n.props['data-card'] === 'ProfileCard.vue' && n.props.index === index)
  const filter = async (keyword: string) => {
    root.find(n => n.tag === 'input' && String(n.props.placeholder).startsWith('快速筛选'))!.type(keyword)
    await nextTick()
  }
  return { ...actions, root, filter, card }
}

const overrides = 'model_defaults:\n  models:\n    old: {label: "original"}\n    hidden: {}\n'

async function overrideEditor(source = overrides) {
  siblings.set('ModelOverrideCard.vue', (await import('../src/components/config/ModelOverrideCard.vue')).default)
  const ui = await profileEditor(source)
  const name = ui.root.find(n => n.props.placeholder === '例如: gemini-3.7-flash')!
  const add = name.parent!.find(n => n.props.variant === 'primary')!
  async function enter(options = {}) {
    let prevented = false
    name.fire('onKeydown', { key: 'Enter', preventDefault() { prevented = true }, ...options })
    await nextTick()
    return prevented
  }
  return { ...ui, name, add, enter }
}

test('IME confirmation never adds the unfinished override name', async () => {
  const { name, enter, write, openYaml } = await overrideEditor()
  name.type('Models/Pre-')
  for (const event of [{ isComposing: true }, { keyCode: 229 }]) {
    expect(await enter(event)).toBeFalse()
    expect(name.value).toBe('Models/Pre-')
  }
  name.type('Models/Pre-Name')
  expect(await enter()).toBeTrue()
  expect(name.value).toBe('')
  const yaml = (await openYaml()).value
  expect(yaml).toContain('pre-name: {}')
  expect(yaml).not.toContain('pre-:')
  expect(write).not.toHaveBeenCalled()
})

test('no add via button or unmarked Enter until composition ends or blurs', async () => {
  const { name, add, enter, openYaml } = await overrideEditor()
  const endings = ['onCompositionend', 'onBlur'] as const
  for (const [i, end] of endings.entries()) {
    name.type('base-' + i)
    name.fire('onCompositionstart')
    await nextTick()
    expect(add.props.disabled).toBeTrue()
    add.fire('onClick')
    expect(await enter()).toBeFalse()
    expect(name.value).toBe('base-' + i)
    name.fire(end)
    name.type('  Models/Completed-' + i + ' ')
    await nextTick()
    expect(add.props.disabled).toBeFalse()
    add.fire('onClick')
    await nextTick()
    expect(name.value).toBe('')
    expect(add.props.disabled).toBeTrue()
  }
  const yaml = (await openYaml()).value
  for (const i of endings.keys()) {
    expect(yaml).not.toContain('base-' + i + ':')
    expect(yaml).toContain('completed-' + i + ': {}')
  }
})

test('an override entered after a category visit still uses the full list, not the filter', async () => {
  const { filter, name, enter, show, openYaml, write, root } = await overrideEditor()
  await filter('old')
  name.type(' Models/Hidden ')
  await show('general')
  await show('models')
  expect(name.value).toBe(' Models/Hidden ')
  await enter()
  expect(name.value).toBe('')
  name.type('models/old-new')
  await enter()
  expect(root.content).toContain('old-new')
  expect(root.content).not.toContain('hidden')
  const yaml = (await openYaml()).value
  expect(yaml).toContain('old: { label: "original" }')
  expect(yaml).toContain('hidden: {}')
  expect(yaml).toContain('old-new: {}')
  expect(write).not.toHaveBeenCalled()
})

test('a refreshed override with the pending name wins without rewriting it', async () => {
  const { name, enter, read, openYaml, primary, write } = await overrideEditor()
  name.type('fresh')
  const latest = overrides + '    fresh: {label: "keep"}\n'
  read.mockResolvedValueOnce({ ...yamlSnapshot('c'), yaml_content: latest })
  await refreshCurrentPage()
  await enter()
  expect(name.value).toBe('')
  expect((await openYaml()).value).toBe(latest)
  await primary('models').fire('onClick')
  expect(write).not.toHaveBeenCalled()
})

test('adding to a local override draft cannot dismiss a concurrent replacement', async () => {
  const { name, add, enter, read, openYaml, write, primary, root } = await overrideEditor()
  name.type('one')
  await enter()
  name.type('two')
  read.mockResolvedValueOnce({ ...yamlSnapshot('c'), yaml_content: overrides + '    other: {}\n' })
  await refreshCurrentPage()
  add.fire('onClick')
  await nextTick()
  expect(root.content).toContain('尚未覆盖本地草稿')
  const yaml = (await openYaml()).value
  expect(yaml).toContain('one: {}')
  expect(yaml).toContain('two: {}')
  expect(yaml).not.toContain('other:')
  await primary('models').fire('onClick')
  expect(write).not.toHaveBeenCalled()
})

function shortcut(root: Host) {
  return root.find(n => n.tag === 'button' && n.content.includes('定位'))
}

function overrideToggle(root: Host, key: string) {
  return root.find(n => n.tag === 'button' && n.props['aria-label'] === key)
}

test('the shortcut follows the last accepted addition, not list position, and only scrolls on request', async () => {
  const { root, name, enter, openYaml, write, focus } = await overrideEditor()
  name.type('Models/First')
  await enter()
  const first = overrideToggle(root, 'first')!
  expect(first.props.id).toBeTruthy()
  first.top = 800
  name.type('123') // a numeric property is not enumerated last
  await enter()
  expect(first.props.id).toBeUndefined()
  const target = overrideToggle(root, '123')!
  target.top = 2000
  name.type('next')
  await nextTick()
  expect(target.top).toBe(2000)
  target.parent!.parent!.fire('onClick')
  await nextTick()
  expect(target.props['aria-expanded']).toBeFalse()
  await shortcut(root)!.fire('onClick')
  expect(target.props['aria-expanded']).toBeTrue()
  expect(target.top).toBe(0)
  expect(focus() === target).toBeTrue()
  expect(first.top).toBe(800)
  expect(name.value).toBe('next')
  expect((await openYaml()).value).toContain('first: {}')
  expect(write).not.toHaveBeenCalled()
})

test('a filtered addition stays hidden until requested; a new search retires all temporary rows', async () => {
  const { filter, name, enter, root, show, openYaml } = await overrideEditor()
  await filter('OLD')
  for (const key of ['first', 'second']) {
    name.type(key)
    await enter()
    expect(overrideToggle(root, key)).toBeUndefined()
    expect(shortcut(root)!.content).toContain('临时')
    await shortcut(root)!.fire('onClick')
    expect(overrideToggle(root, key)!.props['aria-expanded']).toBeTrue()
    expect(overrideToggle(root, 'old')).toBeDefined()
    expect(overrideToggle(root, 'hidden')).toBeUndefined()
  }
  await show('general')
  await show('models')
  expect(overrideToggle(root, 'first')).toBeDefined()
  expect(overrideToggle(root, 'second')).toBeDefined()
  await filter('ol')
  expect(overrideToggle(root, 'first')).toBeUndefined()
  expect(overrideToggle(root, 'second')).toBeUndefined()
  await filter('SeC')
  expect(shortcut(root)!.content).toBe('定位规则')
  expect(overrideToggle(root, 'second')!.parent!.content).not.toContain('筛选外')
  const yaml = (await openYaml()).value
  for (const key of ['hidden', 'first', 'second']) expect(yaml).toContain(key + ': {}')
})

test('a revealed rule stays visible while editing fields, generation defaults and thinking level', async () => {
  const { filter, name, enter, root, openYaml } = await overrideEditor()
  await filter('unmatched')
  name.type('Models/Photo')
  await enter()
  await shortcut(root)!.fire('onClick')
  const toggle = overrideToggle(root, 'photo')!
  for (const [label, value] of [
    ['作为生图模型 (is_image_model)', true], ['图片输出模式', 'image_only'], ['思考强度等级', 'HIGH'],
  ]) {
    root.find(n => n.props.label === label)!.fire('onUpdate:modelValue', value)
    await nextTick()
    expect(overrideToggle(root, 'photo') === toggle).toBeTrue()
    expect(toggle.parent!.content).toContain('筛选外')
    expect(shortcut(root)!.content).toBe('定位规则')
  }
  const yaml = (await openYaml()).value
  for (const field of ['is_image_model: true', 'image_output_mode: "image_only"', 'level: "HIGH"', 'hidden: {}']) {
    expect(yaml).toContain(field)
  }
})

test.each(['profile', 'override'])('%s preserves other locks and clears thinking at its own scope', async scope => {
  const profile = scope === 'profile'
  const rule = '{ lock_generation_config_indexes: [20, 16, 7, 16], generation_config_defaults: { thinking_config: { level: 2, mode: 0, extra: 1 } } }'
  if (profile) siblings.set('ProfileCard.vue', (await import('../src/components/config/ProfileCard.vue')).default)
  const source = profile ? `profiles: [${rule}]` : `models: { demo: ${rule} }`
  const { root, openYaml, write } = await overrideEditor(`model_defaults: { ${source} }\n`)
  if (!profile) overrideToggle(root, 'demo')!.parent!.parent!.fire('onClick')
  await nextTick()
  const level = root.find(n => n.props.label === '思考强度等级')!
  const lock = root.find(n => n.props.label === '锁定思考强度')!
  expect(level.props['model-value']).toBe('MEDIUM')
  expect(lock.props['model-value']).toBeTrue()
  lock.fire('onUpdate:modelValue', false)
  await nextTick()
  level.fire('onUpdate:modelValue', null)
  await nextTick()
  expect(lock.props.disabled).toBeTrue()
  const defaults = parseConfig((await openYaml()).value).model_defaults!
  const row = profile ? defaults.profiles![0] : defaults.models!.demo
  expect(row.lock_generation_config_indexes).toEqual([20, 7])
  expect(row.generation_config_defaults).toEqual(profile ? { thinking_config: null } : undefined)
  expect(write).not.toHaveBeenCalled()
})

test('a rejected alias edit restores the select to the actual YAML level', async () => {
  siblings.set('ConfigSelect.vue', (await import('../src/components/config/ConfigSelect.vue')).default)
  const source = 'shared: &gen {thinking_config: {level: LOW}}\nmodel_defaults: {models: {demo: {generation_config_defaults: *gen}}}\n'
  const { root, openYaml, write } = await overrideEditor(source)
  overrideToggle(root, 'demo')!.parent!.parent!.fire('onClick')
  await nextTick()
  const select = root.find(n => n.tag === 'select' && n.props.value === 'LOW')!
  select.value = 'HIGH'
  select.fire('onChange', { target: select })
  await nextTick()
  expect(select.value).toBe('LOW')
  expect((await openYaml()).value).toBe(source)
  expect(write).not.toHaveBeenCalled()
})

test('a refused addition does not create a shortcut, even if a reload supplies a namesake', async () => {
  const original = overrides.replace('models:', 'models: &pool')
  const { filter, name, enter, root, read, openYaml } = await overrideEditor(original)
  await filter('old')
  name.type('new')
  await enter()
  expect(shortcut(root)).toBeUndefined()
  const latest = overrides + '    new: {label: "replacement"}\n'
  read.mockResolvedValueOnce({ ...yamlSnapshot('c'), yaml_content: latest })
  await refreshCurrentPage()
  expect(shortcut(root)).toBeUndefined()
  expect(overrideToggle(root, 'new')).toBeUndefined()
  expect((await openYaml()).value).toBe(latest)
})

test('deleting the addition and reloading the same name does not revive its filter exception', async () => {
  const { filter, name, enter, root, read, openYaml } = await overrideEditor()
  await filter('missing')
  name.type('new')
  await enter()
  await shortcut(root)!.fire('onClick')
  const dialog = useConfirm()
  root.find(n => n.props.title === '删除此模型覆盖')!.fire('onClick', new Event('click'))
  dialog.handleConfirm()
  await settingsTick()
  expect(shortcut(root)).toBeUndefined()
  expect(overrideToggle(root, 'new')).toBeUndefined()
  const latest = overrides + '    new: {label: "replacement"}\n'
  read.mockResolvedValueOnce({ ...yamlSnapshot('c'), yaml_content: latest })
  await refreshCurrentPage()
  expect(shortcut(root)).toBeUndefined()
  expect(overrideToggle(root, 'new')).toBeUndefined()
  expect((await openYaml()).value).toBe(latest)
})

test('locating a filtered addition does not rebind the other visible rows', async () => {
  const { filter, name, enter, root } = await overrideEditor()
  await filter('old')
  const header = overrideToggle(root, 'old')!.parent!.parent!
  const toggle = header.props.onClick
  name.type('new')
  await enter()
  await shortcut(root)!.fire('onClick')
  expect(header.props.onClick).toBe(toggle)
  header.fire('onClick')
  await nextTick()
  expect(overrideToggle(root, 'old')!.props['aria-expanded']).toBeTrue()
  expect(overrideToggle(root, 'new')!.props['aria-expanded']).toBeTrue()
})

test('typing the next override does not traverse the saved model map', async () => {
  const { default: Card } = await import('../src/components/config/ModelOverrideCard.vue')
  let scans = 0
  const models = new Proxy({ existing: {} }, {
    ownKeys(target) { scans++; return Reflect.ownKeys(target) },
  })
  const { root } = await mount(Card, { models })
  expect(root.content).toContain('existing')
  const name = root.find(n => n.props.placeholder === '例如: gemini-3.7-flash')!
  const initial = scans
  for (const part of ['n', 'ne', 'new', '']) {
    name.type(part)
    await nextTick()
    expect(name.parent!.find(n => n.props.variant === 'primary')!.props.disabled).toBe(!part)
  }
  expect(scans).toBe(initial)
})

test('unnamed rules are searchable by each condition without changing the source', async () => {
  const { filter, card, openYaml, primary, write } = await profileEditor()
  for (const query of ['  demo- ', 'PHOTO', 'sNaPsHoT']) {
    await filter(query)
    expect(card(0)).toBeUndefined()
    expect(card(1)).toBeDefined()
    expect(card(2)).toBeUndefined()
  }
  await filter('  ')
  expect(card(0)).toBeDefined()
  expect((await openYaml()).value).toBe(profileSource)
  await primary('models').fire('onClick')
  expect(write).not.toHaveBeenCalled()
})

test('search ignores non-text match entries and scalar selectors, but keeps numeric labels', async () => {
  const source = 'model_defaults:\n  profiles:\n    - name: null\n      match: { contains: literal, exact: [null, 410, false, Demo] }\n    - name: 2026\n'
  const { filter, card, openYaml } = await profileEditor(source)
  for (const query of ['410', 'false', 'literal']) {
    await filter(query)
    expect(card(0)).toBeUndefined()
  }
  await filter('Demo')
  expect(card(0)).toBeDefined()
  await filter('2026')
  expect(card(1)).toBeDefined()
  expect((await openYaml()).value).toBe(source)
})

test('a name edit that stops matching the search keeps the same input until the next filter', async () => {
  const { filter, card, openYaml } = await profileEditor(profileSource.replace('    - match:', '    - name: Middle\n      match:'))
  await filter('middle')
  const row = card(1)!
  for (const name of ['r', 'renamed']) {
    row.fire('onUpdate:profile', { ...row.props.profile as object, name })
    await nextTick()
    expect(card(1) === row).toBeTrue()
  }
  await filter('mid')
  expect(card(1)).toBeUndefined()
  await filter('renamed')
  expect(card(1)).toBeDefined()
  const yaml = (await openYaml()).value
  expect(yaml).toContain('name: "renamed"')
  expect(yaml).toContain('custom: 0012 # keep')
  expect(yaml.match(/name: Other/g)).toHaveLength(2)
})

test('deleting a filtered group removes its own YAML node and no other rule', async () => {
  const { filter, card, openYaml } = await profileEditor()
  await filter('photo')
  const pending = card(1)!.fire('onDelete')
  useConfirm().handleConfirm()
  await pending; await nextTick()
  expect(card(1)).toBeUndefined()
  await filter('')
  const yaml = (await openYaml()).value
  expect(yaml.match(/name: Other/g)).toHaveLength(2)
  expect(yaml).not.toContain('0012')
  expect(yaml).toContain('custom: "off"')
})

test('deleting a rule does not move its unfinished inputs to the next identically named group', async () => {
  const { card } = await profileEditor('model_defaults: {profiles: [{name: Same}, {name: Same}]}\n')
  const second = card(1)
  const pending = card(0)!.fire('onDelete')
  useConfirm().handleConfirm()
  await pending; await nextTick()
  expect(card(0) === second).toBeTrue()
})

test('unsupported model rule containers keep the YAML draft accessible without enabling destructive edits', async () => {
  const source = 'model_defaults: {profiles: {custom: true}}\n'
  const { root, openYaml, primary, write } = await profileEditor(source)
  expect(root.content).toContain('model_defaults.profiles')
  expect(root.find(n => n.props.title === '重置模型分组为官方推荐规则')!.props.disabled).toBeTrue()
  expect((await openYaml()).value).toBe(source)
  await primary('models').fire('onClick')
  expect(write).not.toHaveBeenCalled()
})

const yamlPosition = (field: Host) => [
  field.scrollTop, field.scrollLeft, field.selectionStart, field.selectionEnd, field.selectionDirection,
]

async function switchableSource(source: string) {
  const ui = await profileEditor(source)
  const visual = async () => {
    ui.root.find(n => n.props['data-card'] === 'SegmentedControl.vue')!.fire('onUpdate:modelValue', 'visual')
    await nextTick()
  }
  const field = await ui.openYaml()
  field.scrollTop = 371
  field.scrollLeft = 86
  field.setSelectionRange(2, 6, 'backward')
  return { ...ui, field, visual }
}

test('returning from the visual form restores the latest LF selection, both axes and the gutter without a read', async () => {
  const source = '# 📌 note\r\n# next\r\n'.repeat(50)
  const { field, root, read, write, visual, openYaml, primary } = await switchableSource(source)
  const calls = read.mock.calls.length
  let previous = field
  for (const [top, left, start, end, direction] of [[0, 44, 0, 0, 'none'], [850, 0, 2, 13, 'forward']] as const) {
    await visual()
    expect(root.find(n => n.tag === 'textarea')).toBeUndefined()
    const current = await openYaml()
    expect(current === previous).toBeFalse()
    expect(current.value).toBe(source.replaceAll('\r\n', '\n'))
    expect(yamlPosition(current)).toEqual(yamlPosition(previous))
    expect(current.parent!.children.find(n => n.props['aria-hidden'] === 'true')!.scrollTop).toBe(previous.scrollTop)
    current.scrollTop = top
    current.scrollLeft = left
    current.setSelectionRange(start, end, direction)
    previous = current
  }
  await visual()
  expect(yamlPosition(await openYaml())).toEqual(yamlPosition(previous))
  await primary('models').fire('onClick')
  expect(read).toHaveBeenCalledTimes(calls)
  expect(write).not.toHaveBeenCalled()
})

test('a failed parse stays in the same textarea; a corrected local draft can round-trip with its own caret', async () => {
  const { field, visual, openYaml, root, primary, write } = await switchableSource(profileSource)
  field.type('oops: [\n')
  await visual()
  expect(root.find(n => n.tag === 'textarea') === field).toBeTrue()
  field.type('# corrected\n' + profileSource)
  field.setSelectionRange(9, 9, 'forward')
  await visual()
  const current = await openYaml()
  expect(yamlPosition(current)).toEqual(yamlPosition(field))
  expect(current.value).toBe(field.value)
  expect(write).not.toHaveBeenCalled()
  await primary('models').fire('onClick')
  expect(write.mock.calls).toEqual([[field.value, 'a'.repeat(64)]])
})

test.each(['same', 'conflict', 'replacement', 'revision', 'parse failure', 'visual edit', 'session', 'composition'])(
  'only the original editor and same parsed draft own the YAML position: %s', async mode => {
    const { field, openYaml, visual, card, read, write, root } = await switchableSource(profileSource)
    if (mode === 'conflict') field.type('# local\n' + profileSource)
    if (mode === 'composition') field.value = '# composing\n' + field.value
    await visual()
    if (mode === 'session') setToken('')
    else if (mode === 'visual edit') {
      const first = card(0)!
      first.fire('onUpdate:profile', { ...first.props.profile as object, name: 'Edited' })
      await nextTick()
    } else if (mode !== 'composition') {
      if (mode !== 'same') {
        const text = mode === 'parse failure' ? 'oops: [\n' : mode === 'revision' ? profileSource : '# external\n' + profileSource
        read.mockResolvedValueOnce({ ...yamlSnapshot('b'), yaml_content: text })
      }
      await refreshCurrentPage()
      await nextTick()
    }
    const current = await openYaml()
    if (mode === 'same' || mode === 'conflict') {
      expect(current.value).toBe(field.value)
      expect(yamlPosition(current)).toEqual(yamlPosition(field))
      if (mode === 'conflict') expect(root.content).toContain('尚未覆盖本地草稿')
    } else {
      expect(yamlPosition(current)).toEqual([0, 0, 0, 0, 'none'])
      if (mode === 'replacement') expect(current.value).toBe('# external\n' + profileSource)
      if (mode === 'parse failure') expect(current.value).toBe('oops: [\n')
      if (mode === 'visual edit') expect(current.value).toContain('Edited')
    }
    expect(write).not.toHaveBeenCalled()
  },
)


function indent(editor: Host, options = {}) {
  let prevented = false
  editor.fire('onKeydown', { key: 'Tab', target: editor, ...options, preventDefault() { prevented = true } })
  return prevented
}

test('YAML Tab uses textarea coordinates without shifting a CRLF edit into the previous value', async () => {
  const source = '# 📌\r\nname: previous\r\n# note\r\n'
  const { openYaml, primary, write } = await mountEditor(source)
  const editor = await openYaml()
  expect(editor.value).toBe(source.replaceAll('\r\n', '\n'))
  const index = editor.value.indexOf('# note')
  editor.setSelectionRange(index, index)
  expect(indent(editor)).toBeTrue()
  await nextTick()
  expect([editor.selectionStart, editor.selectionEnd]).toEqual([index + 2, index + 2])
  await primary('models').fire('onClick')
  expect(write.mock.calls).toEqual([[source.replace('# note', '  # note'), 'a'.repeat(64)]])
})

test('YAML Tab indents the selected lines without deleting text or including the next line', async () => {
  const source = '# first\n# second\n# third\n'
  const { openYaml, primary, write } = await mountEditor(source)
  const editor = await openYaml()
  editor.setSelectionRange(3, source.indexOf('# third'), 'backward')
  expect(indent(editor)).toBeTrue()
  await nextTick()
  expect(editor.selectionDirection).toBe('backward')
  expect(editor.value.slice(editor.selectionStart, editor.selectionEnd)).toBe('  # first\n  # second\n')
  await primary('models').fire('onClick')
  expect(write.mock.calls).toEqual([['  # first\n  # second\n# third\n', 'a'.repeat(64)]])
})

test('YAML Shift+Tab can leave the editor and modified or composing Tab cannot mutate a selection', async () => {
  const source = '# sample\n'
  const { openYaml, primary, write } = await mountEditor(source)
  const editor = await openYaml()
  editor.setSelectionRange(0, source.length)
  for (const key of ['shiftKey', 'ctrlKey', 'metaKey', 'altKey', 'isComposing']) {
    expect(indent(editor, { [key]: true })).toBeFalse()
  }
  await primary('models').fire('onClick')
  expect(write).not.toHaveBeenCalled()
})

test('typing and reverting in a CRLF draft does not produce a write just to convert newlines', async () => {
  const source = '# first\r\n# second\r\n'
  const { openYaml, primary, write } = await mountEditor(source)
  const editor = await openYaml()
  editor.type('# first\n# second!\n')
  await nextTick()
  editor.type('# first\n# second\n')
  await nextTick()
  await primary('models').fire('onClick')
  expect(write).not.toHaveBeenCalled()
})

test('clearing and restoring mixed-line YAML does not change the accepted source bytes', async () => {
  const { openYaml, primary, write } = await mountEditor('# A\r\n# B\n# C\r\n')
  const editor = await openYaml()
  editor.type('')
  await nextTick()
  editor.type('# A\n# B\n# C\n')
  await nextTick()
  await primary('models').fire('onClick')
  expect(write).not.toHaveBeenCalled()
})

test('ordinary YAML edits keep the line endings around edits in mixed files', async () => {
  const { openYaml, primary, write } = await mountEditor('# A\r\n# B\n# C\r\n# D\n')
  const editor = await openYaml()
  editor.type('# A\n# B\n# extra\n# C\n# D\n')
  await nextTick()
  editor.type('# B\n# extra\n# C\n# D\n')
  await nextTick()
  await primary('models').fire('onClick')
  expect(write.mock.calls).toEqual([['# B\n# extra\r\n# C\r\n# D\n', 'a'.repeat(64)]])
})

test('a YAML save refreshes both visited settings cards, even if their previous refresh finishes last', async () => {
  const { show, selection, locked, panel, saveYaml, levels, reconnect } = await mountEditor()
  await show('thinking'); await show('transport')
  expect([selection().props.value, locked()]).toEqual(['LOW', false])
  expect(panel('transport').content).toContain('配置值：30 秒')
  const slowLevels = Promise.withResolvers<typeof initialLevels>(), slowGrace = Promise.withResolvers<ReturnType<typeof grace>>()
  levels.mockReturnValueOnce(slowLevels.promise).mockResolvedValue(savedLevels)
  reconnect.mockReturnValueOnce(slowGrace.promise).mockResolvedValue(grace(87, 'd'))
  // Start each refresh while its card is visible; both are still pending at the YAML write.
  await show('thinking')
  const refresh = refreshCurrentPage()
  await show('transport')
  const refreshTransport = refreshCurrentPage()
  await saveYaml()
  slowLevels.resolve(initialLevels); slowGrace.resolve(grace(30, 'c'))
  await Promise.all([refresh, refreshTransport])
  await show('thinking'); await show('transport')
  expect([selection().props.value, locked(), panel('transport').content.includes('配置值：87 秒')]).toEqual(['HIGH', true, true])
  expect(levels.mock.calls.map(([force]) => force)).toEqual([false, false, false])
  expect(reconnect).toHaveBeenCalledTimes(3)
})

test('a sibling save updates effective settings without submitting or erasing either local draft', async () => {
  const { show, thinking, selection, locked, primary, panel, saveYaml, levels, reconnect } = await mountEditor()
  await show('thinking')
  selection().fire('onChange', { target: { value: 'MEDIUM' } })
  await show('transport')
  const input = panel('transport').querySelector('#disconnect-grace')!
  input.type('42')
  levels.mockResolvedValue(savedLevels); reconnect.mockResolvedValue(grace(87, 'd'))
  const save = spyOn(systemApi, 'updateThinkingLevelsConfig').mockResolvedValue({ ...levelSnapshot('MEDIUM', true), ok: true })
  try {
    await saveYaml()
    await show('transport')
    expect([input.value, panel('transport').content.includes('配置值：87 秒')]).toEqual(['42', true])
    await show('thinking')
    expect([selection().props.value, locked()]).toEqual(['MEDIUM', true])
    expect(thinking().content).toContain('深度思考 (HIGH)')
    expect(save).not.toHaveBeenCalled()
    await primary('thinking').fire('onClick')
    expect(save.mock.calls).toEqual([[{ models: [{ model: 'demo', level: 'MEDIUM' }] }]])
  } finally { save.mockRestore() }
})

const yamlSnapshot = (key: string) => ({
  ...updated, yaml_revision: key.repeat(64), yaml_content: `# ${key}\nnetwork: {disconnect_grace_seconds: 30}\n`,
})
const localYaml = '# local\n'

const yamlReceipt = (key: string) => ({ ok: true, message: 'ok', yaml_revision: key.repeat(64) })

async function pendingYaml() {
  const nav = settingsHistory()
  const ui = await mountEditor(yamlSnapshot('a').yaml_content, nav)
  const ack = Promise.withResolvers<ReturnType<typeof yamlReceipt>>()
  ui.write.mockReturnValueOnce(ack.promise)
  const field = await ui.openYaml()
  field.type(yamlSnapshot('b').yaml_content)
  const submit = () => ui.primary('models').fire('onClick')
  const task = submit()
  const toasts = () => useToastStore().toasts.map(t => t.type)
  return { ...ui, nav, ack, task, submit, toasts }
}

test.each(['success', 'lost', 'malformed', 'timeout', 'server'])('a previous YAML write (%s) reconciles only the mounted page', async kind => {
  const { nav, ack, task, openYaml, show, levels, selection, read, write, toasts } = await pendingYaml()
  await nav.go(2, '/accounts', true)
  await nav.go(1)
  const field = await openYaml()
  expect(field.value).toBe(yamlSnapshot('a').yaml_content)
  await show('thinking')
  levels.mockResolvedValue(savedLevels)
  read.mockResolvedValue(yamlSnapshot('b'))
  const before = read.mock.calls.length
  if (kind === 'success') ack.resolve(yamlReceipt('b'))
  else if (kind === 'malformed') ack.resolve({} as never)
  else if (kind === 'lost') ack.reject(new Error('offline'))
  else ack.reject(new ApiError(kind === 'timeout' ? 408 : 503, 'unknown'))
  await task; await settingsTick()
  expect([field.value, selection().props.value, toasts()]).toEqual([yamlSnapshot('b').yaml_content, 'HIGH', []])
  expect(read).toHaveBeenCalledTimes(before + 1)
  expect(levels).toHaveBeenCalledTimes(2)
  expect(write).toHaveBeenCalledTimes(1)
})

test('a replacement editor can edit but not submit over a pending YAML write', async () => {
  const { nav, ack, task, openYaml, submit, primary, panel, read, write, toasts } = await pendingYaml()
  await nav.go(3, '/settings', true)
  const field = await openYaml()
  field.type(localYaml)
  const busy = primary('models').props.loading
  await submit()
  read.mockResolvedValue(yamlSnapshot('b'))
  ack.resolve(yamlReceipt('b')); await task; await settingsTick()
  expect([busy, primary('models').props.loading, field.value, toasts()]).toEqual([true, false, localYaml, ['warning']])
  expect(panel('models').content).toContain('载入最新配置')
  await submit()
  expect(write).toHaveBeenCalledTimes(1)
  const load = panel('models').find(n => n.props['data-card'] === 'Button.vue' && n.content.includes('载入最新配置'))!
  const recovery = load.fire('onClick')
  useConfirm().handleConfirm()
  await recovery; await nextTick()
  expect(field.value).toBe(yamlSnapshot('b').yaml_content)
  field.type('# merged\n')
  await submit()
  expect(write.mock.calls).toEqual([[yamlSnapshot('b').yaml_content, 'a'.repeat(64)], ['# merged\n', 'b'.repeat(64)]])
})

test.each([true, false])('post-write verification supersedes even the return visit initial GET (old first: %p)', async oldFirst => {
  const { nav, ack, task, read, openYaml, write } = await pendingYaml()
  const before = Promise.withResolvers<ReturnType<typeof yamlSnapshot>>()
  const after = Promise.withResolvers<ReturnType<typeof yamlSnapshot>>()
  read.mockReturnValueOnce(before.promise).mockReturnValueOnce(after.promise)
  await nav.go(2, '/accounts', true)
  await nav.go(1)
  const signal = read.mock.calls.at(-1)![0]
  ack.resolve(yamlReceipt('b')); await task; await settingsTick()
  if (oldFirst) { before.resolve(yamlSnapshot('a')); await settingsTick() }
  after.resolve(yamlSnapshot('c')); await settingsTick()
  if (!oldFirst) { before.resolve(yamlSnapshot('a')); await settingsTick() }
  expect((await openYaml()).value).toBe(yamlSnapshot('c').yaml_content)
  expect(signal?.aborted).toBe(true)
  expect(write).toHaveBeenCalledTimes(1)
})

test.each([400, 409])('a detached YAML rejection (%i) releases the lock without replacing the current draft', async status => {
  const { nav, ack, task, read, openYaml, primary, panel, toasts } = await pendingYaml()
  await nav.go(3, '/settings', true)
  const field = await openYaml()
  field.type(localYaml)
  const before = read.mock.calls.length
  ack.reject(new ApiError(status, 'old error')); await task; await settingsTick()
  expect([primary('models').props.loading, field.value, toasts(), read.mock.calls.length]).toEqual([false, localYaml, [], before])
  expect(panel('models').content).not.toContain('载入最新配置')
})

test.each(['success', 'failure', 'conflict'])('old YAML receipt (%s) cannot notify, re-read or unlock a new login', async kind => {
  const { nav, ack, task, openYaml, write, read, primary, submit, toasts } = await pendingYaml()
  await nav.go(2, '/accounts', true)
  setToken('next')
  try {
    await nav.go(1)
    const field = await openYaml()
    field.type(localYaml)
    const before = read.mock.calls.length
    const next = Promise.withResolvers<ReturnType<typeof yamlReceipt>>()
    write.mockReturnValueOnce(next.promise)
    const saving = submit()
    if (kind === 'success') ack.resolve(yamlReceipt('b'))
    else ack.reject(new ApiError(kind === 'conflict' ? 409 : 503, 'obsolete'))
    await task; await nextTick()
    const state = [primary('models').props.loading, field.value, toasts(), read.mock.calls.length]
    read.mockResolvedValue({ ...yamlSnapshot('c'), yaml_content: localYaml })
    next.resolve(yamlReceipt('c')); await saving; await settingsTick()
    expect(state).toEqual([true, localYaml, [], before])
    expect([primary('models').props.loading, toasts(), read.mock.calls.length]).toEqual([false, ['success'], before + 1])
    expect(write).toHaveBeenCalledTimes(2)
  } finally { setToken('') }
})

test('a YAML receipt while away does not read in the background or reload twice on return', async () => {
  const { nav, ack, task, read, openYaml, toasts } = await pendingYaml()
  await nav.go(2, '/accounts', true)
  const before = read.mock.calls.length
  read.mockResolvedValue(yamlSnapshot('b'))
  ack.resolve(yamlReceipt('b')); await task; await settingsTick()
  expect([read.mock.calls.length, toasts()]).toEqual([before, []])
  await nav.go(1)
  expect((await openYaml()).value).toBe(yamlSnapshot('b').yaml_content)
  expect(read).toHaveBeenCalledTimes(before + 1)
})

async function pendingLevel() {
  const nav = settingsHistory()
  const ui = await mountEditor(undefined, nav)
  const ack = Promise.withResolvers<typeof savedLevels & { ok: boolean }>()
  const put = spyOn(systemApi, 'updateThinkingLevelsConfig').mockReturnValue(ack.promise)
  const before = restore
  restore = () => { before?.(); put.mockRestore() }
  await ui.show('thinking')
  const choose = (value: string) => ui.selection().fire('onChange', { target: { value } })
  const save = () => ui.primary('thinking')
  const submit = () => save().fire('onClick')
  choose('HIGH')
  const task = submit()
  await nav.go(2, '/accounts', true)
  const back = () => nav.go(1)
  const succeed = () => ack.resolve({ ...savedLevels, ok: true })
  const toasts = () => useToastStore().toasts.map(t => t.type)
  return { ...ui, task, ack, put, choose, save, submit, nav, back, succeed, toasts }
}

test.each(['success', 'lost', 'malformed', 'timeout', 'server'])('a detached thinking PUT (%s) invalidates both snapshots, not the new draft', async kind => {
  const { back, succeed, choose, save, submit, ack, task, put, levels, read, openYaml, selection, locked, toasts } = await pendingLevel()
  await back()
  expect(selection().props.value).toBe('LOW')
  choose('MEDIUM')
  await nextTick()
  expect([save().props.loading, save().props.disabled]).toEqual([true, true])
  await submit()
  levels.mockResolvedValue(savedLevels)
  read.mockResolvedValue(yamlSnapshot('b'))
  const before = read.mock.calls.length
  if (kind === 'success') succeed()
  else if (kind === 'malformed') ack.resolve({ ok: true } as never)
  else ack.reject(kind === 'lost' ? new Error('offline') : new ApiError(kind === 'timeout' ? 408 : 500, 'unknown'))
  await task; await settingsTick()
  expect([selection().props.value, locked(), save().props.disabled, toasts()]).toEqual(['MEDIUM', true, false, []])
  expect([put.mock.calls.length, levels.mock.calls.map(([force]) => force), read.mock.calls.length]).toEqual([1, [false, false, false], before + 1])
  expect((await openYaml()).value).toBe(yamlSnapshot('b').yaml_content)
})

test.each([true, false])('a detached receipt supersedes both reads on return (old first: %p)', async oldFirst => {
  const { levels, read, back, succeed, task, selection, openYaml, put } = await pendingLevel()
  const old = Promise.withResolvers<typeof initialLevels>(), latest = Promise.withResolvers<typeof savedLevels>()
  levels.mockReturnValueOnce(old.promise).mockReturnValueOnce(latest.promise)
  const oldConfig = Promise.withResolvers<typeof updated>()
  read.mockReturnValueOnce(oldConfig.promise).mockResolvedValue(yamlSnapshot('b'))
  await back()
  const signals = [levels.mock.calls[1]![1], read.mock.calls.at(-1)![0]]
  succeed(); await task; await settingsTick()
  const stale = () => { old.resolve(initialLevels); oldConfig.resolve(updated) }
  if (oldFirst) { stale(); await settingsTick() }
  latest.resolve(savedLevels); await settingsTick()
  if (!oldFirst) { stale(); await settingsTick() }
  expect(signals.map(s => s?.aborted)).toEqual([true, true])
  expect(selection().props.value).toBe('HIGH')
  expect((await openYaml()).value).toBe(yamlSnapshot('b').yaml_content)
  expect(put).toHaveBeenCalledTimes(1)
})

test.each(['pending', 'reading', 'failed'])('an explicit return to the old value during %s survives verification', async phase => {
  const { levels, back, choose, thinking, save, submit, selection, locked, put, succeed, task } = await pendingLevel()
  await back()
  const verify = Promise.withResolvers<typeof savedLevels>()
  levels.mockReturnValueOnce(verify.promise)
  const edit = () => {
    choose('MEDIUM'); choose('LOW')
    const toggle = () => thinking().find(n => n.props.role === 'switch')!.fire('onClick')
    toggle(); toggle()
  }
  if (phase === 'pending') edit()
  succeed(); await task; await settingsTick()
  if (phase === 'reading') edit()
  if (phase === 'failed') {
    expect(levels).toHaveBeenCalledTimes(3)
    verify.reject(new Error('offline')); await settingsTick()
    expect(thinking().find(n => n.props.role === 'alert')).toBeDefined()
    edit()
    await nextTick()
    expect(save().props.disabled).toBeTrue()
    levels.mockResolvedValue(savedLevels)
    expect(await refreshCurrentPage()).toBeTrue()
  } else verify.resolve(savedLevels)
  await settingsTick()
  expect([selection().props.value, locked(), save().props.disabled]).toEqual(['LOW', false, false])
  put.mockResolvedValue({ ...initialLevels, ok: true })
  await submit()
  expect(put.mock.calls).toEqual([
    [{ models: [{ model: 'demo', level: 'HIGH' }] }],
    [{ models: [{ model: 'demo', level: 'LOW', locked: false }] }],
  ])
})

test('a queued refresh on the new page serves as the sole directory check, even after switching tabs', async () => {
  const { back, show, levels, selection, succeed, task, put } = await pendingLevel()
  await back()
  const verify = Promise.withResolvers<typeof savedLevels>()
  levels.mockReturnValueOnce(verify.promise)
  const during = refreshCurrentPage()
  await show('models')
  expect(levels).toHaveBeenCalledTimes(2)
  succeed(); await task; await settingsTick()
  await show('thinking')
  const after = refreshCurrentPage()
  expect(levels).toHaveBeenCalledTimes(3)
  verify.resolve(savedLevels)
  expect(await Promise.all([during, after])).toEqual([true, true])
  expect(selection().props.value).toBe('HIGH')
  expect(put).toHaveBeenCalledTimes(1)
})

test('an unmounted thinking card cannot trigger a background read or post feedback', async () => {
  const { back, levels, selection, succeed, task, read, toasts } = await pendingLevel()
  const before = read.mock.calls.length
  levels.mockResolvedValue(savedLevels)
  succeed(); await task; await settingsTick()
  expect([levels.mock.calls.length, read.mock.calls.length, toasts()]).toEqual([1, before, []])
  await back()
  expect([levels.mock.calls.length, read.mock.calls.length, selection().props.value]).toEqual([2, before + 1, 'HIGH'])
})

test('a fresh settings page without the card checks only the configuration until the card opens', async () => {
  const { nav, levels, show, openYaml, selection, succeed, task, read, toasts } = await pendingLevel()
  await nav.go(3, '/settings', true)
  const field = await openYaml()
  field.type(localYaml)
  levels.mockResolvedValue(savedLevels)
  read.mockResolvedValue(yamlSnapshot('b'))
  const before = read.mock.calls.length
  succeed(); await task; await settingsTick()
  expect([levels.mock.calls.length, read.mock.calls.length, field.value, toasts()]).toEqual([1, before + 1, localYaml, ['warning']])
  await show('thinking')
  expect([levels.mock.calls.length, selection().props.value]).toEqual([2, 'HIGH'])
})

test('a detached rejection leaves the new draft alone and retires no-op choices', async () => {
  const { back, ack, task, read, levels, choose, save, selection, locked, thinking, toasts } = await pendingLevel()
  await back()
  choose('MEDIUM')
  const toggle = () => thinking().find(n => n.props.role === 'switch')!.fire('onClick')
  toggle(); toggle()
  const before = read.mock.calls.length
  ack.reject(new ApiError(400, 'unsupported')); await task; await settingsTick()
  expect([save().props.disabled, read.mock.calls.length, levels.mock.calls.length, toasts()]).toEqual([false, before, 2, []])
  levels.mockResolvedValue(savedLevels)
  expect(await refreshCurrentPage()).toBeTrue()
  expect([selection().props.value, locked()]).toEqual(['MEDIUM', true])
})

test.each(['success', 'lost', 'rejected'])('an older login’s %s cannot release or re-read for a new thinking write', async kind => {
  const { back, show, choose, ack, task, put, submit, save, succeed, levels, read, toasts } = await pendingLevel()
  setToken('another')
  try {
    await back(); await show('thinking')
    const next = Promise.withResolvers<typeof savedLevels & { ok: boolean }>()
    put.mockReturnValueOnce(next.promise)
    choose('MEDIUM')
    const saving = submit()
    const before = read.mock.calls.length
    if (kind === 'success') succeed()
    else ack.reject(new ApiError(kind === 'lost' ? 503 : 401, 'obsolete'))
    await task; await settingsTick()
    const state = [save().props.loading, levels.mock.calls.length, read.mock.calls.length, toasts()]
    next.resolve({ ...levelSnapshot('MEDIUM', false), ok: true })
    await saving; await settingsTick()
    expect(state).toEqual([true, 2, before, []])
    expect([put.mock.calls.length, levels.mock.calls.length, read.mock.calls.length, toasts()]).toEqual([2, 2, before + 1, ['success']])
  } finally { setToken('') }
})

test('a no-op selection on the old snapshot can be explicitly undone before verification', async () => {
  const { back, choose, thinking, levels, succeed, task, selection, save } = await pendingLevel()
  await back()
  choose('MEDIUM'); choose('LOW'); await nextTick()
  const undo = () => thinking().find(n => n.props.title === '撤销此行的未保存更改')
  expect(undo()).toBeDefined()
  undo()!.fire('onClick'); await nextTick()
  expect(undo()).toBeUndefined()
  levels.mockResolvedValue(savedLevels)
  succeed(); await task; await settingsTick()
  expect([selection().props.value, save().props.disabled]).toEqual(['HIGH', true])
})

test('a rejected current choice refreshes only the directory and pauses the retired level', async () => {
  const { show, primary, thinking, selection, read, levels } = await mountEditor()
  const put = spyOn(systemApi, 'updateThinkingLevelsConfig').mockRejectedValue(new ApiError(400, 'no longer supported'))
  try {
    await show('thinking')
    selection().fire('onChange', { target: { value: 'HIGH' } })
    levels.mockResolvedValue({ models: [{ ...initialLevels.models[0]!, supportedLevels: [1] }], unlisted: [] })
    const before = read.mock.calls.length
    await primary('thinking').fire('onClick')
    await settingsTick()
    expect([read.mock.calls.length, levels.mock.calls.length, put.mock.calls.length]).toEqual([before, 2, 1])
    expect(thinking().content).toContain('原选档位 HIGH')
    expect(primary('thinking').props.disabled).toBeTrue()
  } finally { put.mockRestore() }
})

async function conflictEditor() {
  const editor = await mountEditor(yamlSnapshot('a').yaml_content)
  const { panel, primary, write } = editor
  const field = await editor.openYaml()
  field.type(localYaml)
  const load = () => panel('models').find(n => n.props['data-card'] === 'Button.vue' && n.content.includes('载入最新配置'))
  async function conflict() {
    write.mockRejectedValueOnce(new ApiError(409, 'conflict'))
    await primary('models').fire('onClick')
    await settingsTick()
    expect(load()).toBeDefined()
  }
  return { ...editor, field, conflict, load, recover: () => load()!.fire('onClick'), dialog: useConfirm() }
}

test.each(['hidden', 'return', 'failure', 'session'])('obsolete YAML recovery cannot interrupt another visit (%s)', async mode => {
  const { conflict, show, read, field, recover, dialog, load, write } = await conflictEditor()
  await conflict()
  const pending = Promise.withResolvers<ReturnType<typeof yamlSnapshot>>()
  read.mockReturnValueOnce(pending.promise)
  const task = recover()
  const signal = read.mock.calls.at(-1)![0]
  if (mode === 'session') setToken('replacement')
  else await show('general')
  if (mode === 'return') await show('models')
  const count = useToastStore().toasts.length
  if (mode === 'failure') pending.reject(new Error('retired read'))
  else pending.resolve(yamlSnapshot('b'))
  await settingsTick()
  expect(dialog.isOpen.value).toBeFalse()
  await task
  expect(useToastStore().toasts).toHaveLength(count)
  expect(load()!.props.loading).toBeFalse()
  expect(field.value).toBe(localYaml)
  expect(write).toHaveBeenCalledTimes(1)
  if (mode !== 'session') expect(signal?.aborted).toBeTrue()
})

test.each([true, false])('a new YAML recovery owns its dialog and busy state (retired first: %p)', async retiredFirst => {
  const { conflict, show, read, recover, load, dialog, field, write } = await conflictEditor()
  await conflict()
  const first = Promise.withResolvers<typeof updated>(), second = Promise.withResolvers<typeof updated>()
  read.mockReturnValueOnce(first.promise).mockReturnValueOnce(second.promise)
  const old = recover()
  await show('general')
  await show('models')
  expect(load()!.props.loading).toBeFalse()
  const next = recover()
  if (retiredFirst) {
    first.resolve(yamlSnapshot('b'))
    await old; await settingsTick()
    expect(load()!.props.loading).toBeTrue()
    expect(dialog.isOpen.value).toBeFalse()
  }
  second.resolve(yamlSnapshot('c'))
  await settingsTick()
  expect(dialog.options.value.confirmText).toBe('放弃草稿并载入')
  dialog.handleConfirm()
  await next
  if (!retiredFirst) {
    first.resolve(yamlSnapshot('b'))
    await old
  }
  await settingsTick()
  expect(field.value).toBe(yamlSnapshot('c').yaml_content)
  expect(load()).toBeUndefined()
  expect(write).toHaveBeenCalledTimes(1)
})

test('a pending recovery cannot replace the route guard or another open confirmation', async () => {
  const { conflict, guards, read, dialog, recover, field } = await conflictEditor()
  await conflict()
  for (const guard of [...guards.leaveGuards, ...guards.updateGuards, () => dialog.confirm('another action')]) {
    const slow = Promise.withResolvers<typeof updated>()
    read.mockReturnValueOnce(slow.promise)
    const task = recover()
    const prompt = guard()
    const original = dialog.options.value
    slow.resolve(yamlSnapshot('b'))
    await settingsTick()
    expect(dialog.options.value).toBe(original)
    dialog.handleCancel()
    expect(await prompt).toBeFalse()
    await task
    expect(field.value).toBe(localYaml)
  }
})

test.each(['before', 'after', 'cancel'])('a pre-conflict page refresh arriving %s confirmation cannot reset YAML or its revision', async order => {
  const { conflict, read, recover, field, primary, dialog, write, panel } = await conflictEditor()
  const slow = Promise.withResolvers<typeof updated>()
  read.mockReturnValueOnce(slow.promise).mockResolvedValueOnce(yamlSnapshot('b'))
  const top = refreshCurrentPage()
  await conflict()
  const task = recover()
  await settingsTick()
  expect(dialog.isOpen.value).toBeTrue()
  if (order === 'after') dialog.handleConfirm()
  if (order === 'cancel') dialog.handleCancel()
  await nextTick()
  slow.resolve({ ...yamlSnapshot('a'), log_level: 'WARNING' })
  expect(await top).toBeTrue()
  expect(panel('general').find(n => n.props['data-card'] === 'LogConfigCard.vue')!.props['initial-config'].log_level).toBe('WARNING')
  if (order === 'before') dialog.handleConfirm()
  await task
  if (order === 'cancel') {
    expect(field.value).toBe(localYaml)
    const retry = recover()
    dialog.handleConfirm()
    await retry
  }
  await settingsTick()
  expect(field.value).toBe(yamlSnapshot('b').yaml_content)
  expect(read).toHaveBeenCalledTimes(4)
  field.type('# merged\n')
  await primary('models').fire('onClick')
  expect(write.mock.calls).toEqual([[localYaml, 'a'.repeat(64)], ['# merged\n', 'b'.repeat(64)]])
})

test('a newer completed page refresh wins even when the YAML recovery is still pending', async () => {
  const { conflict, read, recover, field, dialog, write } = await conflictEditor()
  await conflict()
  const slow = Promise.withResolvers<typeof updated>()
  read.mockReturnValueOnce(slow.promise).mockResolvedValueOnce(yamlSnapshot('c'))
  const task = recover()
  expect(await refreshCurrentPage()).toBeTrue()
  expect(dialog.isOpen.value).toBeFalse()
  slow.resolve(yamlSnapshot('b'))
  await settingsTick()
  expect(dialog.isOpen.value).toBeTrue()
  dialog.handleConfirm()
  await task; await nextTick()
  expect(field.value).toBe(yamlSnapshot('c').yaml_content)
  expect(write).toHaveBeenCalledTimes(1)
})

test.each(['draft', 'server', 'identical'])('discard YAML confirmation checks the same draft and source (%s)', async change => {
  const { conflict, recover, read, dialog, field, write } = await conflictEditor()
  await conflict()
  read.mockResolvedValueOnce(yamlSnapshot('b'))
  const task = recover()
  await settingsTick()
  if (change === 'draft') field.type('# changed\n')
  else {
    read.mockResolvedValueOnce(yamlSnapshot(change === 'server' ? 'c' : 'b'))
    await refreshCurrentPage()
  }
  dialog.handleConfirm()
  await task; await settingsTick()
  expect(field.value).toBe(change === 'draft' ? '# changed\n' : change === 'server' ? localYaml : yamlSnapshot('b').yaml_content)
  expect(write).toHaveBeenCalledTimes(1)
})

test.each(['text', 'revision', 'missing', 'runtime'])('an invalid recovery %s cannot replace the draft, confirm, or trigger a PUT', async kind => {
  const { conflict, read, recover, field, dialog, primary, write } = await conflictEditor()
  await conflict()
  const invalid = yamlSnapshot('b')
  if (kind === 'text') invalid.yaml_content = undefined as never
  else if (kind === 'runtime') invalid.proxy_configured = 'no' as never
  else invalid.yaml_revision = kind === 'revision' ? 'bad' : ''
  read.mockResolvedValueOnce(invalid).mockResolvedValueOnce(yamlSnapshot('c'))
  const task = recover()
  await settingsTick()
  expect(dialog.isOpen.value).toBeFalse()
  await task
  await primary('models').fire('onClick')
  expect(field.value).toBe(localYaml)
  expect(write).toHaveBeenCalledTimes(1)
  const retry = recover()
  await settingsTick()
  dialog.handleConfirm()
  await retry; await nextTick()
  expect(field.value).toBe(yamlSnapshot('c').yaml_content)
})

test.each([400, 409])('a rejected YAML save (%i) does not reload sibling cards or consume their drafts', async status => {
  const { show, selection, saveYaml, write, levels, reconnect } = await mountEditor()
  await show('thinking')
  selection().fire('onChange', { target: { value: 'MEDIUM' } })
  write.mockRejectedValueOnce(new ApiError(status, 'invalid'))
  await saveYaml()
  await show('thinking')
  expect(selection().props.value).toBe('MEDIUM')
  expect(levels).toHaveBeenCalledTimes(1)
  expect(reconnect).not.toHaveBeenCalled()
})

test.each(['lost', 'timeout', 'empty', 'non-string', 'short', 'uppercase'])('an ambiguous YAML receipt (%s) triggers reads, never a retry or a false success', async kind => {
  const { show, selection, locked, panel, saveYaml, levels, reconnect, write } = await mountEditor()
  await show('thinking'); await show('transport')
  levels.mockResolvedValue(savedLevels); reconnect.mockResolvedValue(grace(87, 'd'))
  if (kind === 'empty') write.mockResolvedValueOnce({} as never)
  else if (kind === 'lost' || kind === 'timeout') write.mockRejectedValueOnce(kind === 'timeout' ? new ApiError(0, 'timeout') : new Error('offline'))
  else {
    const revision = kind === 'short' ? 'b' : kind === 'uppercase' ? 'B'.repeat(64) : ['b'.repeat(64)]
    write.mockResolvedValueOnce({ ok: true, message: 'ok', yaml_revision: revision as string })
  }
  await saveYaml()
  expect(write).toHaveBeenCalledTimes(1)
  expect(useToastStore().toasts.map(t => t.type)).toEqual(['warning'])
  expect([selection().props.value, locked(), panel('transport').content.includes('配置值：87 秒')]).toEqual(['HIGH', true, true])
  expect(panel('models').find(n => n.tag === 'textarea')!.value).toContain('HIGH')
})

test('failed reconciliation keeps the drafts but blocks a stale save until a successful page refresh', async () => {
  const { show, selection, locked, primary, thinking, saveYaml, levels, reconnect } = await mountEditor()
  await show('thinking')
  selection().fire('onChange', { target: { value: 'MEDIUM' } })
  levels.mockRejectedValueOnce(new Error('offline')).mockResolvedValue(savedLevels)
  await saveYaml()
  await show('thinking')
  expect(primary('thinking').props.disabled).toBe(true)
  expect(thinking().content).toContain('顶部刷新')
  expect(await refreshCurrentPage()).toBe(true)
  await nextTick()
  expect(thinking().content).not.toContain('顶部刷新')
  expect([selection().props.value, locked(), primary('thinking').props.disabled]).toEqual(['MEDIUM', true, false])
  expect(reconnect).not.toHaveBeenCalled()
})

test('a YAML confirmation received during a model save queues a fresh read after its receipt', async () => {
  const { show, selection, locked, primary, saveYaml, levels } = await mountEditor()
  await show('thinking')
  selection().fire('onChange', { target: { value: 'MEDIUM' } })
  await nextTick()
  const ack = Promise.withResolvers<typeof initialLevels & { ok: boolean }>()
  const save = spyOn(systemApi, 'updateThinkingLevelsConfig').mockReturnValue(ack.promise)
  try {
    const pending = primary('thinking').fire('onClick')
    levels.mockResolvedValue(savedLevels)
    await saveYaml()
    expect(levels).toHaveBeenCalledTimes(1)
    ack.resolve({ ...levelSnapshot('MEDIUM', false), ok: true })
    await pending; await show('thinking')
    expect([selection().props.value, locked()]).toEqual(['HIGH', true])
    expect(levels.mock.calls.map(([force]) => force)).toEqual([false, false])
    expect(save).toHaveBeenCalledTimes(1)
  } finally { save.mockRestore() }
})

const stock = { success: 8, error: 2, bytes: 1024, keep: 10 }
const empty = { ...stock, success: 0, error: 0, bytes: 0 }
const logged = { ok: true, log_level: 'WARNING', dump_requests: false, debug_env_active: false,
  dump_to_file: false, dump_dir: 'dumps', upstream_snapshot_keep: 10 }
const updated = { ...logged, port: 8080, auth_enabled: true, proxy_configured: false, yaml_revision: null, yaml_content: '' }
const cleared = { ok: true, scope: 'all', removed: { success: 8, error: 2 } }

test('a partial config status is not a full read, even with a plausible document', async () => {
  const send = spyOn(globalThis, 'fetch').mockResolvedValueOnce(Response.json(updated, { status: 206 }))
    .mockResolvedValueOnce(Response.json(updated))
  try {
    await expect(systemApi.getConfig()).rejects.toMatchObject({ status: 206 })
    expect(await systemApi.getConfig()).toEqual(updated)
  } finally { send.mockRestore() }
})

test('an incomplete initial config cannot create a default form; a compatible retry works', async () => {
  const ui = await mountLogging()
  ui.read.mockResolvedValueOnce({ yaml_content: 'logging: {}', yaml_revision: 'a'.repeat(64) } as never)
  await ui.remount()
  expect(ui.section().content).toContain('暂时无法读取配置')
  expect(ui.section().content).not.toContain('免密访问模式')
  expect(!!ui.directory()).toBeFalse()
  ui.read.mockResolvedValueOnce({ port: 65535, proxy_configured: false, auth_enabled: true, yaml_content: '', yaml_revision: null })
  expect(await refreshCurrentPage()).toBeTrue()
  expect(ui.select().props['model-value']).toBe('INFO')
  expect(ui.directory().props['model-value']).toBe('')
  expect(ui.inventory).toHaveBeenCalledTimes(3)
})

test('invalid runtime fields cannot consume a matching draft or replace the last configuration', async () => {
  const ui = await mountLogging()
  ui.read.mockResolvedValue(updated)
  await refreshCurrentPage()
  ui.directory().fire('onUpdate:modelValue', 'my-edit')
  await nextTick()
  const alert = () => ui.root.find(n => n.props.role === 'alert' && n.content.includes('上次读取'))
  for (const patch of [
    { port: undefined }, { port: -1 }, { port: 65536 }, { port: 8.5 }, { port: '8080' },
    { auth_enabled: undefined }, { proxy_configured: null }, { web_password_set: 0 }, { log_level: '  ' },
    { dump_requests: 1 }, { dump_to_file: 'false' }, { debug_env_active: [] }, { dump_dir: {} },
    { upstream_snapshot_keep: -1 }, { upstream_snapshot_keep: 1001 }, { upstream_snapshot_keep: 2.5 },
  ]) {
    ui.read.mockResolvedValueOnce({ ...updated, log_level: 'ERROR', dump_dir: 'my-edit', ...patch } as never)
    expect(await refreshCurrentPage()).toBeFalse()
    expect(!!alert()).toBeTrue()
    expect(ui.select().props['model-value']).toBe('WARNING')
    expect(ui.directory().props['model-value']).toBe('my-edit')
  }
  ui.read.mockResolvedValueOnce({ ...updated, port: 0, dump_dir: '', upstream_snapshot_keep: 0 })
  expect(await refreshCurrentPage()).toBeTrue()
  expect(!!alert()).toBeFalse()
  expect(ui.directory().props['model-value']).toBe('my-edit')
  await ui.submit()
  expect(ui.save.mock.calls).toEqual([[{ dump_dir: 'my-edit' }]])
})

test('a late incomplete page read cannot change a hidden YAML editor or acknowledge its text', async () => {
  const { openYaml, read, show, primary, write, panel } = await mountEditor()
  const field = await openYaml()
  field.type('# unsaved\n')
  const pending = Promise.withResolvers<typeof updated>()
  read.mockReturnValueOnce(pending.promise)
  const job = refreshCurrentPage()
  await show('general')
  pending.resolve({ ...yamlSnapshot('c'), yaml_content: field.value, auth_enabled: null } as never)
  expect(await job).toBeFalse()
  await show('models')
  expect(panel('models').find(n => n.tag === 'textarea')).toBe(field)
  expect(field.value).toBe('# unsaved\n')
  expect(useToastStore().toasts).toHaveLength(0)
  expect(await refreshCurrentPage()).toBeTrue()
  await primary('models').fire('onClick')
  expect(write.mock.calls).toEqual([['# unsaved\n', 'a'.repeat(64)]])
})

async function mountLogging() {
  siblings.set('LogConfigCard.vue', (await import('../src/components/settings/LogConfigCard.vue')).default)
  const inventory = spyOn(operationsApi, 'upstreamSnapshotStats').mockResolvedValue(stock)
  const save = spyOn(systemApi, 'updateLoggingConfig').mockResolvedValue(logged)
  const clear = spyOn(operationsApi, 'clearUpstreamSnapshots').mockResolvedValue(cleared)
  const ui = await mount()
  await settingsTick()
  const before = restore
  restore = () => {
    before?.(); inventory.mockRestore(); save.mockRestore(); clear.mockRestore()
    setToken('')
  }
  const section = () => ui.panel('general')
  const select = () => ui.findCard('ConfigSelect')!
  const keep = () => section().find(n => n.props.label === '成功快照保留条数')!
  const directory = () => section().find(n => n.props.label === '相对或绝对目录路径')!
  const button = (label: string) => section().find(n => n.props['data-card'] === 'Button.vue' && n.content.includes(label))!
  const submit = () => button('保存日志配置').fire('onClick')
  const remove = () => button('全部清理').fire('onClick')
  const edit = () => select().fire('onUpdate:modelValue', 'WARNING')
  const toasts = () => useToastStore().toasts.map(t => t.type)
  return { ...ui, inventory, save, clear, section, select, keep, directory, button, submit, remove, edit, toasts }
}

test('the numeric input keeps edit text and distinguishes unfinished input from a clear', async () => {
  siblings.set('ConfigInput.vue', (await import('../src/components/config/ConfigInput.vue')).default)
  const ui = await mountLogging()
  const keep = ui.root.querySelector('#settings-snapshot-keep')!
  for (const [value, badInput, invalid] of [['', true, true], ['', false, true], ['1e-999', false, true], ['009', false, false]] as const) {
    keep.fire('onInput', { target: { value, validity: { badInput } } })
    await nextTick()
    expect(keep.value).toBe(value)
    expect(ui.button('保存日志配置').props.disabled).toBe(invalid)
    expect(!!ui.button('使用默认值 10')).toBe(!value && !badInput)
  }
  await ui.submit()
  expect(ui.save.mock.calls).toEqual([[{ upstream_snapshot_keep: 9 }]])
})

test('model options distinguish an empty string from an explicit reset', async () => {
  const { default: Select } = await import('../src/components/config/ConfigSelect.vue')
  const changes: unknown[] = []
  const { root } = await mount(Select, {
    label: '模式', modelValue: '', options: [{ label: '空', value: '' }, { label: '默认', value: null }],
    'onUpdate:modelValue': (value: unknown) => changes.push(value),
  })
  const select = root.find(n => n.tag === 'select')!
  expect(select.props.id).toBeTruthy()
  expect(root.find(n => n.tag === 'label')!.props.for).toBe(select.props.id)
  expect(select.props.value).toBe('')
  for (const option of select.children.filter(n => n.tag === 'option')) {
    select.value = String(option.props.value)
    select.fire('onChange', { target: select })
    await nextTick()
    expect(select.value).toBe('')
  }
  expect(changes).toEqual(['', null])
})

test('quick tags disable duplicates and emit a new list without mutating the draft', async () => {
  const { default: Tags } = await import('../src/components/config/ConfigTagList.vue')
  const changes: unknown[] = []
  const { root } = await mount(Tags, {
    label: '工具', description: '默认工具', modelValue: Object.freeze(['a']),
    suggestions: ['a', 'b'].map(value => ({ label: value, value })),
    'onUpdate:modelValue': (value: unknown) => changes.push(value),
  })
  const action = (label: string) => root.find(n => n.tag === 'button' && n.content === label)!
  const input = root.find(n => n.tag === 'input')!
  expect(input.props.id).toBeTruthy()
  expect(root.find(n => n.tag === 'label')!.props.for).toBe(input.props.id)
  expect(action('').props['aria-label']).toBe('移除 a')
  expect(action('a').props.disabled).toBeTrue()
  action('b').fire('onClick')
  action('').fire('onClick')
  expect(changes).toEqual([['a', 'b'], []])
})

test('editing tags with IME commits only after ordinary Enter', async () => {
  const { default: Tags } = await import('../src/components/config/ConfigTagList.vue')
  const changes: unknown[] = []
  const { root } = await mount(Tags, {
    label: '条件', description: '', modelValue: ['original'],
    'onUpdate:modelValue': (value: unknown) => changes.push(value),
  })
  const input = root.find(n => n.tag === 'input')!
  const restoreGlobals = installGlobals({ Document: Object, ShadowRoot: Object })
  try {
    const enter = async (modifiers = {}) => {
      let prevented = false
      input.fire('onKeydown', { key: 'Enter', preventDefault() { prevented = true }, ...modifiers })
      await nextTick()
      return prevented
    }
    input.type('pre-')
    await nextTick()
    for (const event of [{ isComposing: true }, { keyCode: 229 }]) {
      expect(await enter(event)).toBeFalse()
      expect(input.value).toBe('pre-')
      expect(changes).toEqual([])
    }
    input.type('中文标签')
    await nextTick()
    expect(await enter()).toBeTrue()
    expect(changes).toEqual([['original', '中文标签']])
  } finally { restoreGlobals() }
})

test('erasing the directory does not prepend the template value to the next keystroke', async () => {
  const ui = await mountLogging()
  ui.read.mockResolvedValue(updated)
  await refreshCurrentPage()
  for (const part of ['dump', 'dum', 'du', 'd', null, 'x']) {
    ui.directory().fire('onUpdate:modelValue', part)
    await nextTick()
    expect(ui.directory().props['model-value']).toBe(part ?? '')
    expect(ui.button('保存日志配置').props.disabled).toBe(part === null)
  }
  await ui.submit()
  expect(ui.save.mock.calls).toEqual([[{ dump_dir: 'x' }]])
})

test('an unfinished directory blocks all fields through a late read and category switch', async () => {
  const ui = await mountLogging()
  ui.edit()
  const cfg = Promise.withResolvers<typeof updated>()
  ui.read.mockReturnValueOnce(cfg.promise)
  const loading = refreshCurrentPage()
  ui.directory().fire('onUpdate:modelValue', null)
  ui.tab('transport').fire('onClick'); await settingsTick()
  cfg.resolve({ ...updated, log_level: 'INFO', dump_dir: 'fixture-a' })
  await loading
  ui.tab('general').fire('onClick'); await settingsTick()
  for (const text of ['', ' ', '　', '\u0085']) {
    if (text) ui.directory().fire('onUpdate:modelValue', text)
    await nextTick()
    expect(ui.directory().props['model-value']).toBe(text)
    expect(ui.directory().props['aria-invalid']).toBeTrue()
    expect(ui.button('保存日志配置').props.disabled).toBeTrue()
    await ui.submit()
  }
  ui.button('填入 dumps').fire('onClick')
  await nextTick()
  expect(ui.directory().props['model-value']).toBe('dumps')
  expect(ui.button('保存日志配置').props.disabled).toBeFalse()
  expect(ui.save).not.toHaveBeenCalled()
  await ui.submit()
  expect(ui.save.mock.calls).toEqual([[{ level: 'WARNING', dump_dir: 'dumps' }]])
  expect(ui.clear).not.toHaveBeenCalled()
})

test('an unset directory is not a blank edit; undo preserves both it and other edits', async () => {
  const ui = await mountLogging()
  ui.read.mockResolvedValue({ ...updated, dump_dir: '' })
  await refreshCurrentPage()
  ui.keep().fire('onUpdate:modelValue', '009')
  await nextTick()
  expect(ui.directory().props['model-value']).toBe('')
  expect(ui.directory().props['aria-invalid']).toBeFalse()
  expect(ui.button('保存日志配置').props.disabled).toBeFalse()
  ui.directory().fire('onUpdate:modelValue', 'temporary')
  ui.directory().fire('onUpdate:modelValue', null)
  await refreshCurrentPage(); await nextTick()
  expect(ui.button('保存日志配置').props.disabled).toBeTrue()
  ui.button('撤销').fire('onClick')
  await nextTick()
  expect(ui.directory().props['aria-invalid']).toBeFalse()
  await ui.submit()
  expect(ui.save.mock.calls).toEqual([[{ upstream_snapshot_keep: 9 }]])
})

test.each([true, false])('a late logging reply (accepted: %p) cannot replace a newer empty directory', async accepted => {
  const ui = await mountLogging()
  const ack = Promise.withResolvers<typeof logged>()
  ui.save.mockReturnValueOnce(ack.promise)
  ui.directory().fire('onUpdate:modelValue', 'fixture-a')
  const saving = ui.submit()
  ui.directory().fire('onUpdate:modelValue', null)
  ui.read.mockResolvedValue({ ...updated, dump_dir: 'fixture-a' })
  if (accepted) ack.resolve({ ...logged, dump_dir: 'fixture-a' })
  else ack.reject(new ApiError(400, 'invalid'))
  await saving; await settingsTick()
  expect(ui.directory().props['model-value']).toBe('')
  expect(ui.button('保存日志配置').props.disabled).toBeTrue()
  await ui.submit()
  expect(ui.save.mock.calls).toEqual([[{ dump_dir: 'fixture-a' }]])
  ui.directory().fire('onUpdate:modelValue', 'fixture-b')
  await ui.submit()
  expect(ui.save.mock.calls.at(-1)).toEqual([{ dump_dir: 'fixture-b' }])
})

test('deleting the last digit does not insert 10; default and save require separate clicks', async () => {
  const ui = await mountLogging()
  ui.read.mockResolvedValue({ ...updated, upstream_snapshot_keep: 42 })
  await refreshCurrentPage()
  ui.keep().fire('onUpdate:modelValue', '4')
  ui.keep().fire('onUpdate:modelValue', null)
  await settingsTick()
  expect(ui.keep().props['model-value']).toBe('')
  expect(ui.button('保存日志配置').props.disabled).toBeTrue()
  await ui.submit()
  expect(ui.save).not.toHaveBeenCalled()
  ui.button('使用默认值 10').fire('onClick')
  await settingsTick()
  expect(ui.keep().props['model-value']).toBe('10')
  expect(ui.button('保存日志配置').props.disabled).toBeFalse()
  expect(ui.save).not.toHaveBeenCalled()
  await ui.submit()
  expect(ui.save.mock.calls).toEqual([[{ upstream_snapshot_keep: 10 }]])
  expect(ui.clear).not.toHaveBeenCalled()
})

test('invalid native numbers cannot offer the clear shortcut or send other dirty fields', async () => {
  const ui = await mountLogging()
  ui.edit()
  for (const text of ['', '1e10', '1e-999', '7.0000000000000001', '-1', '1001']) {
    ui.keep().fire('onUpdate:modelValue', text)
    await nextTick()
    expect(ui.keep().props['model-value']).toBe(text)
    expect(ui.keep().props['aria-invalid']).toBeTrue()
    expect(ui.button('使用默认值 10')).toBeUndefined()
    expect(ui.button('保存日志配置').props.disabled).toBeTrue()
    await ui.submit()
    expect(ui.save).not.toHaveBeenCalled()
  }
  ui.keep().fire('onUpdate:modelValue', '1.0e1')
  await nextTick()
  expect(ui.keep().props['model-value']).toBe('1.0e1')
  await ui.submit()
  expect(ui.save.mock.calls).toEqual([[{ level: 'WARNING' }]])
})

test('retention spelling survives category changes and a rejected save, not a newer clean value', async () => {
  const ui = await mountLogging()
  ui.save.mockRejectedValueOnce(new ApiError(400, 'invalid'))
  for (const text of ['2', '', '2e1', '2e12']) {
    ui.keep().fire('onUpdate:modelValue', text)
    await nextTick()
    expect(ui.keep().props['model-value']).toBe(text)
  }
  ui.keep().fire('onUpdate:modelValue', '0005')
  ui.tab('transport').fire('onClick'); await settingsTick()
  ui.tab('general').fire('onClick'); await settingsTick()
  expect(ui.keep().props['model-value']).toBe('0005')
  await ui.submit(); await settingsTick()
  expect(ui.keep().props['model-value']).toBe('0005')
  expect(ui.save.mock.calls).toEqual([[{ upstream_snapshot_keep: 5 }]])
  ui.read.mockResolvedValueOnce({ ...updated, upstream_snapshot_keep: 5 })
  await refreshCurrentPage()
  await ui.submit()
  expect(ui.save).toHaveBeenCalledTimes(1)
  ui.read.mockResolvedValueOnce({ ...updated, upstream_snapshot_keep: 67 })
  await refreshCurrentPage()
  expect(ui.keep().props['model-value']).toBe('67')
})

test('a late logging receipt and re-read cannot turn a newer empty edit into a default', async () => {
  const ui = await mountLogging()
  const ack = Promise.withResolvers<typeof logged>()
  ui.save.mockReturnValueOnce(ack.promise)
  ui.keep().fire('onUpdate:modelValue', '07')
  const saving = ui.submit()
  ui.keep().fire('onUpdate:modelValue', null)
  ui.read.mockResolvedValue({ ...updated, upstream_snapshot_keep: 7 })
  ack.resolve({ ...logged, upstream_snapshot_keep: 7 })
  await saving; await settingsTick()
  expect(ui.keep().props['model-value']).toBe('')
  await ui.submit()
  expect(ui.save.mock.calls).toEqual([[{ upstream_snapshot_keep: 7 }]])
  ui.keep().fire('onUpdate:modelValue', '0')
  await ui.submit()
  expect(ui.save.mock.calls.at(-1)).toEqual([{ upstream_snapshot_keep: 0 }])
})

// Hold the reads across a real settings remount. The toolbar can be used
// before the form appears, or after the form but before the count.
test.each([true, false])('the settings toolbar waits for an initial inventory failure (config pending: %p)', async slow => {
  const ui = await mountLogging()
  const cfg = Promise.withResolvers<typeof updated>()
  const count = Promise.withResolvers<typeof stock>()
  ui.read.mockReturnValueOnce(cfg.promise).mockResolvedValue(updated)
  ui.inventory.mockReturnValueOnce(count.promise)
  await ui.remount()
  if (!slow) { cfg.resolve(updated); await settingsTick() }
  let result: unknown
  const refresh = refreshCurrentPage().then(ok => { result = ok })
  if (slow) cfg.resolve(updated)
  await settingsTick()
  const early = result
  count.reject(new Error('offline'))
  await refresh; await settingsTick()
  expect(early).toBeUndefined()
  expect(result).toBe(false)
  expect(ui.inventory).toHaveBeenCalledTimes(2)
  expect(ui.section().content).toContain('库存读取失败')
  expect(ui.button('全部清理').props.disabled).toBe(true)
})

test('inventory starts alongside config but cannot expose an editable placeholder or clear action', async () => {
  const ui = await mountLogging()
  const cfg = Promise.withResolvers<typeof updated>()
  ui.read.mockReturnValueOnce(cfg.promise)
  await ui.remount()
  expect(ui.inventory).toHaveBeenCalledTimes(2)
  expect(ui.section().content).toContain('正在读取系统配置')
  expect(ui.button('全部清理')).toBeUndefined()
  expect(ui.button('保存日志配置')).toBeUndefined()
  cfg.resolve({ ...updated, upstream_snapshot_keep: 43 })
  await settingsTick()
  expect(ui.keep().props['model-value']).toBe('43')
  expect(ui.select().props['model-value']).toBe('WARNING')
  expect(ui.section().content).toContain('成功 8 条')
  await ui.submit()
  expect(ui.save).not.toHaveBeenCalled()
  expect(ui.inventory).toHaveBeenCalledTimes(2)
})

test('refresh cannot enable clear with an unseen count while waiting for a replacement', async () => {
  const ui = await mountLogging()
  const cfg = Promise.withResolvers<typeof updated>()
  const fresh = Promise.withResolvers<typeof stock>()
  ui.read.mockReturnValueOnce(cfg.promise)
  await ui.remount()
  ui.inventory.mockReturnValueOnce(fresh.promise)
  const refresh = refreshCurrentPage()
  cfg.resolve(updated); await settingsTick()
  const disabled = ui.button('全部清理').props.disabled
  fresh.resolve(empty)
  await refresh; await settingsTick()
  expect(disabled).toBe(true)
  expect(ui.section().content).toContain('成功 0 条')
  expect(ui.button('全部清理').props.disabled).toBe(true)
})

test('a count never shown before a category switch is not reused on return', async () => {
  const ui = await mountLogging()
  const cfg = Promise.withResolvers<typeof updated>()
  ui.read.mockReturnValueOnce(cfg.promise)
  await ui.remount()
  const prefetched = ui.inventory.mock.calls.length
  ui.tab('transport').fire('onClick'); await settingsTick()
  ui.inventory.mockResolvedValue(empty)
  cfg.resolve(updated); await settingsTick()
  expect(ui.inventory).toHaveBeenCalledTimes(prefetched)
  ui.tab('general').fire('onClick'); await settingsTick()
  expect(ui.inventory).toHaveBeenCalledTimes(prefetched + 1)
  expect(ui.section().content).toContain('成功 0 条')
  expect(ui.button('全部清理').props.disabled).toBe(true)
})

test('a failed initial config retires its inventory; a toolbar retry owns both replacements', async () => {
  const ui = await mountLogging()
  const old = Promise.withResolvers<typeof stock>()
  ui.inventory.mockReturnValueOnce(old.promise).mockResolvedValue(empty)
  ui.read.mockRejectedValueOnce(new Error('offline')).mockResolvedValue(updated)
  await ui.remount()
  expect(ui.section().content).toContain('暂时无法读取配置')
  expect(ui.button('全部清理')).toBeUndefined()
  const aborted = ui.inventory.mock.calls[1]?.[0]?.aborted
  const retry = refreshCurrentPage()
  old.resolve(stock)
  expect(await retry).toBeTrue()
  await settingsTick()
  expect(aborted).toBeTrue()
  expect([ui.read.mock.calls.length, ui.inventory.mock.calls.length]).toEqual([3, 3])
  expect(ui.section().content).toContain('成功 0 条')
  expect(ui.button('全部清理').props.disabled).toBe(true)
})

test('leaving general while both reads are pending cancels only inventory; returning samples it again', async () => {
  const ui = await mountLogging()
  const cfg = Promise.withResolvers<typeof updated>()
  const old = Promise.withResolvers<typeof stock>()
  ui.read.mockReturnValueOnce(cfg.promise)
  ui.inventory.mockReturnValueOnce(old.promise).mockResolvedValue(empty)
  await ui.remount()
  const previous = refreshCurrentPage()
  ui.tab('transport').fire('onClick'); await settingsTick()
  expect(ui.read.mock.calls[1]![0]?.aborted).toBeFalse()
  expect(ui.inventory.mock.calls[1]?.[0]?.aborted).toBeTrue()
  ui.tab('general').fire('onClick'); await settingsTick()
  cfg.resolve(updated); old.resolve(stock)
  expect(await previous).toBe(refreshSuperseded)
  await settingsTick()
  expect([ui.read.mock.calls.length, ui.inventory.mock.calls.length]).toEqual([2, 3])
  expect(ui.section().content).toContain('成功 0 条')
})

test('a log save follows the active settings page without replacing a new draft or repeating the PUT', async () => {
  const ui = await mountLogging()
  const ack = Promise.withResolvers<typeof logged>()
  ui.save.mockReturnValueOnce(ack.promise)
  ui.edit()
  const saving = ui.submit()
  await ui.remount()
  ui.keep().fire('onUpdate:modelValue', '42')
  const busy = ui.button('保存日志配置').props.loading
  await ui.submit()
  ui.read.mockResolvedValue(updated)
  ack.resolve(logged); await saving; await settingsTick()
  expect(ui.save.mock.calls).toEqual([[{ level: 'WARNING' }]])
  expect([busy, ui.toasts(), ui.read.mock.calls.length, ui.inventory.mock.calls.length]).toEqual([true, [], 3, 3])
  expect(ui.section().content).not.toContain('不受条数限制')
  expect([ui.select().props['model-value'], ui.keep().props['model-value']]).toEqual(['WARNING', '42'])
  await ui.submit()
  expect(ui.save.mock.calls.at(-1)).toEqual([{ upstream_snapshot_keep: 42 }])
})

test('an inventory failure is not perpetual loading; topbar retries only a visible card', async () => {
  const ui = await mountLogging()
  ui.inventory.mockRejectedValueOnce(new Error('offline')).mockResolvedValue(empty)
  expect(await refreshCurrentPage()).toBe(false)
  expect(ui.section().content).toContain('库存读取失败')
  expect(ui.button('全部清理').props.disabled).toBe(true)
  ui.tab('transport').fire('onClick'); await nextTick()
  expect(await refreshCurrentPage()).toBe(true)
  expect(ui.inventory).toHaveBeenCalledTimes(2)
  ui.tab('general').fire('onClick'); await settingsTick()
  expect(ui.section().content).toContain('成功 0 条')
  expect(ui.section().content).not.toContain('库存读取失败')
  expect(await refreshCurrentPage()).toBe(true)
  expect(ui.inventory).toHaveBeenCalledTimes(4)
})

test.each([true, false])('clearing supersedes a slow inventory read (late success: %p) and serializes mutations', async ok => {
  const ui = await mountLogging()
  const old = Promise.withResolvers<typeof stock>()
  const ack = Promise.withResolvers<typeof cleared>()
  ui.inventory.mockReturnValueOnce(old.promise).mockResolvedValue(empty)
  ui.clear.mockReturnValueOnce(ack.promise)
  const refresh = refreshCurrentPage()
  const removing = ui.remove()
  ui.edit()
  await ui.submit()
  await ui.button('仅清成功').fire('onClick')
  ack.resolve(cleared); await removing; await settingsTick()
  if (ok) old.resolve(stock)
  else old.reject(new Error('late'))
  await refresh; await nextTick()
  expect(ui.clear.mock.calls).toEqual([['all']])
  expect(ui.save).not.toHaveBeenCalled()
  expect(ui.inventory).toHaveBeenCalledTimes(3)
  expect(ui.inventory.mock.calls[1]![0]?.aborted).toBe(true)
  expect(ui.section().content).toContain('成功 0 条')
  expect(ui.button('全部清理').props.disabled).toBe(true)
  expect(ui.select().props['model-value']).toBe('WARNING')
})

test('the current card rechecks a clear after navigation, never behind a hidden tab', async () => {
  const ui = await mountLogging()
  const ack = Promise.withResolvers<typeof cleared>()
  ui.clear.mockReturnValueOnce(ack.promise)
  const clearing = ui.remove()
  await ui.remount()
  const locked = ui.button('仅清成功').props.disabled
  ui.tab('models').fire('onClick'); await nextTick()
  ui.inventory.mockResolvedValue(empty)
  ack.resolve(cleared); await clearing; await nextTick()
  expect([locked, ui.toasts(), ui.inventory.mock.calls.length]).toEqual([true, [], 2])
  ui.tab('general').fire('onClick'); await settingsTick()
  expect(ui.inventory).toHaveBeenCalledTimes(3)
  expect(ui.section().content).toContain('成功 0 条')
  expect(ui.read).toHaveBeenCalledTimes(2)
})

test.each([true, false])('an old log receipt (success: %p) cannot refresh or unlock another session', async ok => {
  const ui = await mountLogging()
  const ack = Promise.withResolvers<typeof logged>()
  const next = Promise.withResolvers<typeof cleared>()
  ui.save.mockReturnValueOnce(ack.promise)
  ui.clear.mockReturnValueOnce(next.promise)
  ui.edit()
  const saving = ui.submit()
  setToken('new-session-fixture'); await ui.remount()
  const clearing = ui.remove()
  if (ok) ack.resolve(logged)
  else ack.reject(new Error('old failed'))
  await saving; await nextTick()
  const locked = ui.button('仅清成功').props.disabled
  const prior = [ui.toasts(), ui.inventory.mock.calls.length, ui.read.mock.calls.length]
  next.resolve(cleared); await clearing; await settingsTick()
  expect([locked, prior]).toEqual([true, [[], 2, 2]])
  expect(ui.toasts()).toEqual(['success'])
})

test.each(['lost', 'empty', 'invalid', 'rejected'])('logging: %s receipt never confirms or repeats a write', async kind => {
  const ui = await mountLogging()
  if (kind === 'empty') ui.save.mockResolvedValueOnce({} as never)
  else if (kind === 'invalid') ui.save.mockResolvedValueOnce({ ...logged, log_level: 22 } as never)
  else ui.save.mockRejectedValueOnce(kind === 'lost' ? new Error('offline') : new ApiError(400, 'invalid'))
  ui.edit()
  await ui.submit(); await settingsTick()
  const expected = kind === 'rejected' ? 1 : 2
  expect(ui.save).toHaveBeenCalledTimes(1)
  expect(ui.select().props['model-value']).toBe('WARNING')
  expect(ui.toasts()).toEqual([kind === 'rejected' ? 'error' : 'warning'])
  expect(ui.read).toHaveBeenCalledTimes(expected)
  expect(ui.inventory).toHaveBeenCalledTimes(expected)
})

test('an unexpected clear scope prompts a fresh inventory, not a success or another deletion', async () => {
  const ui = await mountLogging()
  ui.clear.mockResolvedValueOnce({ ...cleared, scope: 'success' })
  ui.inventory.mockResolvedValue({ ...stock, success: 0 })
  await ui.remove(); await settingsTick()
  expect(ui.clear.mock.calls).toEqual([['all']])
  expect(ui.toasts()).toEqual(['warning'])
  expect(ui.inventory).toHaveBeenCalledTimes(2)
  expect(ui.read).toHaveBeenCalledTimes(1)
  expect(ui.button('仅清成功').props.disabled).toBe(true)
  expect(ui.button('全部清理').props.disabled).toBe(false)
})

test('a successful log PUT aborts earlier config and inventory reads and preserves a later edit', async () => {
  const ui = await mountLogging()
  const old = Promise.withResolvers<typeof updated>()
  const late = Promise.withResolvers<typeof stock>()
  const ack = Promise.withResolvers<typeof logged>()
  ui.read.mockReturnValueOnce(old.promise).mockResolvedValue(updated)
  ui.inventory.mockReturnValueOnce(late.promise).mockResolvedValue(empty)
  ui.save.mockReturnValueOnce(ack.promise)
  const refresh = refreshCurrentPage()
  ui.edit()
  const saving = ui.submit()
  ui.keep().fire('onUpdate:modelValue', '27')
  ack.resolve(logged); await saving; await settingsTick()
  old.resolve({ ...updated, log_level: 'ERROR' }); late.resolve(stock)
  await refresh; await nextTick()
  expect(ui.read.mock.calls[1]![0]?.aborted).toBe(true)
  expect(ui.inventory.mock.calls[1]![0]?.aborted).toBe(true)
  expect(ui.section().content).toContain('成功 0 条')
  expect([ui.select().props['model-value'], ui.keep().props['model-value']]).toEqual(['WARNING', '27'])
  expect(ui.toasts()).toEqual(['success'])
})

test('invalid inventory counts do not enable a destructive action; unchanged tab switches reuse a good read', async () => {
  const ui = await mountLogging()
  ui.tab('transport').fire('onClick'); await nextTick()
  ui.tab('general').fire('onClick'); await nextTick()
  expect(ui.inventory).toHaveBeenCalledTimes(1)
  ui.inventory.mockResolvedValueOnce({ ...stock, success: -1 })
  expect(await refreshCurrentPage()).toBe(false)
  expect(ui.section().content).toContain('库存读取失败')
  await ui.remove()
  expect(ui.clear).not.toHaveBeenCalled()
  expect(await refreshCurrentPage()).toBe(true)
  expect(ui.section().content).toContain('成功 8 条')
})

const heartbeat = (interval: number, revision: string) => ({
  url: '', interval, allow_private: false, running: false, yaml_revision: revision.repeat(64),
})

async function pendingTransport(card: 'reconnect' | 'keepalive') {
  const nav = settingsHistory()
  const ui = await mountEditor(yamlSnapshot('a').yaml_content, nav)
  siblings.set('KeepaliveCard.vue', (await import('../src/components/settings/KeepaliveCard.vue')).default)
  const keep = spyOn(systemApi, 'getKeepaliveConfig').mockResolvedValue(heartbeat(60, 'a'))
  const ack = Promise.withResolvers<void>()
  const gracePut = spyOn(systemApi, 'updateReconnectConfig').mockImplementation(async () => {
    await ack.promise
    return grace(87, 'd')
  })
  const keepPut = spyOn(systemApi, 'updateKeepaliveConfig').mockImplementation(async () => {
    await ack.promise
    return heartbeat(98, 'b')
  })
  const before = restore
  restore = () => { before?.(); keep.mockRestore(); gracePut.mockRestore(); keepPut.mockRestore() }
  const reconnect = card === 'reconnect'
  const put = reconnect ? gracePut : keepPut
  const reads = reconnect ? ui.reconnect : keep
  const initial = reconnect ? '30' : '60', latest = reconnect ? '87' : '98'
  const panel = () => ui.panel('transport')
  const field = () => panel().querySelector(reconnect ? '#disconnect-grace' : '#settings-keepalive-interval')!
  const button = (text: string) => panel().find(n => n.props['data-card'] === 'Button.vue' && n.content.includes(text))
  const save = () => button(reconnect ? '保存宽限期' : '保存并生效')!
  const edit = async (text: string) => { field().type(text); await nextTick() }
  const submit = () => save().fire('onClick')
  const toasts = () => useToastStore().toasts.map(t => t.type)
  await ui.show('transport')
  await edit(latest)
  const task = submit()
  expect(put).toHaveBeenCalledTimes(1)
  await nav.go(2, '/accounts', true)
  async function finish(error?: Error) {
    if (error) ack.reject(error)
    else ack.resolve()
    await task
    await settingsTick()
  }
  function update() {
    ui.read.mockResolvedValue(yamlSnapshot('b'))
    keep.mockResolvedValue(heartbeat(reconnect ? 60 : 98, 'b'))
    if (reconnect) ui.reconnect.mockResolvedValue(grace(87, 'd'))
  }
  return { ...ui, initial, latest, keep, reads, put, panel, field, button, save, edit, submit, update,
    toasts, finish, back: () => nav.go(1) }
}

for (const card of ['reconnect', 'keepalive'] as const) {
  test.each(['ok', 'lost', 'timeout', 'conflict', 'rejected'])(card + ' checks detached writes after a possible commit or conflict (%s)', async mode => {
    const u = await pendingTransport(card)
    await u.back()
    expect(String(u.field().value)).toBe(u.initial)
    expect(u.field().props.disabled).toBeFalse()
    expect(u.panel().content).toContain('上次保存尚未结束')
    await u.edit('49')
    expect(u.save().props.disabled).toBeTrue()
    await u.submit()
    const before = u.read.mock.calls.length
    const rejected = mode === 'rejected'
    if (!rejected) u.update()
    await u.finish(mode === 'ok' ? undefined : new ApiError(rejected ? 400 : mode === 'lost' ? 503 : mode === 'conflict' ? 409 : 0, 'failed'))
    expect([u.read.mock.calls.length, u.reads.mock.calls.length]).toEqual([before + (rejected ? 0 : 1), rejected ? 2 : 3])
    expect([String(u.field().value), u.save().props.disabled, u.toasts()]).toEqual(['49', !rejected, []])
    if (!rejected) {
      expect(u.panel().content).toContain(card === 'reconnect' ? '配置值：87 秒' : '98s')
      await u.submit()
      expect((await u.openYaml()).value).toBe(yamlSnapshot('b').yaml_content)
    }
    expect(u.put).toHaveBeenCalledTimes(1)
  })

  test(card + ' refresh joins the pending verification instead of reading the same field twice', async () => {
    const u = await pendingTransport(card)
    await u.back()
    const slow = Promise.withResolvers<void>()
    u.update()
    if (card === 'reconnect') u.reconnect.mockImplementationOnce(async () => { await slow.promise; return grace(87, 'd') })
    else u.keep.mockImplementationOnce(async () => { await slow.promise; return heartbeat(98, 'b') })
    await u.finish()
    expect(u.save().props.disabled).toBeTrue()
    const refresh = refreshCurrentPage()
    slow.resolve()
    expect(await refresh).toBeTrue()
    expect(String(u.field().value)).toBe(u.latest)
    expect(u.reads).toHaveBeenCalledTimes(3)
    expect(u.put).toHaveBeenCalledTimes(1)
  })

  test(card + ' a late opening read cannot roll back the committed value or error over it', async () => {
    const u = await pendingTransport(card)
    const slow = Promise.withResolvers<never>()
    u.reads.mockReturnValueOnce(slow.promise)
    await u.back()
    const signal = u.reads.mock.calls[1]![0]
    u.update()
    await u.finish()
    expect(signal?.aborted).toBeTrue()
    slow.reject(new Error('old error')); await settingsTick()
    expect(String(u.field().value)).toBe(u.latest)
    expect(u.panel().content).not.toContain('old error')
    expect(u.reads).toHaveBeenCalledTimes(3)
    expect(u.put).toHaveBeenCalledTimes(1)
  })

  test(card + ' no background field reads or duplicate loads for a deferred verification', async () => {
    const u = await pendingTransport(card)
    await u.back()
    await u.show('models')
    u.update(); await u.finish()
    expect(u.reads).toHaveBeenCalledTimes(2)
    await u.show('transport')
    expect(String(u.field().value)).toBe(u.latest)
    await u.show('models'); await u.show('transport')
    expect(u.reads).toHaveBeenCalledTimes(3)
  })

  test(card + ' an explicit return to the baseline survives a failed verification and a later refresh', async () => {
    const u = await pendingTransport(card)
    await u.back()
    await u.edit('42'); await u.edit(u.initial)
    u.update()
    u.reads.mockRejectedValueOnce(new Error('cannot verify'))
    await u.finish()
    expect(u.panel().content).toContain('cannot verify')
    expect(u.save().props.disabled).toBeTrue()
    expect(await refreshCurrentPage()).toBeTrue()
    expect([String(u.field().value), u.save().props.disabled]).toEqual([u.initial, true])
    await u.submit()
    expect(u.put).toHaveBeenCalledTimes(1)
    if (card === 'reconnect') {
      await u.button('读取最新宽限期并保留草稿')!.fire('onClick')
      await u.submit()
      expect(u.put.mock.calls[1]).toEqual([30, 'd'.repeat(64)])
    } else {
      expect(u.panel().content).toContain('同一字段')
      expect(u.button('保留草稿并读取最新值')).toBeUndefined()
      await u.button('载入最新表单值并替换草稿')!.fire('onClick')
      expect(String(u.field().value)).toBe('98')
    }
  })

  test(card + ' a previous login cannot unlock a second save or refresh its page', async () => {
    const u = await pendingTransport(card)
    setToken('new-transport-session')
    await u.back()
    await u.show('transport')
    const fresh = Promise.withResolvers<never>()
    u.put.mockReturnValueOnce(fresh.promise)
    await u.edit('51')
    expect(u.save().props.disabled).toBeFalse()
    const task = u.submit()
    const before = u.read.mock.calls.length
    await u.finish()
    expect([u.save().props.disabled, u.read.mock.calls.length, u.reads.mock.calls.length, u.toasts()]).toEqual([true, before, 2, []])
    await u.submit()
    expect(u.put).toHaveBeenCalledTimes(2)
    fresh.reject(new ApiError(400, 'new error')); await task
    expect(u.panel().content).toContain('new error')
  })

  test(card + ' completion off-page performs no reads and returns to a single cold read', async () => {
    const u = await pendingTransport(card)
    const before = u.read.mock.calls.length
    u.update(); await u.finish()
    expect([u.read.mock.calls.length, u.reads.mock.calls.length, u.toasts()]).toEqual([before, 1, []])
    await u.back()
    expect([String(u.field().value), u.read.mock.calls.length, u.reads.mock.calls.length]).toEqual([u.latest, before + 1, 2])
  })
}

test('keepalive: a rounded fraction remains invalid across categories, independent of a rejected save', async () => {
  const u = await pendingTransport('keepalive')
  await u.back()
  await u.finish(new ApiError(400, 'detached'))
  await u.edit('80')
  u.put.mockRejectedValueOnce(new ApiError(400, 'rejected'))
  await u.submit()
  expect(u.panel().content).toContain('rejected')
  await u.edit('60.000000000000001')
  await u.show('general')
  await u.show('transport')
  expect(u.field().value).toBe('60.000000000000001')
  expect(u.field().props['aria-invalid']).toBeTrue()
  expect(u.panel().content).toContain('请输入 5 至 86400 的整数')
  expect(u.save().props.disabled).toBeTrue()
  await u.submit()
  expect(u.put).toHaveBeenCalledTimes(2)
  expect(u.button('保留草稿并读取最新值')).toBeUndefined()
  await u.edit('005')
  expect(u.field().props['aria-invalid']).toBeFalse()
  expect(u.save().props.disabled).toBeFalse()
  u.put.mockResolvedValueOnce(heartbeat(5, 'b'))
  await u.submit()
  expect(u.put.mock.calls[2]).toEqual([{ url: '', interval: 5, allow_private: false, base_revision: 'a'.repeat(64) }])
})
