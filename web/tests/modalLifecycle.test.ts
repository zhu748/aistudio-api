import { afterEach, expect, test, spyOn } from 'bun:test'
import { plugin } from 'bun'
import { createRenderer, markRaw, nextTick, reactive } from 'vue'
import { compileScript, parse } from 'vue/compiler-sfc'
import { useConfirm } from '../src/composables/useConfirm.ts'

plugin({ name: 'modal-fixture', setup(build) {
  build.onLoad({ filter: /.*/, namespace: 'modal-fixture' }, async () => {
    const filename = `${import.meta.dir}/../src/components/ui/Modal.vue`
    const { descriptor } = parse(await Bun.file(filename).text(), { filename })
    return { contents: compileScript(descriptor, { id: 'modal-fixture' }).content, loader: 'ts' }
  })
} })
const { default: Modal } = await import('modal-fixture:Modal')
const renderer = createRenderer<object, object>({
  createElement: () => ({}), createText: () => ({}), createComment: () => ({}),
  insert() {}, remove() {}, patchProp() {}, setText() {}, setElementText() {},
  parentNode: () => null, nextSibling: () => null,
})
const globals = ['window', 'document', 'HTMLElement'].map(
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
  const document = { body: { style: { overflow: 'clip' } }, activeElement: null as MockElement | null }
  class MockElement {
    isConnected = true
    focus() { document.activeElement = this }
    getClientRects() { return [{}] }
  }
  Object.defineProperty(globalThis, 'window', { configurable: true, value: window })
  Object.defineProperty(globalThis, 'document', { configurable: true, value: document })
  Object.defineProperty(globalThis, 'HTMLElement', { configurable: true, value: MockElement })
  const mount = () => {
    const props = reactive({ modelValue: false })
    const first = new MockElement(), last = new MockElement()
    const panel = markRaw(Object.assign(new MockElement(), { querySelectorAll: () => [first, last] }))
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
  const key = (key: string, shiftKey = false) => {
    const event = Object.assign(new Event('keydown', { cancelable: true }), { key, shiftKey })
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

  outer.last.focus() // An inactive dialog must not intercept keyboard navigation.
  expect(key('Tab').defaultPrevented).toBe(false)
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
  expect(dialog.options.value).toEqual({
    title: '操作确认', message: 'first', confirmText: '确认执行', cancelText: '取消', variant: 'danger',
  })
  const second = dialog.confirm({ title: 'next', message: 'second', variant: 'warning' })
  expect(await first).toBe(false)
  expect(dialog.options.value).toMatchObject({ title: 'next', variant: 'warning' })
  dialog.handleCancel()
  expect(await second).toBe(false)
  const third = dialog.confirm('third')
  dialog.handleConfirm()
  expect(await third).toBe(true)
  expect(dialog.isOpen.value).toBe(false)
})
