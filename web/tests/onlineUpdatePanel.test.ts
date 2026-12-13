import { afterEach, expect, test } from 'bun:test'
import { plugin } from 'bun'
import { createRenderer } from 'vue'
import { compileScript, parse } from 'vue/compiler-sfc'
import { refreshCurrentPage, refreshSuperseded } from '../src/composables/usePageRefresh.ts'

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
async function mount(answer: (path: string) => Response | Promise<Response>, storage = new Map<string, string>()) {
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
  return { root, storage, requests, click, unmount: cleanup }
}

async function confirmApply(panel: Awaited<ReturnType<typeof mount>>) {
  await panel.click('检查更新')
  const input = panel.root.find('input')!
  input.checked = true
  input.handlers.change?.({ target: input })
  await tick()
  await panel.click('确认在线更新')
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
  const panel = await mount(path => path === '/api/updates/apply'
    ? Response.json(body, { status })
    : Response.json(path === '/api/updates/check'
      ? { ...info, check: { head: target, confirmation: 'fresh', checked_at: '2026-12-13' } }
      : info))
  await confirmApply(panel)
  const { root, storage } = panel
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

const oldReceipt = { target, id: 'dep-original123', previous: 'dep-initial1234', state: 'submitted' }
const newReceipt = { target: 'c'.repeat(40), id: 'dep-newbuild123', previous: oldReceipt.id, state: 'submitted' }

test.each(['load', 'failed', 'healthy'] as const)('a closed panel cannot replace or clear a newer receipt after delayed %s', async stage => {
  const delayed = Promise.withResolvers<Response>()
  const old = await mount(path => stage === 'load' || path === '/api/updates/status'
    ? delayed.promise
    : Response.json({ ...info, pending: oldReceipt }))
  if (stage !== 'load') await old.click('核验部署')
  old.unmount()
  const current = await mount(() => Response.json({ ...info, pending: newReceipt }), old.storage)
  delayed.resolve(Response.json(stage === 'load'
    ? { ...info, pending: oldReceipt }
    : stage === 'failed'
      ? { deployment: { ...oldReceipt, state: 'failed' } }
      : { current: target, live: target, live_id: oldReceipt.id, busy: false }))
  await tick()
  expect(JSON.parse(current.storage.get('aistudio-update-receipt') ?? 'null')).toEqual(newReceipt)
  expect(current.requests).toEqual(['/api/updates'])
})

test('refreshing the current page observes local update state and reports read failure', async () => {
  let response: typeof info | null = info
  const { root, requests } = await mount(() => response ? Response.json(response) : new Response(null, { status: 503 }))
  response = { ...info, token_set: true }
  expect(await refreshCurrentPage()).toBe(true)
  expect(root.content).toContain('GitHub Token（可选） · 已配置')
  response = null
  expect(await refreshCurrentPage()).toBe(false)
  expect(requests).toEqual(['/api/updates', '/api/updates', '/api/updates'])
})

test('leaving the update tab supersedes an outstanding toolbar refresh', async () => {
  const delayed = Promise.withResolvers<Response>()
  let initial = true
  const panel = await mount(() => initial ? Response.json(info) : delayed.promise)
  initial = false
  const refreshing = refreshCurrentPage()
  panel.unmount()
  cleanup = undefined
  delayed.resolve(Response.json(info))
  expect(await refreshing).toBe(refreshSuperseded)
})

test.each([202, 409])('a late apply response (%i) cannot clobber a newer deployment', async status => {
  const delayed = Promise.withResolvers<Response>()
  const old = await mount(path => path === '/api/updates/apply'
    ? delayed.promise
    : Response.json({ ...info, check: { head: target, confirmation: 'fresh' } }))
  await confirmApply(old)
  const busyRefresh = await refreshCurrentPage()
  old.unmount()
  expect(JSON.parse(old.storage.get('aistudio-update-receipt')!)).toMatchObject({ target, state: 'uncertain' })
  const current = await mount(() => Response.json({ ...info, pending: newReceipt }), old.storage)
  delayed.resolve(Response.json(status === 202 ? oldReceipt : { code: 'update_not_submitted' }, { status }))
  await tick()
  expect(JSON.parse(current.storage.get('aistudio-update-receipt') ?? 'null')).toEqual(newReceipt)
  expect(busyRefresh).toBe(refreshSuperseded)
})

test('a token write can observe another tab’s pending deployment', async () => {
  const { root, click, storage } = await mount(path => Response.json(path === '/api/updates/token'
    ? { ...info, pending: newReceipt }
    : { ...info, token_set: true }))
  await click('清除令牌')
  expect(root.content).toContain(newReceipt.id)
  expect(JSON.parse(storage.get('aistudio-update-receipt') ?? 'null')).toEqual(newReceipt)
})

test('a second deployment reported after the health checks remains pending', async () => {
  let visits = 0
  const { root, click, storage } = await mount(path => {
    if (path === '/api/updates/status') return Response.json({ current: target, live: target, live_id: oldReceipt.id, busy: false })
    if (path === '/healthz') return Response.json({ status: 'ok' })
    if (path === '/api/ready') return Response.json({ ready: true })
    return Response.json({ ...info, commit: target, pending: visits++ ? newReceipt : oldReceipt })
  })
  await click('核验部署')
  expect(root.content).toContain(newReceipt.id)
  expect(root.content).not.toContain('已核实目标提交')
  expect(JSON.parse(storage.get('aistudio-update-receipt') ?? 'null')).toEqual(newReceipt)
})
