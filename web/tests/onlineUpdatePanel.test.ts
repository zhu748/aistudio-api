import { afterEach, expect, test } from 'bun:test'
import { plugin } from 'bun'
import { createRenderer } from 'vue'
import { compileScript, parse } from 'vue/compiler-sfc'

plugin({ name: 'update-panel-fixture', setup(build) {
  build.onLoad({ filter: /.*/, namespace: 'update-panel-fixture' }, async () => {
    const filename = `${import.meta.dir}/../src/components/settings/OnlineUpdate.vue`
    const { descriptor } = parse(await Bun.file(filename).text(), { filename })
    return {
      contents: compileScript(descriptor, { id: 'update-panel-fixture', inlineTemplate: true }).content
        .replace("import Button from '@/components/ui/Button.vue'", "const Button = 'button'"),
      loader: 'ts',
    }
  })
} })
const { default: Panel } = await import('update-panel-fixture:Panel')

class Host {
  constructor(public tag = '', public text = '') {}
  parent: Host | null = null
  children: Host[] = []
  props: Record<string, unknown> = {}
  checked = false
  handlers: Record<string, (event: unknown) => void> = {}
  addEventListener(name: string, handler: (event: unknown) => void) { this.handlers[name] = handler }
  get content(): string { return this.text + this.children.map(child => child.content).join('') }
  find(tag: string, contains = ''): Host | undefined {
    if (this.tag === tag && this.content.includes(contains)) return this
    for (const child of this.children) {
      const found = child.find(tag, contains)
      if (found) return found
    }
  }
}
function remove(child: Host) {
  const siblings = child.parent?.children
  if (siblings) siblings.splice(siblings.indexOf(child), 1)
  child.parent = null
}
const renderer = createRenderer<Host, Host>({
  createElement: tag => new Host(tag),
  createText: text => new Host('', text),
  createComment: () => new Host(),
  insert(child, parent, anchor) {
    remove(child)
    parent.children.splice(anchor ? parent.children.indexOf(anchor) : parent.children.length, 0, child)
    child.parent = parent
  },
  remove,
  patchProp(node, key, _prev, next) { node.props[key] = next },
  setText(node, text) { node.text = text },
  setElementText(node, text) { node.children = []; node.text = text },
  parentNode: node => node.parent,
  nextSibling: node => node.parent?.children[node.parent.children.indexOf(node) + 1] ?? null,
})
const orig = ['window', 'sessionStorage', 'fetch'].map(key => [key, Object.getOwnPropertyDescriptor(globalThis, key)] as const)
let cleanup: (() => void) | undefined
afterEach(() => {
  cleanup?.()
  cleanup = undefined
  for (const [key, descriptor] of orig) {
    if (descriptor) Object.defineProperty(globalThis, key, descriptor)
    else Reflect.deleteProperty(globalThis, key)
  }
})
const tick = () => new Promise<void>(resolve => setImmediate(resolve))
const target = 'b'.repeat(40)
const info = {
  mode: 'render', source: 'render', platform: 'linux/amd64', commit: 'a'.repeat(40), modified: false,
  token_set: false, token_source: 'memory', revision: 'one',
}
async function mount(answer: (path: string) => Response) {
  const storage = new Map<string, string>()
  const root = new Host()
  const requests: string[] = []
  Object.defineProperty(globalThis, 'window', { configurable: true, value: { isSecureContext: true } })
  Object.defineProperty(globalThis, 'sessionStorage', { configurable: true, value: {
    getItem: (key: string) => storage.get(key),
    setItem: (key: string, value: string) => storage.set(key, value),
    removeItem: (key: string) => storage.delete(key),
  } })
  globalThis.fetch = (async (path: string) => { requests.push(path); return answer(path) }) as typeof fetch
  const app = renderer.createApp(Panel)
  app.mount(root)
  cleanup = () => app.unmount()
  await tick()
  async function click(label: string) {
    const button = root.find('button', label)
    expect(button).toBeDefined()
    expect(button?.props.disabled).not.toBe(true)
    ;(button?.props.onClick as () => unknown)()
    await tick()
  }
  return { root, storage, requests, click }
}

test.each([
  [408, { detail: 'gateway timeout' }, 'uncertain'],
  [409, { detail: 'another update is in progress' }, 'uncertain'],
  [409, { detail: 'target changed', code: 'update_not_submitted' }, null],
  [503, { detail: 'service unavailable', code: 'update_not_submitted' }, 'uncertain'],
  [200, { target, previous: 'dep-original123', id: 'dep-updated1234', state: 'submitted' }, 'uncertain'],
  [202, { target, state: 'submitted' }, 'uncertain'],
  [202, { target, previous: 'dep-original123', id: 'dep-original123', state: 'submitted' }, 'uncertain'],
  [202, { target, previous: 'dep-original123', id: 'dep-updated1234', state: 'submitted' }, 'submitted'],
  [202, { target, previous: 'dep-original123', state: 'queued' }, 'queued'],
] as const)('deployment response %i keeps a receipt until explicitly resolved %#', async (status, body, state) => {
  const { root, storage, click } = await mount(path => path === '/api/updates/apply'
    ? Response.json(body, { status })
    : Response.json(path === '/api/updates/check'
      ? { ...info, check: { head: target, confirmation: 'fresh', checked_at: '2026-12-13' } }
      : info))
  await click('检查更新')
  const input = root.find('input')!
  input.checked = true
  input.handlers.change?.({ target: input })
  await tick()
  await click('确认在线更新')
  const receipt = JSON.parse(storage.get('aistudio-update-receipt') || 'null')
  if (state === null) expect(receipt).toBeNull()
  else expect(receipt).toMatchObject({ target, state })
  if (state === 'uncertain') {
    expect(root.content).toContain('部署结果未知，请勿重复提交')
    expect(root.find('button', '确认在线更新')).toBeUndefined()
  }
})

test('can reload changed local token metadata without checking GitHub', async () => {
  let changed = false
  const { root, requests, click } = await mount(() => Response.json({ ...info, token_set: changed }))
  changed = true
  await click('读取本机信息')
  expect(requests).toEqual(['/api/updates', '/api/updates'])
  expect(root.content).toContain('GitHub Token（可选） · 已配置')
})
