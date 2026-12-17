import { expect, test } from 'bun:test'
import { plugin } from 'bun'
import { createRenderer, nextTick } from 'vue'
import { compileScript, parse } from 'vue/compiler-sfc'
import { CONFIG_SCHEMA, SCHEMA_FIELDS, searchFields } from '../src/components/config/schema.ts'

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
  expect(Object.keys(CONFIG_SCHEMA)).toEqual(SCHEMA_FIELDS.map(f => f.key))
  for (const entry of SCHEMA_FIELDS) {
    expect(CONFIG_SCHEMA[entry.key]).toBe(entry)
  }
  expect(CONFIG_SCHEMA['generation.thinking_level'].title).toBe('思考强度等级')
  expect(CONFIG_SCHEMA['profile.is_image_model'].recommendedValue).toBe(true)
  expect(CONFIG_SCHEMA['profile.name'].recommendedValue).toBeUndefined()
})

test('dictionary search finds titles, keys, descriptions, explanations and tags', () => {
  const keys = (text: string) => searchFields(text, 'all').map(f => f.key)
  expect(keys('规则分组名称')).toEqual(['profile.name'])
  expect(keys('  LoCk_ThiNKing  ')).toEqual(['generation.lock_thinking_level'])
  expect(keys('控制客户端')).toEqual(['generation.media_resolution'])
  expect(keys('GEMMA-')).toEqual(['match.prefixes'])
  expect(keys('推理速度')).toEqual(['generation.thinking_level'])
})

test('category filters intersect search results without reordering or hiding other fields from All', () => {
  const keys = (category: string) => searchFields('防拦截', category).map(f => f.key)
  expect(keys('tools')).toEqual([])
  expect(keys('safety')).toEqual(['safety.settings', 'profile.drop_unsupported_params'])
  expect(keys('all')).toEqual([...keys('safety'), 'system.drop_unsupported_params'])
  expect(searchFields(' ', 'profiles').map(f => f.key)).toEqual(['profile.name', 'profile.is_image_model'])
  expect(searchFields(' ', 'all')).toEqual(SCHEMA_FIELDS)
})
