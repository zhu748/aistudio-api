import { preserveGlobals } from './browserGlobals.ts'
import { headlessRenderer as renderer } from './headlessRenderer.ts'
import { afterEach, expect, test } from 'bun:test'
import { createPinia } from 'pinia'
import { useClipboard } from '../src/composables/useClipboard.ts'
import { useToastStore } from '../src/stores/toast.ts'


const restoreGlobals = preserveGlobals('document', 'navigator', 'HTMLElement')
let cleanup: (() => void) | undefined
afterEach(() => {
  cleanup?.()
  cleanup = undefined
  restoreGlobals()
})

function mount(writeText?: (text: string) => Promise<void>) {
  class Control {
    isConnected = true
    disabled = false
    focused: FocusOptions[] = []
    matches(selector: string) { return selector === ':disabled' && this.disabled }
    focus(options: FocusOptions = {}) { this.focused.push(options); doc.activeElement = this }
  }
  const button = new Control(), other = new Control()
  const attached = new Set<object>()
  const body = Object.assign(new Control(), { appendChild(node: object) { attached.add(node) } })
  const textarea = Object.assign(new Control(), {
    value: '', selected: '', style: {}, setAttribute() {},
    select() { this.selected = this.value },
    remove() { attached.delete(this); if (doc.activeElement === this) doc.activeElement = body },
  })
  const calls: string[] = []
  const doc = {
    activeElement: button, body, createElement: () => textarea,
    execCommand(cmd: string) { calls.push(cmd); return true },
  }
  const navigator = writeText ? { clipboard: { writeText } } : {}
  for (const [key, value] of Object.entries({ navigator, document: doc, HTMLElement: Control })) {
    Object.defineProperty(globalThis, key, { configurable: true, value })
  }
  const pinia = createPinia()
  let clipboard!: ReturnType<typeof useClipboard>, sibling!: ReturnType<typeof useClipboard>
  const app = renderer.createApp({
    setup() { clipboard = useClipboard(); sibling = useClipboard(); return () => null },
  })
  app.use(pinia).mount({})
  const store = useToastStore(pinia)
  cleanup = () => { app.unmount(); store.$dispose() }
  return { doc, button, other, textarea, calls, attached, store, sibling, ...clipboard }
}

for (const result of ['success', 'failure', 'throw']) {
  test(`legacy copy restores keyboard focus without scrolling on ${result}`, async () => {
    const { doc, button, textarea, attached, store, copy, copied } = mount()
    let selected = ''
    doc.execCommand = cmd => {
      if (cmd === 'copy' && doc.activeElement === textarea) selected = textarea.selected
      if (result === 'throw') throw new Error('not available')
      return result === 'success'
    }
    await copy('示例\n  text ', 'example')
    expect(selected).toBe('示例\n  text ')
    expect(attached.size).toBe(0)
    expect(doc.activeElement).toBe(button)
    expect(button.focused).toEqual([{ preventScroll: true }])
    expect(copied.value).toBe(result === 'success' ? 'example' : null)
    expect(store.toasts[0]?.type).toBe(result === 'success' ? 'success' : 'error')
  })
}

test('a denied modern write still falls back while the copy button owns focus', async () => {
  const { doc, button, calls, copied, copy } = mount(async () => { throw Error() })
  await copy('sample', 1)
  expect([calls, copied.value]).toEqual([['copy'], 1])
  expect(doc.activeElement).toBe(button)
})

test('a late denial never blurs the field the user moved into', async () => {
  const { doc, other, calls, textarea, store, copy } = mount(async () => { throw Error() })
  const pending = copy('sample', 1)
  other.focus()
  await pending
  expect([calls, textarea.focused, other.focused]).toEqual([[], [], [{}]])
  expect(doc.activeElement).toBe(other)
  expect(store.toasts[0]?.type).toBe('error')
})

test('a redirected focus must not copy unrelated selected data', async () => {
  const { doc, other, textarea, attached, calls, copy, copied } = mount()
  textarea.focus = () => other.focus()
  await copy('sample', 1)
  expect([calls, attached.size, copied.value]).toEqual([[], 0, null])
  expect(doc.activeElement).toBe(other)
})

for (const change of ['moved', 'disconnected', 'disabled']) {
  test(`legacy cleanup leaves focus alone when the control is ${change}`, async () => {
    const { doc, button, other, attached, copy, copied } = mount()
    doc.execCommand = () => {
      if (change === 'moved') other.focus()
      if (change === 'disabled') button.disabled = true
      if (change === 'disconnected') button.isConnected = false
      return true
    }
    await copy('sample', 1)
    expect([attached.size, button.focused, copied.value]).toEqual([0, [], 1])
    expect(doc.activeElement).toBe(change === 'moved' ? other : doc.body)
  })
}

for (const separate of [false, true]) {
  test(`a late denial cannot replay an older copy across ${separate ? 'two controls' : 'one control'}`, async () => {
    const first = Promise.withResolvers<void>()
    const ui = mount(text => text === 'old' ? first.promise : Promise.resolve())
    const latest = separate ? ui.sibling : ui
    // Touch/keyboard activations need not move activeElement between buttons.
    const late = ui.copy('old', 1)
    await latest.copy('new', 2)
    first.reject(Error('denied'))
    await late
    expect([ui.calls, latest.copied.value, ui.copied.value, ui.store.toasts.length]).toEqual([[], 2, separate ? null : 2, 1])
  })
}

test('an unmounted owner cannot start a fallback or publish late feedback', async () => {
  const { calls, copied, copy, store } = mount(async () => { throw Error() })
  const pending = copy('sample', 1)
  cleanup?.()
  cleanup = undefined
  await pending
  expect([calls, copied.value, store.toasts.length]).toEqual([[], null, 0])
})
