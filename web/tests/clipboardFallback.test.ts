import { expect, test } from 'bun:test'
import { createPinia } from 'pinia'
import { createRenderer } from 'vue'
import { useClipboard } from '../src/composables/useClipboard.ts'
import { useToastStore } from '../src/stores/toast.ts'

const renderer = createRenderer<object, object>({
  createElement: () => ({}), createText: () => ({}), createComment: () => ({}),
  insert() {}, remove() {}, patchProp() {}, setText() {}, setElementText() {},
  parentNode: () => null, nextSibling: () => null,
})

test('legacy copy removes its temporary textarea even when the browser throws', async () => {
  const saved = ['document', 'navigator'].map(key =>
    [key, Object.getOwnPropertyDescriptor(globalThis, key)] as const)
  const attached = new Set<object>()
  const textarea = {
    value: '',
    setAttribute() {}, style: {}, focus() {}, select() {},
    remove() { attached.delete(textarea) },
  }
  Object.defineProperty(globalThis, 'navigator', { configurable: true, value: {} })
  Object.defineProperty(globalThis, 'document', { configurable: true, value: {
    body: { appendChild: (node: object) => attached.add(node) },
    createElement: () => textarea,
    execCommand() { throw new Error('not available') },
  } })
  const pinia = createPinia()
  let clipboard!: ReturnType<typeof useClipboard>
  const app = renderer.createApp({
    setup() { clipboard = useClipboard(); return () => null },
  })
  app.use(pinia).mount({})
  const store = useToastStore(pinia)
  try {
    await clipboard.copy('copied text', 'example')
    expect(attached.size).toBe(0)
    expect(clipboard.copied.value).toBeNull()
    expect(store.toasts[0]?.type).toBe('error')
  } finally {
    app.unmount()
    store.$dispose()
    for (const [key, descriptor] of saved) {
      if (descriptor) Object.defineProperty(globalThis, key, descriptor)
      else Reflect.deleteProperty(globalThis, key)
    }
  }
})
