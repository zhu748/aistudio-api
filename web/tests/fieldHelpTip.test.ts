import { expect, test } from 'bun:test'
import { plugin } from 'bun'
import { createRenderer, nextTick } from 'vue'
import { compileScript, parse } from 'vue/compiler-sfc'
import { CONFIG_SCHEMA } from '../src/components/config/schema.ts'

plugin({ name: 'field-help-fixture', setup(build) {
  build.onLoad({ filter: /\/FieldHelpTip\.vue$/ }, async ({ path }) => {
    const { descriptor } = parse(await Bun.file(path).text(), { filename: path })
    return { contents: compileScript(descriptor, { id: 'field-help' }).content, loader: 'ts' }
  })
} })
const { default: Tip } = await import('../src/components/config/FieldHelpTip.vue')

test('only an open help tip follows scrolling and it releases listeners on close or unmount', async () => {
  const renderer = createRenderer<object, object>({
    createElement: () => ({}), createText: () => ({}), createComment: () => ({}), insert() {},
    remove() {}, patchProp() {}, setText() {}, setElementText() {}, parentNode: () => null, nextSibling: () => null,
  })
  const saved = ['document', 'window'].map(key => [key, Object.getOwnPropertyDescriptor(globalThis, key)] as const)
  const events = new EventTarget()
  const listeners = new Set<EventListener>()
  const viewport = {
    innerWidth: 1200, innerHeight: 700,
    addEventListener(type: string, fn: EventListener, capture: boolean) {
      if (type === 'scroll' && capture) listeners.add(fn)
    },
    removeEventListener(type: string, fn: EventListener, capture: boolean) {
      if (type === 'scroll' && capture) listeners.delete(fn)
    },
  }
  let d!: ReturnType<typeof Tip.setup>
  const app = renderer.createApp({ setup() {
    d = Tip.setup({}, { expose() {} })
    return () => null
  } })
  try {
    Object.defineProperty(globalThis, 'document', { configurable: true, value: events })
    Object.defineProperty(globalThis, 'window', { configurable: true, value: viewport })
    app.mount({})
    expect(listeners.size).toBe(0)
    d.openTip(); await nextTick()
    expect(listeners.size).toBe(1)
    events.dispatchEvent(Object.assign(new Event('keydown'), { key: 'Escape' }))
    await nextTick()
    expect(listeners.size).toBe(0)
    d.openTip(); await nextTick()
    expect(listeners.size).toBe(1)
  } finally {
    app.unmount()
    for (const [key, descriptor] of saved) {
      if (descriptor) Object.defineProperty(globalThis, key, descriptor)
      else Reflect.deleteProperty(globalThis, key)
    }
  }
  expect(listeners.size).toBe(0)
})

test('searchable dictionary keys resolve to the same help entry', () => {
  for (const entry of Object.values(CONFIG_SCHEMA)) {
    expect(CONFIG_SCHEMA[entry.key]).toBe(entry)
  }
  expect(CONFIG_SCHEMA['generation.thinking_level'].title).toBe('思考强度等级')
  expect(CONFIG_SCHEMA['profile.is_image_model'].recommendedValue).toBe(true)
  expect(CONFIG_SCHEMA['profile.name'].recommendedValue).toBeUndefined()
})
