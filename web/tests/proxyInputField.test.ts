import { afterEach, expect, test } from 'bun:test'
import { plugin } from 'bun'
import { createRenderer, h, nextTick, ref } from 'vue'
import { compileScript, parse } from 'vue/compiler-sfc'

// Compile the real SFC; only the host controls are in memory. No browser or connection is needed.
plugin({ name: 'proxy-input-test', setup(build) {
  build.onLoad({ filter: /\/ProxyInputField\.vue$/ }, async ({ path }) => {
    const { descriptor } = parse(await Bun.file(path).text(), { filename: path })
    return { contents: compileScript(descriptor, { id: 'proxy-input', inlineTemplate: true }).content, loader: 'ts' }
  })
} })
const { default: Field } = await import('../src/components/ui/ProxyInputField.vue')

class Control extends EventTarget {
  constructor(readonly tag = '') { super() }
  value = ''
  textContent = ''
  selected = false
  selectedIndex = -1
  parent: Control | null = null
  options: Control[] = []
  getRootNode() { return this }
}

let unmount: (() => void) | undefined
const doc = Object.getOwnPropertyDescriptor(globalThis, 'Document')
const shadowRootDescriptor = Object.getOwnPropertyDescriptor(globalThis, 'ShadowRoot')
afterEach(() => {
  unmount?.()
  for (const [key, descriptor] of [['Document', doc], ['ShadowRoot', shadowRootDescriptor]] as const) {
    if (descriptor) Object.defineProperty(globalThis, key, descriptor)
    else Reflect.deleteProperty(globalThis, key)
  }
})

function mount(initial: string) {
  // Vue's native v-model checks the kind of root when the parent replaces focused input.
  Object.defineProperty(globalThis, 'Document', { configurable: true, value: class {} })
  Object.defineProperty(globalThis, 'ShadowRoot', { configurable: true, value: class {} })
  const controls = new Map<string, Control>()
  const renderer = createRenderer<Control, Control>({
    createElement(tag) {
      const node = new Control(tag)
      controls.set(tag, node)
      return node
    },
    insert(child, parent) { child.parent = parent; if (child.tag === 'option') parent.options.push(child) },
    patchProp(el, key, _, value) { if (key === 'value') el.value = value },
    parentNode: node => node.parent, nextSibling: () => null,
    createText: () => new Control(), createComment: () => new Control(),
    remove() {}, setText() {}, setElementText(node, text) { node.textContent = text },
  })
  const model = ref(initial), emitted: string[] = []
  const app = renderer.createApp({ setup: () => () => h(Field, {
    modelValue: model.value, 'onUpdate:modelValue': (v: string) => { emitted.push(v); model.value = v },
  }) })
  app.mount(new Control())
  unmount = () => app.unmount()
  const input = controls.get('input')!, select = controls.get('select')!
  return {
    emitted, model, state: () => [input.value, select.options[select.selectedIndex]?.value],
    choices: () => select.options.map(o => [o.value, o.textContent]),
    async type(value: string) { input.value = value; input.dispatchEvent(new Event('input')); await nextTick() },
    async choose(scheme: string) {
      select.selectedIndex = select.options.findIndex(o => o.value === scheme)
      select.options.forEach(o => { o.selected = o.value === scheme })
      select.dispatchEvent(new Event('change'))
      await nextTick()
    },
  }
}

test('menu order and labels stay paired with the values sent by v-model', async () => {
  const ui = mount('')
  const choices = [
    ['auto', '自动识别'], ['http', 'HTTP'], ['https', 'HTTPS'], ['socks5', 'SOCKS5'],
    ['socks5h', 'SOCKS5 远程DNS'], ['turn', 'TURN'], ['turns', 'TURNS'], ['sstp', 'SSTP'],
  ] as const
  expect(ui.choices()).toEqual(choices)
  expect(ui.state()).toEqual(['', 'auto'])
  const address = 'relay.invalid:9011'
  await ui.type(address)
  for (const [scheme] of choices) {
    await ui.choose(scheme)
    expect(ui.state()).toEqual([address, scheme])
    expect(ui.model.value).toBe(scheme === 'auto' ? address : `${scheme}://${address}`)
  }
  expect(ui.emitted).toHaveLength(choices.length) // Reselecting the initial "auto" emitted nothing.
})

test.each([
  ['', 'auto'], ['relay.invalid:3128', 'auto'], [' ftp://legacy.invalid:21 ', 'auto'],
  [' https://***@masked.invalid:8443  ', 'https'], ['SOCKS5H://[::1]:1080', 'socks5h'],
  ['turn:relay.invalid:3478', 'turn'], ['turns:relay.invalid:5349', 'turns'],
  ['sstp:relay.invalid:443', 'sstp'],
])('initial %j is displayed without editing the model', async (value, scheme) => {
  const ui = mount(value)
  await nextTick()
  expect(ui.state()).toEqual([value.trim(), scheme])
  expect(ui.emitted).toEqual([])
  expect(ui.model.value).toBe(value)
})

test('later external replacements and resets do not echo, including trimmed or masked input', async () => {
  const ui = mount('http://first.invalid')
  for (const [value, scheme] of [['  socks5://***@second.invalid:1080 ', 'socks5'], ['other.invalid:80', 'auto'], ['', 'auto']]) {
    ui.model.value = value!
    await nextTick()
    expect(ui.state()).toEqual([value!.trim(), scheme])
  }
  expect(ui.emitted).toEqual([])
})

test('only user edits emit: keep manual-shorthand display on parent echo and autodetect pasted schemes', async () => {
  const ui = mount('')
  await ui.choose('socks5')
  expect(ui.emitted).toEqual([])
  await ui.type(' relay.invalid:1080 ')
  expect(ui.state()).toEqual([' relay.invalid:1080 ', 'socks5'])
  await ui.type('https://new.invalid:8443')
  expect(ui.state()).toEqual(['https://new.invalid:8443', 'https'])
  await ui.type('')
  await ui.type(' ')
  expect(ui.emitted).toEqual(['socks5://relay.invalid:1080', 'https://new.invalid:8443', ''])
})
