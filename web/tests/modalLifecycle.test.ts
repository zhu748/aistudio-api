import { afterEach, expect, test, spyOn } from 'bun:test'
import { plugin } from 'bun'
import { createPinia, disposePinia } from 'pinia'
import { useToastStore } from '../src/stores/toast.ts'
import { createRenderer, effectScope, h, markRaw, nextTick, reactive, toRaw } from 'vue'
import { compileScript, parse } from 'vue/compiler-sfc'
import { createMemoryHistory, createRouter } from 'vue-router'
import { useAccountsStore } from '../src/stores/accounts.ts'
import { useConfirm } from '../src/composables/useConfirm.ts'

plugin({ name: 'modal-fixture', setup(build) {
  build.onResolve({ filter: /\.vue$/ }, ({ importer, path }) => {
    if (importer === 'modal-fixture:Layout') return { path, namespace: 'layout-child' }
  })
  build.onLoad({ filter: /.*/, namespace: 'layout-child' }, () => ({ contents: 'export default {}', loader: 'js' }))
  build.onLoad({ filter: /.*/, namespace: 'modal-fixture' }, async ({ path }) => {
    const filename = path === 'Layout' ? `${import.meta.dir}/../src/components/layout/AppLayout.vue`
      : `${import.meta.dir}/../src/components/ui/${path === 'Toasts' ? 'ToastContainer' : 'Modal'}.vue`
    const { descriptor } = parse(await Bun.file(filename).text(), { filename })
    return { contents: compileScript(descriptor, { id: 'modal-fixture', inlineTemplate: path === 'Render' || path === 'Toasts' }).content, loader: 'ts' }
  })
} })
const { default: Layout } = await import('modal-fixture:Layout')
const { default: Modal } = await import('modal-fixture:Modal')
const { default: RenderedModal } = await import('modal-fixture:Render')
const { default: ToastContainer } = await import('modal-fixture:Toasts')
const renderer = createRenderer<object, object>({
  createElement: () => ({}), createText: () => ({}), createComment: () => ({}),
  insert() {}, remove() {}, patchProp() {}, setText() {}, setElementText() {},
  parentNode: () => null, nextSibling: () => null,
})
const globals = ['window', 'document', 'HTMLElement', 'requestAnimationFrame'].map(
  name => [name, Object.getOwnPropertyDescriptor(globalThis, name)] as const,
)
let cleanup: (() => void) | undefined
afterEach(() => {
  cleanup?.()
  cleanup = undefined
  for (const [key, descriptor] of globals) {
    if (descriptor) Object.defineProperty(globalThis, key, descriptor)
    else Reflect.deleteProperty(globalThis, key)
  }
})

function mountModals() {
  const window = new EventTarget()
  class MockElement {
    isConnected = true
    disabled = false
    tabIndex = 0
    matches(selector: string) { return selector === ':disabled' && this.disabled }
    closest(_selector: string): MockElement | null { return null }
    focus() { document.activeElement = this }
    getClientRects() { return [{}] }
  }
  const document = { body: Object.assign(new MockElement(), { style: { overflow: 'clip' } }), activeElement: null as MockElement | null }
  Object.defineProperty(globalThis, 'window', { configurable: true, value: window })
  Object.defineProperty(globalThis, 'document', { configurable: true, value: document })
  Object.defineProperty(globalThis, 'HTMLElement', { configurable: true, value: MockElement })
  const mount = () => {
    const props = reactive({ modelValue: false, focusOwner: undefined as number | undefined })
    const first = new MockElement(), last = new MockElement()
    const panel = markRaw(Object.assign(new MockElement(), {
      querySelectorAll: (selector: string) => [first, last].filter(el => !selector.includes(':not([disabled])') || !el.disabled),
      contains(el: MockElement | null) { return el === this || el === first || el === last },
    }))
    const app = renderer.createApp({ setup() {
      const vm = Modal.setup(props, { expose() {}, emit(name: string, value: boolean) {
        if (name === 'update:modelValue') props.modelValue = value
      } })
      vm.panel.value = panel
      return () => null
    } })
    // Unique IDs are guaranteed within an app; use distinct prefixes in the test's two apps.
    app.config.idPrefix = String(index++)
    app.mount({})
    return { props, panel, first, last, unmount: () => app.unmount() }
  }
  let index = 0
  const outer = mount(), inner = mount()
  cleanup = () => { inner.unmount(); outer.unmount() }
  const key = (key: string, shiftKey = false, ime = {}) => {
    const event = Object.assign(new Event('keydown', { cancelable: true }), { key, shiftKey, ...ime })
    window.dispatchEvent(event)
    return event
  }
  return { outer, inner, key, document, opener: new MockElement() }
}

test('only the top nested modal handles Escape and Tab; final close restores original overflow and focus', async () => {
  const { outer, inner, opener, document, key } = mountModals()
  expect(document.body.style.overflow).toBe('clip') // Mounting closed dialogs is a no-op.
  opener.focus()
  outer.props.modelValue = true
  await nextTick(); await nextTick()
  expect(document.activeElement).toBe(outer.panel)
  inner.props.modelValue = true
  await nextTick(); await nextTick()
  expect(document.activeElement).toBe(inner.panel)
  expect(document.body.style.overflow).toBe('hidden')

  inner.last.focus()
  expect(key('Tab').defaultPrevented).toBe(true)
  expect(document.activeElement).toBe(inner.first)
  key('Escape')
  await nextTick()
  expect(outer.props.modelValue).toBe(true)
  expect(inner.props.modelValue).toBe(false)
  expect(document.activeElement).toBe(outer.panel)
  expect(document.body.style.overflow).toBe('hidden')

  key('Escape')
  await nextTick()
  expect(outer.props.modelValue).toBe(false)
  expect(document.activeElement).toBe(opener)
  expect(document.body.style.overflow).toBe('clip')
})

test('leaving an opener behind releases the scroll lock without refocusing its still-mounted row', async () => {
  const { outer, opener, document } = mountModals()
  opener.focus()
  outer.props.focusOwner = 1
  outer.props.modelValue = true
  await nextTick(); await nextTick()
  outer.props.focusOwner = 3
  outer.props.modelValue = false
  await nextTick()
  expect(document.body.style.overflow).toBe('clip')
  expect(document.activeElement).not.toBe(opener)
})

test('Tab stays in the top dialog when an async action disables the focused control or drops focus', async () => {
  const { outer, inner, document, key } = mountModals()
  outer.props.modelValue = true
  await nextTick()
  inner.props.modelValue = true
  await nextTick()
  await nextTick()

  // A focused submit button may still be active briefly after becoming disabled.
  inner.last.focus()
  inner.last.disabled = true
  expect(key('Tab').defaultPrevented).toBe(true)
  expect(document.activeElement).toBe(inner.first)

  // Once the browser resets focus, either direction returns to this dialog.
  document.activeElement = null
  expect(key('Tab', true).defaultPrevented).toBe(true)
  expect(document.activeElement).toBe(inner.first)

  inner.last.disabled = false
  outer.last.focus()
  expect(key('Tab', true).defaultPrevented).toBe(true)
  expect(document.activeElement).toBe(inner.last)
})

test('a final native disclosure summary participates in both directions of the Tab loop', async () => {
  const { outer, document, key } = mountModals()
  const { panel, first, last } = outer
  panel.querySelectorAll = selector => selector.includes('summary') ? [first, last] : [first]
  outer.props.modelValue = true
  await nextTick(); await nextTick()
  first.focus()
  expect(key('Tab').defaultPrevented).toBe(false)
  expect(key('Tab', true).defaultPrevented).toBe(true)
  expect(document.activeElement).toBe(last)
  expect(key('Tab').defaultPrevented).toBe(true)
  expect(document.activeElement).toBe(first)
})

test('Tab skips folded descendants without measuring them and respects the reopened last action', async () => {
  const { outer, document, key, opener: summary } = mountModals()
  const { panel, first, last } = outer
  panel.querySelectorAll = () => [first, summary, last]
  let open = false
  last.closest = selector => !open && selector.includes('details:not([open])') ? last : null
  const measure = spyOn(last, 'getClientRects')
  outer.props.modelValue = true
  await nextTick(); await nextTick()
  first.focus()
  key('Tab', true)
  expect(document.activeElement).toBe(summary)
  expect(measure).not.toHaveBeenCalled()
  open = true
  first.focus()
  key('Tab', true)
  expect(document.activeElement).toBe(last)
})

test('closing a lower modal leaves the top dialog focused and body locked', async () => {
  const { outer, inner, document, opener } = mountModals()
  opener.focus()
  outer.props.modelValue = true
  await nextTick(); await nextTick()
  inner.props.modelValue = true
  await nextTick(); await nextTick()
  const refocus = spyOn(opener, 'focus')
  outer.props.modelValue = false
  await nextTick()
  expect(refocus).not.toHaveBeenCalled()
  expect(document.activeElement).toBe(inner.panel)
  expect(document.body.style.overflow).toBe('hidden')
})

test('replacement, cancel and confirm settle exactly the requested confirmation', async () => {
  const dialog = useConfirm()
  const first = dialog.confirm('first')
  expect(dialog.options.value).toMatchObject({
    title: '操作确认', message: 'first', confirmText: '确认执行', variant: 'danger',
  })
  const next = { title: 'next', message: 'second', confirmText: 'Proceed', variant: 'warning' as const }
  const second = dialog.confirm(next)
  next.message = 'changed after opening'
  expect(await first).toBe(false)
  expect(dialog.options.value).toMatchObject({ ...next, message: 'second' })
  dialog.handleCancel()
  expect(await second).toBe(false)
  const third = dialog.confirm({ title: '', message: 'third', confirmText: '' })
  expect(dialog.options.value).toMatchObject({
    title: '操作确认', message: 'third', confirmText: '确认执行', variant: 'danger',
  })
  dialog.handleConfirm()
  expect(await third).toBe(true)
  expect(dialog.isOpen.value).toBe(false)
})

test('only the originating view can lose its pending confirmation on disposal', async () => {
  const first = effectScope(), second = effectScope()
  const old = first.run(useConfirm)!, current = second.run(useConfirm)!
  const dialog = useConfirm()
  const replaced = old.confirm('first')
  const accepted = current.confirm('second')
  first.stop()
  expect(await replaced).toBe(false)
  expect(await old.confirm('late response')).toBe(false)
  expect(dialog.options.value.message).toBe('second')
  dialog.handleConfirm()
  expect(await accepted).toBe(true)

  const pending = current.confirm('delete')
  second.stop()
  expect(dialog.isOpen.value).toBe(false)
  dialog.handleConfirm()
  expect(await pending).toBe(false)
})

function renderLayers() {
  class Host {
    props: Record<string, unknown> = {}
    parent: Host | null = null
    children: Host[] = []
    classList = { add() {}, remove() {} }
    style = { overflow: '' }
    text = ''
    focus() { doc.activeElement = this }
    get ownerDocument() { return doc }
    get isConnected(): boolean { return this === doc.body || !!this.parent?.isConnected }
    contains(element: Host | null): boolean { return element === this || this.children.some(c => c.contains(element)) }
    closest(): Host | null { return this.props.role === 'dialog' ? this : this.parent?.closest() ?? null }
    all(): Host[] { return [this, ...this.children.flatMap(child => child.all())] }
  }
  const doc = { body: new Host(), activeElement: null as Host | null }
  Object.defineProperty(globalThis, 'window', { configurable: true, value: new EventTarget() })
  Object.defineProperty(globalThis, 'document', { configurable: true, value: doc })
  Object.defineProperty(globalThis, 'HTMLElement', { configurable: true, value: Host })
  Object.defineProperty(globalThis, 'requestAnimationFrame', { configurable: true, value: () => 1 })
  const remove = (node: Host) => {
    if (!node.parent) return
    const siblings = node.parent.children
    const index = siblings.indexOf(node)
    if (index >= 0) siblings.splice(index, 1)
    node.parent = null
  }
  const rendered = createRenderer<Host, Host>({
    createElement: () => markRaw(new Host()), createText: () => new Host(), createComment: () => new Host(),
    querySelector: () => doc.body,
    insert(child, parent, anchor = null) {
      remove(child)
      const index = anchor ? parent.children.indexOf(anchor) : -1
      parent.children.splice(index < 0 ? parent.children.length : index, 0, child)
      child.parent = parent
    },
    remove,
    patchProp(el, key, _, value) { el.props[key] = value },
    parentNode: node => node.parent,
    nextSibling: node => node.parent?.children[node.parent.children.indexOf(node) + 1] ?? null,
    setText() {}, setElementText(el, text) { el.text = text },
  })
  const open = reactive({ confirmation: false, session: false, owner: 1 })
  const app = rendered.createApp({
    // ConfirmDialog mounts before AppLayout's TokenSettingsModal, but is opened second.
    render: () => [
      h(RenderedModal, { title: 'Confirm', modelValue: open.confirmation }),
      h(RenderedModal, { title: 'Session', modelValue: open.session, focusOwner: open.owner }),
      h(ToastContainer),
    ],
  })
  const pinia = createPinia()
  app.use(pinia)
  const root = new Host()
  root.parent = doc.body
  doc.body.children.push(root)
  app.mount(root)
  cleanup = () => { app.unmount(); disposePinia(pinia) }
  const notices = () => doc.body.all().filter(el => el.props['aria-live'] === 'polite')
  const buttons = () => doc.body.all().filter(el => el.props['aria-label'] === '关闭通知')
  return { doc, open, notices, buttons, toast: useToastStore(pinia) }
}

test.each(['same', 'new'])('the overlay can animate only in its original entry: %s owner', async owner => {
  const { open, doc } = renderLayers()
  open.session = true
  await nextTick(); await nextTick()
  const layer = toRaw(doc.activeElement)!.parent!
  expect(layer.isConnected).toBe(true)
  if (owner === 'new') open.owner++
  open.session = false
  await nextTick()
  expect(doc.body.style.overflow).toBe('')
  // This renderer holds animation frames. A normal exit is still animating.
  expect(layer.isConnected).toBe(owner === 'same')
})

test('a nested confirmation stacks above its opener even if it mounted first', async () => {
  const { open, doc } = renderLayers()
  open.session = true
  await nextTick()
  open.confirmation = true
  await nextTick()
  const layer = (node: Host) => Number((node.props.style as { zIndex?: number })?.zIndex
    ?? (String(node.props.class).includes('z-50') ? 50 : 0))
  const overlays = doc.body.children.filter(node => String(node.props.class).includes('fixed inset-0'))
  expect(overlays).toHaveLength(2)
  const [confirmation, session] = overlays
  await nextTick()
  expect(toRaw(doc.activeElement)?.parent === confirmation).toBe(true)
  expect(layer(confirmation!)).toBeGreaterThan(layer(session!))
})

test('one notification region follows nested dialogs without importing earlier feedback', async () => {
  const { open, doc, toast, notices, buttons } = renderLayers()
  const region = notices()[0]!
  expect(region.props['aria-relevant']).toBe('additions')
  toast.success('login', 0)
  await nextTick()
  expect(region.closest()).toBeNull()
  expect(buttons()).toHaveLength(1)
  for (const panel of ['session', 'confirmation'] as const) {
    open[panel] = true
    await nextTick(); await nextTick()
    expect(notices()).toHaveLength(1)
    expect(notices()[0] === region).toBe(true)
    expect(toRaw(doc.activeElement)?.contains(region)).toBe(true)
    expect(buttons()).toHaveLength(0)
    toast.error(panel, 0)
    await nextTick()
    expect(buttons()).toHaveLength(1)
    expect(toRaw(doc.activeElement)?.contains(region)).toBe(true)
  }
  open.confirmation = false
  await nextTick()
  expect(toRaw(doc.activeElement)?.contains(region)).toBe(true)
  expect(buttons()).toHaveLength(2)
  open.session = false
  await nextTick()
  expect(region.closest()).toBeNull()
  expect(buttons()).toHaveLength(3)
  open.session = true
  await nextTick()
  expect(buttons()).toHaveLength(0) // reopening the same component is a new layer
})

test('newest notices first, described close buttons, and no focus loss on dismissal or expiry', async () => {
  const { doc, toast, notices, buttons } = renderLayers()
  toast.error('long-lived error', 0)
  toast.info('dismiss me', 0)
  await nextTick()
  const region = notices()[0]!
  const descriptions = buttons().map(b => region.all().find(el => el.props.id === b.props['aria-describedby'])?.text)
  expect(descriptions).toEqual(['dismiss me', 'long-lived error'])
  const previous = doc.body
  const enterRegion = () => {
    previous.focus()
    const enter = region.props.onFocusin as (e: object) => void
    enter({ type: 'focusin', currentTarget: region, relatedTarget: previous })
    buttons()[0]!.focus()
  }
  enterRegion()
  const dismiss = buttons()[0]!.props.onClick as () => void
  dismiss()
  await nextTick()
  expect(doc.activeElement === previous).toBe(true)
  expect(buttons()).toHaveLength(1)
  expect(toast.toasts.map(t => t.message)).toEqual(['long-lived error'])
  enterRegion()
  toast.remove(toast.toasts[0]!.id)
  await nextTick()
  expect(doc.activeElement === previous).toBe(true)
  expect(buttons()).toHaveLength(0)
})

test('closing a dialog restores the same action if a layout change replaced its element', async () => {
  const { outer, inner, opener, document } = mountModals()
  Object.assign(opener, { id: 'request-row-action' })
  Object.assign(document, { getElementById: (id: string) => id === 'request-row-action' ? inner.first : null })
  opener.focus()
  outer.props.modelValue = true
  await nextTick(); await nextTick()
  opener.isConnected = false
  outer.props.modelValue = false
  await nextTick()
  expect(document.activeElement).toBe(inner.first)
})

test('a removed opener uses the fallback, but an available opener still takes priority', async () => {
  const { outer, inner, opener, document, key } = mountModals()
  Object.assign(outer.props, { fallbackFocus: markRaw(inner.first) })
  for (const available of [true, false]) {
    opener.focus()
    outer.props.modelValue = true
    await nextTick(); await nextTick()
    opener.isConnected = available
    key('Escape')
    await nextTick()
    expect(document.activeElement).toBe(available ? opener : inner.first)
  }
})

test.each(['missing', 'hidden', 'available', 'new owner', 'moved focus'])(
  'a deferred focus fallback belongs to this dialog only: %s', async reason => {
    const { outer, inner, opener, document, key } = mountModals()
    const fallback = spyOn(inner.first, 'focus')
    Object.assign(outer.props, { focusOwner: 1, fallbackFocus: () => inner.first.focus() })
    opener.focus()
    outer.props.modelValue = true
    await nextTick(); await nextTick()
    opener.isConnected = reason === 'available' || reason === 'hidden'
    if (reason === 'hidden') spyOn(opener, 'focus').mockImplementation(() => {})
    if (reason === 'new owner') outer.props.focusOwner = 2
    if (reason === 'moved focus') inner.last.focus()
    key('Escape')
    await nextTick()
    expect(fallback).toHaveBeenCalledTimes(reason === 'missing' || reason === 'hidden' ? 1 : 0)
    if (reason === 'moved focus') expect(document.activeElement).toBe(inner.last)
    if (reason === 'available') expect(document.activeElement).toBe(opener)
  })

test('Escape and Tab selecting or dismissing IME candidates belong to the input method', async () => {
  const { outer, key, document } = mountModals()
  outer.props.modelValue = true
  await nextTick(); await nextTick()
  outer.last.focus()
  for (const ime of [{ isComposing: true }, { keyCode: 229 }]) {
    expect(key('Tab', false, ime).defaultPrevented).toBe(false)
    expect(document.activeElement).toBe(outer.last)
    key('Escape', false, ime)
    expect(outer.props.modelValue).toBe(true)
  }
  key('Escape')
  expect(outer.props.modelValue).toBe(false)
})

// Use the same fake focus targets as the real Modal tests, but let the
// layout handle drawer lifetime, history and the topbar handoff.
async function mountDrawer(path = '/requests', warm = false) {
  const fixture = mountModals()
  const { outer, opener } = fixture
  const state = { current: path, position: 4 }
  const media = Object.assign(new EventTarget(), { matches: false })
  Object.assign(window, { matchMedia: () => media, history: { state } })
  const router = createRouter({ history: createMemoryHistory(), routes: [
    { name: 'requests', path: '/requests', component: {} }, { name: 'accounts', path: '/accounts', component: {} },
    { name: 'settings', path: '/settings', component: {} },
  ] })
  await router.push(state.current)
  const pinia = createPinia()
  useAccountsStore(pinia).loading = true
  let layout!: ReturnType<typeof Layout.setup>
  const app = renderer.createApp({ setup() {
    layout = Layout.setup({}, { expose() {} })
    layout.sidebar.value = markRaw({ panel: outer.panel, focusDrawer: () => outer.first.focus() })
    layout.main.value = markRaw(fixture.inner.last)
    layout.topbar.value = markRaw({ focusMenu: () => opener.focus() })
    return () => null
  } }).use(pinia).use(router)
  app.config.idPrefix = 'layout'
  app.mount({})
  const stop = cleanup!
  cleanup = () => { app.unmount(); disposePinia(pinia); stop() }
  if (warm) {
    await router.push(state.current = '/accounts')
    await router.push(state.current = path)
  }
  opener.focus()
  await layout.openSidebar()
  return { ...fixture, layout, state, router, media }
}

test.each(['accounts', 'requests'])('cold or same-page link %s still closes immediately', async name => {
  const { layout, document, opener } = await mountDrawer()
  layout.onNavigate(name)
  expect(layout.sidebarOpen.value).toBe(false)
  await nextTick()
  expect(document.activeElement).toBe(opener)
  expect(document.body.style.overflow).toBe('clip')
})

const nextTask = () => new Promise<void>(resolve => setTimeout(resolve, 0))

test('a warm page switch keeps the outgoing list inert until the route commits', async () => {
  const { router, state, document, layout, opener, outer } = await mountDrawer('/requests', true)
  const moving = router.push('/accounts')
  layout.onNavigate('accounts')
  await nextTick()
  expect(layout.sidebarOpen.value).toBe(true)
  expect(document.body.style.overflow).toBe('hidden')
  expect(document.activeElement).toBe(outer.first)
  state.current = '/accounts'
  state.position++
  await moving
  await nextTick()
  expect(layout.sidebarOpen.value).toBe(false)
  expect(document.activeElement).toBe(opener)
  expect(document.body.style.overflow).toBe('clip')
  await layout.openSidebar()
  await nextTask()
  expect(layout.sidebarOpen.value).toBe(true)
})

test.each(['pending', 'cancelled', 'duplicate', 'modified'])(
  'dismiss the drawer without waiting for navigation: %s', async kind => {
    const { router, layout, document, opener, state } = await mountDrawer('/requests', true)
    const gate = Promise.withResolvers<boolean>()
    router.beforeEach(() => kind === 'pending' ? gate.promise : false)
    const moving = kind === 'modified' ? undefined : router.push(kind === 'duplicate' ? state.current : '/accounts')
    layout.onNavigate(kind === 'duplicate' ? 'requests' : 'accounts')
    await nextTask()
    expect(layout.sidebarOpen.value).toBe(false)
    expect(document.activeElement).toBe(opener)
    expect(document.body.style.overflow).toBe('clip')
    gate.resolve(false)
    await moving
    expect(router.currentRoute.value.path).toBe('/requests')
  })

test('an Escape followed by reopening retires the link fallback', async () => {
  const { layout, document, outer, key } = await mountDrawer('/requests', true)
  layout.onNavigate('accounts')
  key('Escape')
  await nextTick()
  await layout.openSidebar()
  await nextTask()
  expect(layout.sidebarOpen.value).toBe(true)
  expect(document.activeElement).toBe(outer.first)
  expect(document.body.style.overflow).toBe('hidden')
})

test('unmount retires a pending handoff without stealing focus from the next session', async () => {
  const { layout, document } = await mountDrawer('/requests', true)
  layout.onNavigate('accounts')
  cleanup!()
  cleanup = undefined
  document.activeElement = document.body
  await nextTask()
  expect(document.activeElement).toBe(document.body)
  expect(document.body.style.overflow).toBe('clip')
})

test('a settings leave confirmation can still return focus to the menu on cancellation', async () => {
  const { document, opener, layout, inner, key } = await mountDrawer('/settings', true)
  layout.onNavigate('accounts')
  await nextTick()
  expect(document.activeElement).toBe(opener)
  inner.props.modelValue = true
  await nextTick(); await nextTick()
  await nextTask()
  expect(document.activeElement).toBe(inner.panel)
  expect(document.body.style.overflow).toBe('hidden')
  key('Escape')
  await nextTick()
  expect(document.activeElement).toBe(opener)
  expect(document.body.style.overflow).toBe('clip')
})

test.each([false, true])('drawer recovers Tab after a label click and closes from body (shift=%s)', async shift => {
  const { document, key, outer, opener, layout } = await mountDrawer()
  expect(document.activeElement).toBe(outer.first)
  document.activeElement = document.body
  expect(key('Tab', shift).defaultPrevented).toBe(true)
  expect(document.activeElement).toBe(shift ? outer.last : outer.first)
  document.activeElement = document.body
  key('Escape')
  await nextTick()
  expect(layout.sidebarOpen.value).toBe(false)
  expect(document.activeElement).toBe(opener)
  expect(document.body.style.overflow).toBe('clip')
})

test('a confirmation over the drawer owns both keys and the lock until it closes', async () => {
  const { document, key, inner, layout, outer } = await mountDrawer()
  inner.props.modelValue = true
  await nextTick(); await nextTick()
  outer.first.focus()
  key('Tab')
  expect(document.activeElement).toBe(inner.first)
  key('Escape')
  await nextTick()
  expect(inner.props.modelValue).toBe(false)
  expect(layout.sidebarOpen.value).toBe(true)
  expect(document.body.style.overflow).toBe('hidden')
  for (const ime of [{ isComposing: true }, { keyCode: 229 }]) {
    key('Escape', false, ime)
    expect(key('Tab', true, ime).defaultPrevented).toBe(false)
  }
  expect(layout.sidebarOpen.value).toBe(true)
  key('Escape')
  expect(layout.sidebarOpen.value).toBe(false)
})

test('a same-route history traversal closes the drawer but replacing filters in the current entry does not', async () => {
  const { state, router, document, layout, opener } = await mountDrawer()
  await router.replace(state.current = '/requests?page=2')
  await nextTick()
  expect(layout.sidebarOpen.value).toBe(true)
  state.position--
  await router.push(state.current = '/requests')
  await nextTick()
  expect(layout.sidebarOpen.value).toBe(false)
  expect(document.body.style.overflow).toBe('clip')
  expect(document.activeElement).toBe(opener)
})

test('back navigation underneath a confirmation never focuses the covered menu', async () => {
  const { state, router, document, layout, inner } = await mountDrawer()
  inner.props.modelValue = true
  await nextTick(); await nextTick()
  state.position--
  await router.push(state.current = '/accounts')
  await nextTick()
  expect(layout.sidebarOpen.value).toBe(false)
  expect(document.activeElement).toBe(inner.panel)
  expect(document.body.style.overflow).toBe('hidden')
})

test('closure does not take back focus if another control received it before the handoff', async () => {
  const { layout, inner, document } = await mountDrawer()
  const closed = layout.closeSidebar()
  inner.first.focus()
  await closed
  expect(document.activeElement).toBe(inner.first)
})

test('widening keeps a still-visible navigation link focused', async () => {
  const { outer, media, document } = await mountDrawer()
  outer.last.focus()
  media.dispatchEvent(Object.assign(new Event('change'), { matches: true }))
  await nextTick()
  expect(document.activeElement).toBe(outer.last)
  expect(document.body.style.overflow).toBe('clip')
})

test('cancelling logout after Back restores the menu only if the opener was hidden and focus was lost', async () => {
  const { layout, inner, document, opener } = await mountDrawer()
  const dialog = useConfirm()
  for (const active of [document.body, inner.last]) {
    await layout.openSidebar()
    const pending = layout.handleLogout()
    await layout.closeSidebar()
    document.activeElement = active
    dialog.handleCancel()
    await pending
    expect(document.activeElement).toBe(active === document.body ? opener : active)
  }
})

test('a prevented key belongs to the child; only an open stack needs one window listener', async () => {
  const { outer, inner, key } = mountModals()
  const add = spyOn(window, 'addEventListener')
  const remove = spyOn(window, 'removeEventListener')
  outer.props.modelValue = true
  inner.props.modelValue = true
  await nextTick()
  expect(add.mock.calls.filter(([name]) => name === 'keydown')).toHaveLength(1)
  const event = Object.assign(new Event('keydown', { cancelable: true }), { key: 'Escape' })
  event.preventDefault()
  window.dispatchEvent(event)
  expect(inner.props.modelValue).toBe(true)
  key('Escape')
  await nextTick()
  expect(remove).not.toHaveBeenCalled()
  key('Escape')
  await nextTick()
  expect(remove.mock.calls.filter(([name]) => name === 'keydown')).toHaveLength(1)
})

test.each([true, false])('unmount checks live focus ownership even without a final prop update: %s', async owns => {
  const { inner, outer, document, opener } = mountModals()
  let current = true
  Object.assign(outer.props, { canRestoreFocus: () => current })
  opener.focus()
  outer.props.modelValue = true
  await nextTick(); await nextTick()
  current = owns
  if (!current) inner.last.focus()
  outer.unmount()
  expect(document.body.style.overflow).toBe('clip')
  expect(document.activeElement).toBe(current ? opener : inner.last)
})
