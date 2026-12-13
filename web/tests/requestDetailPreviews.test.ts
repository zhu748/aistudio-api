import { afterEach, expect, jest, mock, spyOn, test } from 'bun:test'
import { plugin } from 'bun'
import { createPinia } from 'pinia'
import { createRenderer, h, nextTick, reactive } from 'vue'
import { compileScript, parse } from 'vue/compiler-sfc'

plugin({ name: 'request-detail-preview-test', setup(build) {
  // This fixture installs its own document and clock. Keep the real scheduler,
  // but don't transfer its singleton visibility listener to other test files.
  build.onResolve({ filter: /usePolling\.ts$/ }, ({ importer }) =>
    importer.endsWith('/RequestDetail.vue')
      ? { path: `${import.meta.dir}/../src/composables/usePolling.ts`, namespace: 'request-detail-preview-polling' }
      : undefined)
  build.onLoad({ filter: /.*/, namespace: 'request-detail-preview-polling' }, async ({ path }) => ({
    contents: await Bun.file(path).text(), loader: 'ts',
  }))
  build.onResolve({ filter: /\.vue$/ }, ({ importer, path }) =>
    importer.endsWith('/RequestDetail.vue') ? { path, namespace: 'request-detail-preview-child' } : undefined)
  build.onLoad({ filter: /.*/, namespace: 'request-detail-preview-child' }, ({ path }) => ({
    loader: 'object',
    exports: { default: { setup: (_: unknown, { slots }: { slots: { default?: () => [] } }) =>
      () => h(path.endsWith('/Button.vue') ? 'test-button' : 'test-child', slots.default?.() ?? []) } },
  }))
  build.onLoad({ filter: /\/RequestDetail\.vue$/ }, async ({ path }) => {
    const { descriptor } = parse(await Bun.file(path).text(), { filename: path })
    return { contents: compileScript(descriptor, { id: 'request-detail-preview-test', inlineTemplate: true }).content, loader: 'ts' }
  })
} })
const { default: Detail } = await import('../src/components/RequestDetail.vue')

class Node {
  constructor(readonly tag: string, public text = '') {}
  parent: Node | null = null
  children: Node[] = []
  props: Record<string, unknown> = {}
  get label(): string { return this.text + this.children.map(child => child.label).join('') }
  get descendants(): Node[] { return this.children.flatMap(child => [child, ...child.descendants]) }
}
function detach(node: Node) {
  if (node.parent) node.parent.children.splice(node.parent.children.indexOf(node), 1)
  node.parent = null
}
const renderer = createRenderer<Node, Node>({
  createElement: tag => new Node(tag),
  createText: text => new Node('#text', text),
  createComment: () => new Node('#comment'),
  insert(node, parent, anchor) {
    detach(node)
    node.parent = parent
    const index = anchor ? parent.children.indexOf(anchor) : -1
    parent.children.splice(index < 0 ? parent.children.length : index, 0, node)
  },
  remove: detach,
  setText(node, text) { node.text = text },
  setElementText(node, text) { node.children.slice().forEach(detach); node.text = text },
  patchProp(node, key, _, value) { node.props[key] = value },
  parentNode: node => node.parent,
  nextSibling: node => node.parent?.children[node.parent.children.indexOf(node) + 1] ?? null,
})
const flush = () => new Promise(resolve => setTimeout(resolve, 0))
let dispose: (() => Promise<void>) | undefined
afterEach(async () => {
  await dispose?.()
  dispose = undefined
  mock.restore()
})

function fixture(record: { result: string; status_code: number; delivery_state: string } = { result: 'success', status_code: 200, delivery_state: '' }) {
  const props = reactive({ requestId: 'A +/汉字', initialTab: 'payload' })
  const calls: { url: URL; signal?: AbortSignal; reply: (note?: string, status?: number) => void }[] = []
  let recordReads = 0
  spyOn(globalThis, 'fetch').mockImplementation((input, request) => {
    const url = new URL(String(input), 'http://localhost')
    if (!/\/(payload|upstream)$/.test(url.pathname)) {
      recordReads++
      return Promise.resolve(Response.json({
        request_id: props.requestId, ...record, started_at: 0, usage: {}, attempts: [], events: [],
      }))
    }
    // Not all intermediaries honor moving away. Resolve manually after observing abort
    // so the fixture checks both cancellation and stale UI updates with real request().
    return new Promise(resolve => calls.push({
      url, signal: request?.signal ?? undefined,
      reply: (note = 'already resolved', status = 200) => resolve(Response.json({ note, detail: note }, { status })),
    }))
  })
  const root = new Node('root')
  const app = renderer.createApp({ setup: () => () => h(Detail, props) })
  app.use(createPinia())
  app.component('RouterLink', { render: () => null })
  app.mount(root)
  let mounted = true
  const unmount = () => { if (mounted) app.unmount(); mounted = false }
  dispose = async () => { unmount(); for (const call of calls) call.reply(); await flush() }

  return {
    calls, props, root, unmount, recordReads: () => recordReads,
    async click(label: string) {
      const button = root.descendants.find(node => ['button', 'test-button'].includes(node.tag) && node.label.trim() === label)
      if (typeof button?.props.onClick !== 'function') throw new Error(`Missing control: ${label}`)
      // Refresh itself is asynchronous and intentionally left waiting on the transport.
      void button.props.onClick({})
      await nextTick()
    },
  }
}

test('client preview appears while the independent archive preview is still waiting', async () => {
  const ui = fixture()
  await flush()
  expect(ui.calls.map(c => `${c.url.pathname}${c.url.search}`)).toEqual([
    '/api/requests/A%20%2B%2F%E6%B1%89%E5%AD%97/payload?preview=true',
    '/api/requests/A%20%2B%2F%E6%B1%89%E5%AD%97/upstream',
  ])
  ui.calls[0].reply('客户端预览已返回')
  await flush()
  expect(ui.root.label).toContain('客户端预览已返回')
  expect(ui.root.label).toContain('正在查询上游交换快照')
  ui.calls[1].reply('归档预览暂不可读', 500)
  await flush()
  expect(ui.root.label).toContain('客户端预览已返回')
  expect(ui.root.label).toContain('归档预览暂不可读')
})

test('overlapping refresh clicks share one pair, and leaving or closing cancels obsolete previews', async () => {
  const ui = fixture()
  await flush()
  for (let i = 0; i < 4; i++) { await ui.click('刷新'); await flush() }
  expect(ui.calls).toHaveLength(2)
  await ui.click('调用概览')
  expect(ui.calls.map(c => c.signal?.aborted)).toEqual([true, true])
  await ui.click('请求与响应')
  expect(ui.calls).toHaveLength(4)
  ui.calls[0].reply('过期客户端预览')
  ui.calls[1].reply('过期归档错误', 500)
  ui.calls[2].reply('当前客户端预览')
  await flush()
  expect(ui.root.label).toContain('当前客户端预览')
  expect(ui.root.label).not.toContain('过期')
  ui.unmount()
  expect(ui.calls[3].signal?.aborted).toBe(true)
})

test('A→B→A invalidates both older pairs without resetting the latest preview', async () => {
  const ui = fixture()
  const a = ui.props.requestId
  ui.props.requestId = 'B'
  await nextTick()
  ui.props.requestId = a
  await nextTick()
  expect(ui.calls.map(c => c.signal?.aborted)).toEqual([true, true, true, true, false, false])
  ui.calls[4].reply('最新客户端预览')
  ui.calls[5].reply('最新归档预览')
  await flush()
  for (const stale of ui.calls.slice(0, 4)) stale.reply('过期预览')
  await flush()
  expect(ui.root.label).toContain('最新客户端预览')
  expect(ui.root.label).toContain('最新归档预览')
  expect(ui.root.label).not.toContain('过期预览')
})

test('one failed preview shows its error immediately; a later explicit refresh retries both', async () => {
  const ui = fixture()
  await flush()
  ui.calls[0].reply('客户端预览读取失败', 500)
  await flush()
  expect(ui.root.label).toContain('客户端预览读取失败')
  expect(ui.root.label).not.toContain('正在查询客户端原始请求')
  expect(ui.root.label).toContain('正在查询上游交换快照')
  ui.calls[1].reply('已有归档预览')
  await flush()
  await ui.click('刷新')
  expect(ui.calls).toHaveLength(4)
  ui.calls[2].reply('恢复客户端预览')
  ui.calls[3].reply('更新归档预览')
  await flush()
  expect(ui.root.label).toContain('恢复客户端预览')
  expect(ui.root.label).toContain('更新归档预览')
  expect(ui.root.label).not.toContain('客户端预览读取失败')
})

for (const outcome of ['delivered', 'expired'] as const) {
  test(`receipt-only polling updates a finished record after ${outcome} and then stops reading`, async () => {
    const saved = ['window', 'document'].map(key => [key, Object.getOwnPropertyDescriptor(globalThis, key)] as const)
    const install = (key: string, value: unknown) => Object.defineProperty(globalThis, key, { configurable: true, value })
    install('document', Object.assign(new EventTarget(), { hidden: false }))
    jest.useFakeTimers()
    install('window', { location: { protocol: 'http:' }, setTimeout })
    const tick = async (ms: number) => {
      jest.advanceTimersByTime(ms)
      for (let i = 0; i < 20; i++) await Promise.resolve()
      await nextTick()
    }
    const record = { result: 'success', status_code: 0, delivery_state: 'awaiting_delivery' }
    try {
      const ui = fixture(record)
      await tick(0)
      expect(ui.recordReads()).toBe(1)
      expect(ui.root.label).toContain('等待交付')
      expect(ui.calls).toHaveLength(2)
      for (const call of ui.calls) call.reply()
      Object.assign(record, {
        result: outcome === 'delivered' ? 'success' : 'cancelled',
        status_code: outcome === 'delivered' ? 200 : 0,
        delivery_state: outcome,
      })
      await tick(5000)
      expect(ui.recordReads()).toBe(2)
      expect(ui.root.label).toContain(outcome === 'delivered' ? '已交付' : '交付已过期')
      expect(ui.root.label).not.toContain('等待交付')
      await tick(15000)
      expect(ui.recordReads()).toBe(2)
      expect(ui.calls).toHaveLength(2)
    } finally {
      // Unmount before restoring the clocks, including on assertion failures.
      const cleanup = dispose?.()
      dispose = undefined
      await tick(0)
      await cleanup
      jest.useRealTimers()
      for (const [key, descriptor] of saved) {
        if (descriptor) Object.defineProperty(globalThis, key, descriptor)
        else Reflect.deleteProperty(globalThis, key)
      }
    }
  })
}
