import { expect, test } from 'bun:test'
import { plugin } from 'bun'
import { createRenderer, nextTick, Teleport, type VNode } from 'vue'
import { compileScript, parse } from 'vue/compiler-sfc'
import { CONFIG_SCHEMA, SCHEMA_FIELDS, searchFields } from '../src/components/config/schema.ts'

plugin({ name: 'field-help-fixture', setup(build) {
  build.onLoad({ filter: /\/FieldHelpTip\.vue$/ }, async ({ path }) => {
    const { descriptor } = parse(await Bun.file(path).text(), { filename: path })
    return { contents: compileScript(descriptor, { id: 'field-help', inlineTemplate: true }).content, loader: 'ts' }
  })
} })
const { default: Tip } = await import('../src/components/config/FieldHelpTip.vue')

test('help tip ignores stationary cursor entries on dismissal and follows scroll only while open', async () => {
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
  type Handlers = Record<string, () => void>
  let trigger!: Handlers, popup!: Handlers
  let button!: { onFocus(): void; onBlur(): void; onClick(e: Event): void; 'aria-expanded': boolean; 'aria-describedby'?: string }
  const app = renderer.createApp({ setup() {
    const render = Tip.setup({}, { expose() {} })
    return () => {
      // Capture the compiled event bindings, including the popup still fading out after Escape.
      const root = render({}, [])
      trigger = root.props
      button = root.children.find((v: VNode) => v.type === 'button').props
      const [transition] = root.children.find((v: VNode) => v.type === Teleport).children
      popup = transition.children.default()[0].props
      return null
    }
  } })
  const escape = () => events.dispatchEvent(Object.assign(new Event('keydown'), { key: 'Escape' }))
  try {
    Object.defineProperty(globalThis, 'document', { configurable: true, value: events })
    Object.defineProperty(globalThis, 'window', { configurable: true, value: viewport })
    app.mount({})
    expect(listeners.size).toBe(0)
    button.onFocus(); await nextTick()
    expect(listeners.size).toBe(1)
    const fading = popup
    escape(); await nextTick()
    expect(listeners.size).toBe(0)
    fading.onMouseenter()
    trigger.onMouseenter?.()
    await nextTick()
    expect(button['aria-expanded']).toBe(false)
    expect(button['aria-describedby']).toBeUndefined()
    expect(listeners.size).toBe(0)

    trigger.onMousemove(); await nextTick()
    expect(listeners.size).toBe(1)
    escape(); await nextTick()
    trigger.onMousemove(); await nextTick()
    expect(listeners.size).toBe(0)
    trigger.onMouseleave()
    trigger.onMousemove(); await nextTick()
    expect(listeners.size).toBe(1)
    trigger.onMouseleave()
    popup.onMouseenter()
    await Bun.sleep(125)
    expect(listeners.size).toBe(1)
    popup.onMouseleave()
    await Bun.sleep(125)
    expect(listeners.size).toBe(0)
    button.onFocus(); await nextTick()
    button.onBlur()
    const click = () => button.onClick(new Event('click'))
    click()
    await Bun.sleep(125)
    expect(listeners.size).toBe(1)
    click(); await nextTick()
    expect(listeners.size).toBe(0)
    button.onFocus(); await nextTick()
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
