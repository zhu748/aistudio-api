import { afterEach, expect, jest, mock, spyOn, test } from 'bun:test'
import { plugin } from 'bun'
import { createPinia } from 'pinia'
import { createRenderer, h, nextTick, reactive, shallowRef } from 'vue'
import { compileScript, parse } from 'vue/compiler-sfc'
import { getToken, setToken } from '../src/api/client.ts'
import { operationsApi } from '../src/api/operations.ts'
import { useAuthStore } from '../src/stores/auth.ts'
import { useSystemStore } from '../src/stores/system.ts'
import { useToastStore } from '../src/stores/toast.ts'
import * as files from '../src/utils/requests.ts'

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
    importer.endsWith('/RequestDetail.vue') && !path.endsWith('/RequestJsonPreview.vue')
      ? { path, namespace: 'request-detail-preview-child' } : undefined)
  build.onLoad({ filter: /.*/, namespace: 'request-detail-preview-child' }, ({ path }) => ({
    loader: 'object',
    exports: { default: { setup: (_: unknown, { slots }: { slots: { default?: () => [] } }) =>
      () => h(path.endsWith('/Button.vue') ? 'test-button' : 'test-child', slots.default?.() ?? []) } },
  }))
  build.onLoad({ filter: /\/(RequestDetail|RequestJsonPreview)\.vue$/ }, async ({ path }) => {
    const { descriptor } = parse(await Bun.file(path).text(), { filename: path })
    return { contents: compileScript(descriptor, { id: 'request-detail-preview-test', inlineTemplate: true }).content, loader: 'ts' }
  })
} })
const { default: Detail } = await import('../src/components/RequestDetail.vue')

class Node {
  constructor(readonly tag: string, public text = '') {}
  moved = false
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
    if (node.parent) node.moved = true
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

const finished = { result: 'success', status_code: 200, delivery_state: '' }
function fixture(record = finished, stageHistory = false, pinia = createPinia(), requestId = 'A +/汉字', tab = 'payload') {
  const props = reactive({ requestId, tab, logVisit: undefined as { page: number; top: number } | undefined })
  const calls: {
    url: URL; signal?: AbortSignal
    reply: (note?: string, status?: number) => void
    respond: (response: Response) => void
  }[] = []
  const history: { method: string; signal?: AbortSignal; reply: (response: Response) => void }[] = []
  const response = (fields = record) => Response.json({
    request_id: props.requestId, started_at: 0, method: 'POST', path: '/test',
    model: '', account_id: '', key_id: '', proxy: '', signer: '', error: '', finish_reason: '',
    is_stream: false, elapsed_ms: null, usage: {}, attempts: [], events: [], ...fields,
  })
  let recordReads = 0
  spyOn(globalThis, 'fetch').mockImplementation((input, request) => {
    const url = new URL(String(input), 'http://localhost')
    if (!/\/(payload|upstream)$/.test(url.pathname)) {
      const method = request?.method ?? 'GET'
      if (method === 'GET') recordReads++
      if (stageHistory) return new Promise(resolve => history.push({
        method, signal: request?.signal ?? undefined, reply: resolve,
      }))
      return Promise.resolve(response())
    }
    // Not all intermediaries honor moving away. Resolve manually after observing abort
    // so the fixture checks both cancellation and stale UI updates with real request().
    return new Promise(resolve => calls.push({
      url, signal: request?.signal ?? undefined, respond: resolve,
      reply: (note = 'already resolved', status = 200) => resolve(Response.json({ note, detail: note }, { status })),
    }))
  })
  const root = new Node('root')
  const detail = shallowRef<InstanceType<typeof Detail>>()
  const app = renderer.createApp({ setup: () => () => h(Detail, {
    ...props, ref: detail, 'onUpdate:tab': (value: string) => { props.tab = value },
  }) })
  app.use(pinia)
  app.component('RouterLink', { render: () => null })
  app.mount(root)
  let mounted = true
  const unmount = () => { if (mounted) app.unmount(); mounted = false }
  const previous = dispose
  dispose = async () => {
    unmount()
    if (previous) await previous()
    for (const call of calls) call.reply()
    for (const call of history) call.reply(Response.json({ detail: 'disposed' }, { status: 503 }))
    await flush()
  }

  const button = (label: string) => root.descendants.find(node =>
    ['button', 'test-button'].includes(node.tag) && node.label.trim() === label)
  return {
    detail, button, calls, props, root, unmount, recordReads: () => recordReads, history, response,
    clear: () => useSystemStore(pinia).clearRequestHistory(),
    async click(label: string) {
      const target = button(label)
      if (typeof target?.props.onClick !== 'function') throw new Error(`Missing control: ${label}`)
      // Refresh itself is asynchronous and intentionally left waiting on the transport.
      void target.props.onClick({})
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

const running = { result: 'running', status_code: 0, delivery_state: '' }
const sampledMiss = () => Response.json({ available: false, sampled_running: true, note: '旧的缺失提示' })

test.each(['early', 'late'])('first finished detail only rechecks the %s running sample, without waiting for its sibling', async order => {
  const ui = fixture(finished, true)
  const side = order === 'early' ? 0 : 1
  expect(ui.calls).toHaveLength(2)
  if (order === 'early') ui.calls[side].respond(sampledMiss())
  await flush()
  expect(ui.calls).toHaveLength(2)
  ui.history[0].reply(ui.response())
  await flush()
  if (order === 'late') {
    expect(ui.calls).toHaveLength(2)
    ui.calls[side].respond(sampledMiss())
    await flush()
  }
  expect(ui.calls).toHaveLength(3)
  expect(ui.calls[2].url.href).toBe(ui.calls[side].url.href)
  expect(ui.root.label).not.toContain('旧的缺失提示')
  ui.calls[2].reply('已补齐')
  await flush()
  expect(ui.root.label).toContain('已补齐')
  ui.calls[1 - side].respond(Response.json({ available: false, sampled_running: false, note: '确实没有' }))
  await flush()
  expect(ui.root.label).toContain('确实没有')
  expect(ui.calls).toHaveLength(3)
})

test('two provisional previews before a pending receipt: independent reads, one recheck each, no retry loop', async () => {
  const ui = fixture({ ...finished, delivery_state: 'awaiting_delivery', status_code: 0 }, true)
  ui.calls[0].respond(sampledMiss())
  ui.calls[1].respond(Response.json({
    available: true, sampled_running: true, upstream: { body_bytes: 0, headers: {} }, response: { body: '阶段样本' },
  }))
  await flush()
  ui.history[0].reply(ui.response())
  await flush()
  expect(ui.calls).toHaveLength(4)
  expect(ui.root.label).toContain('阶段样本')
  expect(ui.root.label).not.toContain('旧的缺失提示')
  await ui.click('刷新')
  ui.history[1].reply(ui.response(finished))
  ui.calls[3].reply('核对失败', 503)
  ui.calls[2].respond(sampledMiss())
  await flush()
  expect(ui.root.label).toContain('核对失败')
  expect(ui.root.label).toContain('阶段样本')
  expect(ui.root.label).not.toContain('旧的缺失提示')
  expect(ui.calls).toHaveLength(4)
  await ui.click('刷新')
  expect(ui.history).toHaveLength(3)
  expect(ui.calls).toHaveLength(6)
})

test('a failed first detail cannot lend the next attempt a pending preview or a stale error', async () => {
  const ui = fixture(finished, true)
  ui.calls[0].respond(sampledMiss())
  ui.history[0].reply(Response.json({ detail: '详情暂时不可用' }, { status: 503 }))
  await flush()
  expect(ui.calls).toHaveLength(2)
  await ui.click('重试')
  expect(ui.calls[1].signal?.aborted).toBe(true)
  expect(ui.calls).toHaveLength(4)
  ui.calls[1].reply('旧的错误', 503)
  ui.calls[2].respond(sampledMiss())
  ui.calls[3].reply('当前归档失败', 503)
  ui.history[1].reply(ui.response())
  await flush()
  expect(ui.calls).toHaveLength(5)
  ui.calls[4].reply('本次正文')
  await flush()
  expect(ui.root.label).toContain('本次正文')
  expect(ui.root.label).toContain('当前归档失败')
  expect(ui.root.label).not.toContain('旧的')
})

test.each(['running', '404', 'token', 'closed', 'tab', 'id', 'clear'])('provisional reads cannot outlive the initial detail owner (%s)', async change => {
  const ui = fixture(finished, true)
  ui.calls[0].respond(sampledMiss())
  await flush()
  if (change === 'closed') ui.unmount()
  if (change === 'token') setToken(getToken())
  if (change === 'tab') ui.props.tab = 'overview'
  if (change === 'id') ui.props.requestId = 'B'
  if (change === 'clear') {
    const done = ui.clear()
    ui.history[1].reply(Response.json({ removed: 1 }))
    await done
  }
  await nextTick()
  ui.history[0].reply(change === '404' ? Response.json({ detail: '记录不存在' }, { status: 404 })
    : ui.response(change === 'running' ? running : finished))
  ui.calls[1].respond(sampledMiss())
  await flush()
  if (change === 'running') expect(ui.root.label).toContain('旧的缺失提示')
  else expect(ui.root.label).not.toContain('旧的缺失提示')
  expect(ui.calls).toHaveLength(change === 'id' ? 4 : 2)
})

test.each([
  ['success', 'delivered', '已交付'],
  ['success', 'awaiting_delivery', '等待交付'],
  ['timeout', 'broken', '交付中断'],
  ['cancelled', '', '已取消'],
])('producer completion (%s, %s) replaces a running pair; new and old reads can finish in either order', async (result, delivery_state, label) => {
  const ui = fixture(running, true)
  ui.history[0].reply(ui.response())
  await flush()
  await ui.click('刷新')
  expect(ui.calls).toHaveLength(2)
  const final = { result, delivery_state, status_code: 0 }
  ui.history[1].reply(ui.response(final))
  await flush()
  expect(ui.root.label).toContain(label)
  expect(ui.calls.map(c => c.signal?.aborted)).toEqual([true, true, false, false])
  expect(ui.calls.slice(2).map(c => c.url.href)).toEqual(ui.calls.slice(0, 2).map(c => c.url.href))
  ui.calls[0].reply('旧客户端错误', 500)
  ui.calls[3].reply('最终归档')
  await flush()
  expect(ui.root.label).toContain('最终归档')
  expect(ui.root.label).toContain('正在查询客户端原始请求')
  await ui.click('刷新')
  ui.history[2].reply(ui.response(final))
  ui.calls[2].reply('最终正文')
  ui.calls[1].reply('旧归档')
  await flush()
  expect(ui.calls).toHaveLength(4)
  expect(ui.root.label).toContain('最终正文')
  expect(ui.root.label).toContain('最终归档')
  expect(ui.root.label).not.toContain('旧')
})

test('previews from the same refresh can finish before the record: replace a miss, keep readable content during recheck', async () => {
  const ui = fixture(running, true)
  ui.history[0].reply(ui.response())
  ui.calls[0].reply()
  ui.calls[1].reply()
  await flush()
  await ui.click('刷新')
  ui.calls[2].respond(Response.json({ available: false, note: '执行中尚无正文' }))
  ui.calls[3].respond(Response.json({ upstream: { body_bytes: 0, headers: {} }, response: { body: '中间样本' } }))
  await flush()
  expect(ui.root.label).toContain('执行中尚无正文')
  ui.history[1].reply(ui.response(finished))
  await flush()
  expect(ui.calls).toHaveLength(6)
  expect(ui.root.label).not.toContain('执行中尚无正文')
  expect(ui.root.label).toContain('中间样本')
  ui.calls[4].reply('最终正文读取失败', 503)
  ui.calls[5].reply('最终归档')
  await flush()
  expect(ui.root.label).not.toContain('中间样本')
  expect(ui.root.label).toContain('最终正文读取失败')
  expect(ui.root.label).toContain('最终归档')
  expect(ui.calls).toHaveLength(6)
})

test('a duplicate refresh cannot supersede a running read; only the successful retry restarts previews', async () => {
  const ui = fixture(running, true)
  ui.history[0].reply(ui.response())
  ui.calls[1].reply('执行中读取错误', 500)
  await flush()
  await ui.click('刷新')
  await ui.click('刷新')
  expect(ui.history).toHaveLength(2)
  expect(ui.history[1].signal?.aborted).toBe(false)
  ui.history[1].reply(Response.json({ detail: '稍后重试' }, { status: 503 }))
  await flush()
  expect(ui.calls).toHaveLength(2)
  expect(ui.root.label).toContain('执行中读取错误')
  await ui.click('刷新')
  ui.history[2].reply(ui.response(finished))
  await flush()
  expect(ui.root.label).not.toContain('执行中读取错误')
  expect(ui.calls).toHaveLength(4)
})

test('leaving the preview tab before completion does not restart either previews or logs', async () => {
  const logs = spyOn(operationsApi, 'logs').mockResolvedValue({ items: [], page_size: 100, total: 0, page: 1 })
  const ui = fixture(running, true)
  ui.history[0].reply(ui.response())
  ui.calls[0].reply('旧的正文提示')
  await flush()
  await ui.click('刷新')
  await ui.click('关联日志')
  ui.history[1].reply(ui.response(finished))
  await flush()
  expect(logs).toHaveBeenCalledTimes(1)
  expect(ui.calls).toHaveLength(2)
  await ui.click('请求与响应')
  expect(ui.calls).toHaveLength(4)
  expect(ui.root.label).not.toContain('旧的正文提示')
})

test.each(['404', 'session', 'close', 'switch', 'clear'])('obsolete completion (%s) cannot read previews for a new owner', async change => {
  const ui = fixture(running, true)
  ui.history[0].reply(ui.response())
  await flush()
  await ui.click('刷新')
  if (change === 'session') setToken(getToken())
  if (change === 'close') ui.unmount()
  if (change === 'switch') {
    ui.props.requestId = 'B'
    await nextTick()
    ui.history[2].reply(ui.response(finished))
  }
  if (change === 'clear') {
    const reset = ui.clear()
    ui.history[2].reply(Response.json({ removed: 1 }))
    expect(await reset).toBe(true)
    ui.history[3].reply(ui.response(finished))
  }
  ui.history[1].reply(change === '404' ? Response.json({ detail: '不存在' }, { status: 404 }) : ui.response(finished))
  ui.calls[0].reply('上一代提示')
  ui.calls[1].reply('上一代错误', 500)
  await flush()
  expect(ui.calls).toHaveLength(['switch', 'clear'].includes(change) ? 4 : 2)
  expect(ui.root.label).not.toContain('上一代')
})

function expectRefreshState(ui: ReturnType<typeof fixture>, button: Node, busy: boolean, label = '刷新') {
  expect(ui.button(label) === button).toBe(true)
  // Re-inserting even an ancestor of the same button blurs it in Chromium.
  for (let node: Node | null = button; node; node = node.parent) expect(node.moved).toBe(false)
  // Button's native disabled and loading props both remove the tab stop.
  expect(button.props.disabled || button.props.loading).toBeFalsy()
  expect(button.props['aria-disabled']).toBe(busy)
  expect(button.props['aria-busy']).toBe(busy)
}

test('a null initial detail offers retry, and a 404 after recovery still clears the record', async () => {
  const ui = fixture(finished, true, createPinia(), 'req_A', 'overview')
  ui.history[0].reply(Response.json(null))
  await flush()
  expect(ui.root.label).toContain('请求详情数据不完整')
  expect(ui.root.label).not.toContain('上次读取')
  const button = ui.button('重试')!
  await ui.click('重试')
  ui.history[1].reply(ui.response())
  await flush()
  expectRefreshState(ui, button, false)
  await ui.click('刷新')
  ui.history[2].reply(new Response(null, { status: 204 }))
  await flush()
  expectRefreshState(ui, button, false)
  expect(ui.root.label).toContain('上次读取')
  expect(ui.button('导出记录')).toBeDefined()
  await ui.click('刷新')
  ui.history[3].reply(Response.json({ detail: '已删除' }, { status: 404 }))
  await flush()
  expectRefreshState(ui, button, false, '重试')
  expect(ui.root.label).toContain('已删除')
  expect(ui.root.label).not.toContain('上次读取')
  expect(ui.button('导出记录')).toBeUndefined()
  expect(ui.recordReads()).toBe(4)
})

test('incomplete success cannot finish a running request or restart its independent previews', async () => {
  const ui = fixture(running, true)
  ui.history[0].reply(ui.response())
  ui.calls[0].reply('正文加载失败', 503)
  await flush()
  await ui.click('刷新')
  ui.history[1].reply(Response.json({ ...await ui.response(finished).json(), attempts: null }))
  await flush()
  expect(ui.root.label).toContain('上次读取')
  expect(ui.root.label).toContain('执行中')
  expect(ui.root.label).toContain('正文加载失败')
  expect(ui.calls).toHaveLength(2)
  await ui.click('刷新')
  ui.history[2].reply(ui.response(finished))
  await flush()
  expect(ui.calls).toHaveLength(4)
  expect(ui.root.label).not.toContain('上次读取')
  expect(ui.root.label).not.toContain('正文加载失败')
  expect(ui.root.label).toContain('成功')
})

test.each([404, 503])('retry keeps its tab stop through a %i and a successful read', async status => {
  const ui = fixture(finished, true)
  if (status === 404) {
    ui.history[0].reply(ui.response())
    await flush()
    await ui.click('刷新')
  }
  const refresh = ui.button('刷新')
  ui.history.at(-1)!.reply(Response.json({ detail: '不可用' }, { status }))
  await flush()
  const retry = ui.button('重试')!
  if (status === 404) expect(retry === refresh).toBe(true)
  expectRefreshState(ui, retry, false, '重试')
  expect(ui.button('导出记录')).toBeUndefined()
  const count = ui.history.length
  await ui.click('重试')
  expectRefreshState(ui, retry, true, '重试')
  await ui.click('重试')
  expect(ui.history).toHaveLength(count + 1)
  expect(ui.calls).toHaveLength(4)
  ui.history[count].reply(ui.response())
  await flush()
  expectRefreshState(ui, retry, false)
  expect(ui.button('导出记录')).toBeDefined()
})

test.each(['overview', 'logs', 'payload'])('refresh stays focusable and guards both reads until detail settles: %s', async tab => {
  const logs = spyOn(operationsApi, 'logs').mockResolvedValue({ page: 1, page_size: 100, items: [], total: 0 })
  const ui = fixture(finished, true, createPinia(), 'req_A', tab)
  ui.history[0].reply(ui.response())
  ui.calls.forEach(call => call.reply())
  await flush()
  const button = ui.button('刷新')!
  expectRefreshState(ui, button, false)
  // The second activation can precede the DOM update.
  await Promise.all([ui.click('刷新'), ui.click('刷新')])
  expectRefreshState(ui, button, true)
  ui.calls.slice(2).forEach(call => call.reply())
  await flush()
  await ui.click('刷新')
  expect(ui.history).toHaveLength(2)
  expect(logs).toHaveBeenCalledTimes(tab === 'logs' ? 2 : 0)
  expect(ui.calls).toHaveLength(tab === 'payload' ? 4 : 0)
  ui.history[1].reply(Response.json({ detail: '暂时不可用' }, { status: 503 }))
  await flush()
  expectRefreshState(ui, button, false)
  expect(ui.root.label).toContain('暂时不可用')
  await ui.click('刷新')
  expect(ui.history).toHaveLength(3)
  ui.history[2].reply(ui.response())
  await flush()
  expectRefreshState(ui, button, false)
  expect(ui.root.label).not.toContain('暂时不可用')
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
      const ui = fixture(record, true)
      ui.history[0].reply(ui.response())
      await tick(0)
      const button = ui.button('刷新')!
      expectRefreshState(ui, button, false)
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
      expectRefreshState(ui, button, true)
      await ui.click('刷新')
      expect(ui.recordReads()).toBe(2)
      expect(ui.history[1].signal?.aborted).toBe(false)
      ui.history[1].reply(ui.response())
      await tick(0)
      expectRefreshState(ui, button, false)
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

test.each(['visible snapshot', 'late snapshot'])('successful clear drops a %s and waits for authoritative detail before reading tabs', async (mode) => {
  const ui = fixture(finished, true)
  const clearing = ui.clear()
  if (mode === 'visible snapshot') ui.history[0].reply(ui.response())
  ui.calls[0].reply('客户端预览会被清除')
  await flush()
  if (mode === 'visible snapshot') expect(ui.root.label).toContain('客户端预览会被清除')
  expect(ui.history.map(call => call.method)).toEqual(['GET', 'DELETE'])
  ui.history[1].reply(Response.json({ removed: 1 }))
  expect(await clearing).toBe(true)
  await flush()
  expect(ui.history.map(call => call.method)).toEqual(['GET', 'DELETE', 'GET'])
  expect(ui.root.label).not.toContain('客户端预览会被清除')
  expect(ui.root.label).toContain('正在加载调用详情')
  expect(ui.calls[1].signal?.aborted).toBe(true)
  if (mode === 'late snapshot') {
    expect(ui.history[0].signal?.aborted).toBe(true)
    ui.history[0].reply(ui.response())
  }
  ui.calls[1].reply('迟到的旧快照')
  ui.history[2].reply(Response.json({ detail: '请求不存在' }, { status: 404 }))
  await flush()
  expect(ui.root.label).toContain('请求不存在')
  expect(ui.root.label).not.toContain('迟到的旧快照')
  expect(ui.calls).toHaveLength(2)
})

test('failed clear preserves the snapshot; successful clear rereads a surviving active request and its current tab', async () => {
  const ui = fixture(finished, true)
  ui.history[0].reply(ui.response(running))
  ui.calls[0].reply('旧的在途预览')
  ui.calls[1].reply('旧的在途归档')
  await flush()
  const failed = ui.clear()
  ui.history[1].reply(Response.json({ detail: '未清空' }, { status: 503 }))
  await expect(failed).rejects.toThrow('未清空')
  expect(ui.root.label).toContain('旧的在途预览')
  expect(ui.history).toHaveLength(2)

  const succeeded = ui.clear()
  ui.history[2].reply(Response.json({ removed: 1 }))
  expect(await succeeded).toBe(true)
  await flush()
  expect(ui.root.label).not.toContain('旧的在途预览')
  expect(ui.calls).toHaveLength(2)
  ui.history[3].reply(ui.response(running))
  await flush()
  expect(ui.calls).toHaveLength(4)
  ui.calls[2].reply('更新后的在途预览')
  ui.calls[3].reply('更新后的在途归档')
  await flush()
  expect(ui.root.label).toContain('更新后的在途预览')
  expect(ui.root.label).toContain('更新后的在途归档')

  // A regular refresh starts both reads. Finishing the detail last does not
  // open another pair: this is still the same request and the same tab.
  await ui.click('刷新')
  expect(ui.history).toHaveLength(5)
  expect(ui.calls).toHaveLength(6)
  ui.calls[4].reply('刷新后的在途预览')
  ui.calls[5].reply('刷新后的在途归档')
  await flush()
  ui.history[4].reply(ui.response(running))
  await flush()
  expect(ui.root.label).toContain('刷新后的在途预览')
  expect(ui.calls).toHaveLength(6)
})

function logResult(page: number, total: number, request_id = 'req_A') {
  const length = Math.min(100, Math.max(0, total - (page - 1) * 100))
  const items = Array.from({ length }, (_, i) => ({
    ts: '', ts_ms: i, level: 'INFO', message: String(i), name: 'fixture', request_id, category: 'model' as const,
  }))
  return { page, page_size: 100, total, items }
}

function logReader(total: number) {
  return async (params: URLSearchParams) => logResult(Number(params.get('page')), total, params.get('request_id')!)
}

test('unknown logs never claim zero; a valid empty page clears the error and record changes reset the count', async () => {
  const read = spyOn(operationsApi, 'logs').mockResolvedValue({ ...logResult(1, 0), total: 1 })
  const ui = fixture(finished, false, createPinia(), 'req_A', 'logs')
  await flush()
  expect(ui.root.label).toContain('关联日志数据不完整')
  expect(ui.root.label).not.toContain('暂无关联日志')
  expect(ui.root.label).not.toContain(' · 1 条')
  expect(ui.button('下一页')).toBeUndefined()
  read.mockResolvedValueOnce(logResult(1, 0))
  await ui.click('刷新')
  await flush()
  expect(ui.root.label).toContain('暂无关联日志')
  expect(ui.root.label).toContain(' · 0 条')
  await ui.click('刷新')
  await flush()
  expect(ui.root.label).toContain('仍显示上次读取')
  expect(ui.root.label).not.toContain('暂无关联日志')
  ui.props.requestId = 'req_B'
  await flush()
  expect(ui.root.label).not.toContain('仍显示上次读取')
  expect(ui.root.label).not.toContain(' · 0 条')
  expect(read).toHaveBeenCalledTimes(4)
})

test('while turning logs, repeated refresh does not abort or duplicate the scan; a failed turn is retryable', async () => {
  const read = spyOn(operationsApi, 'logs').mockImplementation(logReader(101))
  const ui = fixture(finished, false, createPinia(), 'req_A', 'logs')
  await flush()
  const pane = logPane(ui)
  pane.scrollTop = 640
  const next = ui.button('下一页')!
  let release!: () => void
  read.mockImplementationOnce(() => new Promise(resolve => {
    release = () => resolve({ ...logResult(2, 101), items: [] })
  }))
  await ui.click('下一页')
  for (const label of ['下一页', '刷新', '刷新']) { await ui.click(label); await flush() }
  expect(next.props['aria-disabled']).toBe(true)
  expect(pane.props['aria-busy']).toBe(true)
  expect(read.mock.calls[1][1]?.aborted).toBe(false)
  expect(read).toHaveBeenCalledTimes(2)
  expect(ui.recordReads()).toBe(3)
  release()
  await flush()
  expect(ui.root.label).toContain('仍显示上次读取的第 1 页')
  expect(ui.button('下一页')).toBe(next)
  expect(next.props['aria-disabled']).toBe(false)
  expect(pane.scrollTop).toBe(640)
  await ui.click('刷新')
  await flush()
  expect(ui.root.label).toContain('第 2 / 2 页')
  expect(ui.root.label).not.toContain('仍显示上次读取')
  expect(pane.scrollTop).toBe(0)
  await ui.click('下一页')
  expect(read.mock.calls.map(([params]) => params.get('page'))).toEqual(['1', '2', '2'])
})

test('tab clicks update the controlled selection; only a new log page resets its scroll', async () => {
  const logs = spyOn(operationsApi, 'logs').mockImplementation(logReader(212))
  const ui = fixture()
  await flush()
  await ui.click('关联日志')
  await flush()
  expect(ui.props.tab).toBe('logs')
  expect(logs).toHaveBeenCalledTimes(1)
  const region = ui.root.descendants.find(n => n.props['aria-label'] === '关联日志内容')!
  const scroller = Object.assign(region, { scrollTop: 500 })
  await ui.click('刷新')
  await flush()
  expect(scroller.scrollTop).toBe(500)
  logs.mockRejectedValueOnce(new Error('retry'))
  await ui.click('下一页')
  await flush()
  expect(ui.root.label).toContain('retry')
  expect(scroller.scrollTop).toBe(500)
  await ui.click('下一页')
  await flush()
  expect(ui.root.label).toContain('第 2 / 3 页')
  expect(scroller.scrollTop).toBe(0)
  ui.props.tab = 'invalid'
  await nextTick()
  expect(ui.root.label).toContain('客户端模型 → 实际模型')
})

function logPane(ui: ReturnType<typeof fixture>) {
  return ui.root.descendants.find(n => n.props['aria-label'] === '关联日志内容')! as Node & { scrollTop: number }
}

test.each([1, 2])('a return to tab page %i restores once, before slow refresh, without stealing subsequent scroll', async page => {
  const read = spyOn(operationsApi, 'logs').mockImplementation(logReader(204))
  const ui = fixture(finished, false, createPinia(), 'req_A', 'logs')
  await flush()
  if (page === 2) { await ui.click('下一页'); await flush() }
  const old = logPane(ui)
  old.scrollTop = 680
  await ui.click('执行过程')
  let release!: () => void
  read.mockImplementationOnce(() => new Promise(resolve => {
    release = () => resolve(logResult(page, 205))
  }))
  await ui.click('关联日志')
  const pane = logPane(ui)
  expect(pane).not.toBe(old)
  expect(pane.scrollTop).toBe(680)
  pane.scrollTop = 437
  release()
  await flush()
  expect(pane.scrollTop).toBe(437)
  expect(read.mock.calls.map(([params]) => params.get('page'))).toEqual(page === 1 ? ['1', '1'] : ['1', '2', '2'])
})

test.each(['first', 'logs', 'detail', 'rotate', 'error', 'change', 'clear', 'empty'])(
  'the log visit owns the next page, not the placeholder or a later refresh: %s', async kind => {
    const read = spyOn(operationsApi, 'logs').mockImplementation(logReader(210))
    const ui = fixture(finished, true, createPinia(), 'req_A', 'timeline')
    ui.props.logVisit = { page: kind === 'first' ? 1 : 2, top: 680 }
    await nextTick()
    expect(read).not.toHaveBeenCalled()
    if (kind === 'detail') { ui.history[0].reply(ui.response()); await flush() }
    if (kind === 'rotate') read.mockResolvedValueOnce({ page: 2, items: [], page_size: 100, total: 64 })
    if (kind === 'empty') read.mockResolvedValueOnce({ page: 2, items: [], page_size: 100, total: 0 })
    if (kind === 'error') read.mockRejectedValueOnce(new Error('offline'))
    if (kind === 'change') ui.props.requestId = 'req_B'
    ui.props.tab = 'logs'
    await flush()
    if (kind !== 'detail') { ui.history.at(-1)!.reply(ui.response()); await flush() }
    if (kind === 'error') {
      expect(ui.root.label).toContain('offline')
      await ui.click('刷新')
      ui.history.at(-1)!.reply(ui.response())
      await flush()
    }
    const pages = () => read.mock.calls.map(([params]) => params.get('page'))
    const target = kind === 'first' || kind === 'change' ? '1' : '2'
    expect(pages()).toEqual(kind === 'rotate' ? ['2', '1'] : kind === 'error' ? ['2', '2'] : [target])
    const reset = ['rotate', 'empty', 'change'].includes(kind)
    expect(logPane(ui).scrollTop ?? 0).toBe(reset ? 0 : 680)
    if (kind === 'clear') {
      const clearing = ui.clear()
      ui.history.at(-1)!.reply(Response.json({ removed: 1 }))
      await clearing
      ui.history.at(-1)!.reply(ui.response())
      await flush()
      expect(pages()).toEqual(['2', '1'])
      expect(logPane(ui).scrollTop ?? 0).toBe(0)
    }
    if (kind === 'empty') {
      await ui.click('刷新')
      ui.history.at(-1)!.reply(ui.response())
      await flush()
      expect(pages()).toEqual(['2', '1'])
      expect(logPane(ui).scrollTop ?? 0).toBe(0)
    }
  })

test('same id, tab and URL in a different entry cancel the outgoing page, not the detail or new scroll', async () => {
  const read = spyOn(operationsApi, 'logs').mockImplementation(logReader(247))
  const ui = fixture(finished, false, createPinia(), 'req_A', 'logs')
  await flush()
  let release!: () => void
  read.mockImplementationOnce(() => new Promise(resolve => {
    release = () => resolve({ page: 2, items: [], page_size: 100, total: 11 })
  }))
  await ui.click('下一页')
  ui.props.logVisit = { page: 3, top: 202 }
  await flush()
  expect(read.mock.calls[1][1]?.aborted).toBe(true)
  expect(logPane(ui).scrollTop).toBe(202)
  logPane(ui).scrollTop = 430
  release()
  await flush()
  expect(logPane(ui).scrollTop).toBe(430)
  ui.props.logVisit = { page: 3, top: 730 }
  await flush()
  expect(logPane(ui).scrollTop).toBe(730)
  expect(read.mock.calls.map(([params]) => params.get('page'))).toEqual(['1', '2', '3', '3'])
  expect(ui.recordReads()).toBe(1)
})

const client = '下载客户端请求'

const upstream = '下载快照'

function previewText(ui: ReturnType<typeof fixture>) {
  return ui.root.descendants.filter(node => node.tag === 'pre').map(node => node.label)
}

test.each(['current', 'legacy'])('%s preview formats each JSON input once across sibling reads and busy states', async mode => {
  const pinia = createPinia()
  useAuthStore(pinia).state = 'verified'
  const headers = [['Example', 'one'], ['Example', 'two']]
  const legacy = { message: 'one\ntwo' }
  const payload = mode === 'legacy' ? { body: legacy }
    : { client_request: { headers, body: '  raw\n', body_bytes: 6, complete: true } }
  const wire = { rows: Array(128).fill('test') }
  const ui = fixture(finished, false, pinia)
  const formatted = spyOn(JSON, 'stringify')
  const indents = () => formatted.mock.calls.flatMap(([, , space]) => space ? [space] : []).sort()
  ui.calls[1].respond(Response.json({
    upstream: { headers: { Example: 'synthetic' }, wire_body: wire, body_bytes: 42 },
    response: { body: 'sample' },
  }))
  await flush()
  expect(indents()).toEqual([1, 2, 2])
  ui.calls[0].respond(Response.json({ available: true, payload: { ...payload, response_body: ['text'] } }))
  await flush()
  const before = previewText(ui)
  expect(indents()).toEqual([1, 2, 2, 2, 2])
  await ui.click(upstream)
  expect(ui.button(upstream)?.props.loading).toBe(true)
  ui.calls[2].reply('busy', 429)
  await flush()
  expect(ui.button(upstream)?.props.loading).toBe(false)
  expect(indents()).toEqual([1, 2, 2, 2, 2])
  expect(previewText(ui)).toEqual(before)
  expect(before).toEqual([
    ...(mode === 'legacy' ? [JSON.stringify(legacy, null, 2)] : [JSON.stringify(headers, null, 2), '  raw\n']),
    '{\n  "Example": "synthetic"\n}', JSON.stringify(wire, null, 1), 'sample', '[\n  "text"\n]', '{}',
  ])
})

test.each([
  [null, 'null', '未采集或已省略'],
  [undefined, '', '未采集或已省略'],
  [false, 'false', 'false'],
  [0, '0', '0'],
  ['', '""', '""'],
  ['<b>字</b>', '"<b>字</b>"', '"<b>字</b>"'],
] as const)('changed previews distinguish JSON %p from an omitted response', async (value, literal, response) => {
  const ui = fixture()
  const payload = (body: unknown) => Response.json({ available: true, payload: { body, response_body: body } })
  const snapshot = (wire_body: unknown) => Response.json({ upstream: { headers: {}, body_bytes: 1, wire_body } })
  ui.calls[0].respond(payload('old'))
  ui.calls[1].respond(snapshot('older'))
  await flush()
  await ui.click('刷新')
  ui.calls[2].respond(payload(value))
  await flush()
  expect(previewText(ui)).toEqual([literal, '{}', '"older"', '（空）', response, '{}'])
  ui.calls[3].respond(snapshot(value))
  await flush()
  expect(previewText(ui)).toEqual([literal, '{}', literal, '（空）', response, '{}'])
})

test('wire preview keeps large integers unquoted and leaves strings and ordinary values alone', async () => {
  const ui = fixture()
  const wire = '[{"ids":[9007199254740993,-9007199254740995,"9007199254740993"],"n":1.2300e-2}]'
  ui.calls[0].respond(Response.json({ payload: { client_request: { body: wire, body_bytes: wire.length } } }))
  ui.calls[1].respond(new Response(`{"upstream":{"headers":{},"body_bytes":42,"wire_body":${wire}}}`))
  await flush()
  expect(previewText(ui)).toContain(wire)
  expect(previewText(ui)).toContain(`[
 {
  "ids": [
   9007199254740993,
   -9007199254740995,
   "9007199254740993"
  ],
  "n": 0.0123
 }
]`)
})

test.each([
  ['dense', `[${'1,'.repeat(33000)}9007199254740993]`],
  ['deep', `${'['.repeat(9500)}9007199254740993${']'.repeat(9500)}`],
])('%s wire snapshots offer the original download instead of a rounded ID', async (_, wire) => {
  const ui = fixture()
  ui.calls[0].reply()
  ui.calls[1].respond(new Response(`{"upstream":{"headers":{},"body_bytes":${wire.length},"wire_body":${wire}}}`))
  await flush()
  expect(ui.root.label).toContain('请点击「下载快照」查看原文')
  expect(ui.root.label).not.toContain('9007199254740992')
  expect(ui.button(upstream)).toBeDefined()
})

test('switching tabs or records unmounts previews and ignores late replacements', async () => {
  const ui = fixture()
  const snapshot = (id: string) => Response.json({ upstream: { headers: {}, body_bytes: 1, wire_body: { id } } })
  ui.calls[0].reply()
  ui.calls[1].respond(snapshot('old'))
  await flush()
  expect(previewText(ui)).toContain('{\n "id": "old"\n}')
  await ui.click('调用概览')
  expect(previewText(ui)).toEqual([])
  await ui.click('请求与响应')
  ui.props.requestId = 'B'
  await flush()
  expect(previewText(ui)).toEqual(['{}'])
  ui.calls[5].respond(snapshot('new'))
  ui.calls[3].respond(snapshot('stale'))
  await flush()
  expect(previewText(ui)).toEqual(['{}', '{\n "id": "new"\n}', '（空）', '{}'])
})

async function previews(pinia: ReturnType<typeof createPinia>, id = 'req_A') {
  const ui = fixture(finished, false, pinia, id)
  ui.calls[0].respond(Response.json({ payload: { client_request: { body_bytes: 0, complete: true } } }))
  ui.calls[1].respond(Response.json({ upstream: { headers: {}, body_bytes: 0 } }))
  await flush()
  return ui
}
function attachment(name: string) {
  return Response.json({}, { headers: { 'Content-Disposition': `attachment; filename="${name}"` } })
}

test('each requested file survives remount once; one completion does not enable its sibling', async () => {
  const pinia = createPinia()
  useAuthStore(pinia).state = 'verified'
  const save = spyOn(files, 'downloadBlob').mockImplementation(() => {})
  const first = await previews(pinia)
  await first.click(client)
  await first.click(upstream)
  first.unmount()
  const next = await previews(pinia)
  const busy = () => [client, upstream].map(label => next.button(label)?.props.loading)
  expect(busy()).toEqual([true, true])
  await next.click(client)
  await next.click(upstream)
  expect(next.calls).toHaveLength(2)
  expect(first.calls.slice(2).map(c => [c.url.pathname + c.url.search, c.signal?.aborted])).toEqual([
    ['/api/requests/req_A/payload?download=true', false],
    ['/api/requests/req_A/upstream?download=1', false],
  ])
  first.calls[3].respond(attachment('req_A.upstream.ok.json'))
  await flush()
  expect(busy()).toEqual([true, false])
  first.calls[2].respond(attachment('req_A.client.json'))
  await flush()
  expect(busy()).toEqual([false, false])
  expect(save.mock.calls.map(call => call[1])).toEqual(['req_A.upstream.json', 'req_A.client.json'])
})

test('a different detail shows the occupied action without renaming the first file', async () => {
  const pinia = createPinia()
  useAuthStore(pinia).state = 'open'
  const save = spyOn(files, 'downloadBlob').mockImplementation(() => {})
  const first = await previews(pinia)
  await first.click(client)
  first.unmount()
  const second = await previews(pinia, 'req_B')
  expect(second.button('其他记录下载中')?.props.disabled).toBe(true)
  await second.click(upstream)
  first.calls[2].respond(attachment('req_A.client.json'))
  second.calls[2].respond(attachment('req_B.upstream.json'))
  await flush()
  expect(save.mock.calls.map(call => call[1]).sort()).toEqual(['req_A.client.json', 'req_B.upstream.json'])
  expect(second.button(client)?.props.disabled).toBe(false)
})

test.each(['logout', 'token', 'unavailable'])('a session change (%s) aborts both files before new reads', async change => {
  const pinia = createPinia()
  const auth = useAuthStore(pinia)
  auth.state = 'verified'
  const save = spyOn(files, 'downloadBlob').mockImplementation(() => {})
  const first = await previews(pinia)
  await first.click(client)
  await first.click(upstream)
  first.unmount()
  if (change === 'logout') auth.logout()
  else if (change === 'token') auth.token = 'next-session'
  else auth.state = 'unavailable'
  expect(first.calls.slice(2).map(c => c.signal?.aborted)).toEqual([true, true])
  auth.state = 'verified'
  const next = await previews(pinia)
  await next.click(client)
  await next.click(upstream)
  first.calls[2].respond(attachment('req_A.client.json'))
  first.calls[3].reply('stale', 503)
  await flush()
  expect(save).not.toHaveBeenCalled()
  expect(useToastStore(pinia).toasts).toHaveLength(0)
  for (const label of [client, upstream]) expect(next.button(label)?.props.loading).toBe(true)
  next.calls[2].respond(attachment('req_A.client.json'))
  next.calls[3].respond(attachment('req_A.upstream.json'))
  await flush()
  expect(save).toHaveBeenCalledTimes(2)
})

test('a new generation with the same token drops both ready files and late errors', async () => {
  const pinia = createPinia()
  useAuthStore(pinia).state = 'verified'
  const save = spyOn(files, 'downloadBlob').mockImplementation(() => {})
  const ui = await previews(pinia)
  await ui.click(client)
  await ui.click(upstream)
  // No reactive auth change or abort. Only the generation distinguishes these receipts.
  setToken(getToken())
  ui.calls[2].respond(attachment('req_A.client.json'))
  ui.calls[3].reply('old session', 503)
  await flush()
  expect(save).not.toHaveBeenCalled()
  expect(useToastStore(pinia).toasts).toHaveLength(0)
  for (const label of [client, upstream]) expect(ui.button(label)?.props.loading).toBe(false)
})

test.each([client, upstream])('%s: a failed download neither replaces a preview error nor blocks retry', async label => {
  const pinia = createPinia()
  useAuthStore(pinia).state = 'verified'
  const save = spyOn(files, 'downloadBlob').mockImplementation(() => {})
  const ui = await previews(pinia)
  await ui.click('刷新')
  ui.calls[2].reply('client preview failed', 503)
  ui.calls[3].reply('snapshot preview failed', 503)
  await flush()
  await ui.click(label)
  ui.calls[4].reply('please retry', 429)
  await flush()
  expect(useToastStore(pinia).toasts.at(-1)?.message).toContain('please retry')
  expect(ui.root.label).toContain('client preview failed')
  expect(ui.root.label).toContain('snapshot preview failed')
  expect(ui.button(label)?.props.loading).toBe(false)
  await ui.click(label)
  const filename = label === client ? 'req_A.client.json' : 'req_A.upstream.json'
  ui.calls[5].respond(attachment(filename))
  await flush()
  expect(save.mock.calls.map(call => call[1])).toEqual([filename])
})

test.each(['direct', 'refresh'])('%s logs and detail stay parallel and reconcile an early empty running page only once', async entry => {
  const logs = spyOn(operationsApi, 'logs').mockResolvedValue({
    page: 1, page_size: 100, items: [], total: 0, sampled_running: true,
  })
  const ui = fixture(finished, true, createPinia(), 'req_A', 'logs')
  expect(logs).toHaveBeenCalledTimes(1)
  expect(ui.history).toHaveLength(1)
  if (entry === 'refresh') {
    ui.history[0].reply(ui.response(running))
    await flush()
    expect(ui.root.label).toContain('执行中')
    await ui.click('刷新')
    expect(logs).toHaveBeenCalledTimes(2)
  }
  await flush()
  logs.mockRejectedValueOnce(new Error('核对失败'))
  ui.history.at(-1)!.reply(ui.response({ ...finished, delivery_state: 'awaiting_delivery', status_code: 0 }))
  await flush()
  expect(ui.root.label).toContain('等待交付')
  expect(ui.root.label).toContain('核对失败')
  expect(ui.root.label).not.toContain('暂无关联日志')
  expect(logs).toHaveBeenCalledTimes(ui.history.length + 1)
  expect(ui.calls).toHaveLength(0)
  expect(logs.mock.calls.at(-1)![0].get('with_running')).toBe('true')
  logs.mockResolvedValue({ page: 1, page_size: 100, items: [], total: 0 })
  await ui.click('刷新')
  ui.history.at(-1)!.reply(ui.response())
  await flush()
  expect(ui.root.label).not.toContain('核对失败')
  expect(ui.root.label).toContain('暂无关联日志')
  expect(logs).toHaveBeenCalledTimes(ui.history.length + 1)
})

test('a different hidden log visit does not refetch the visible previews', async () => {
  const read = spyOn(operationsApi, 'logs').mockImplementation(logReader(250))
  const ui = fixture()
  ui.calls.forEach(call => call.reply())
  await flush()
  ui.props.logVisit = { page: 3, top: 273 }
  await flush()
  expect(read).not.toHaveBeenCalled()
  expect(ui.calls).toHaveLength(2)
  await ui.click('关联日志')
  await flush()
  expect(read.mock.calls.map(([params]) => params.get('page'))).toEqual(['3'])
  expect(logPane(ui).scrollTop).toBe(273)
})

function previewControls(ui: ReturnType<typeof fixture>) {
  const nodes = ui.root.descendants
  const boxes = nodes.filter(node => node.tag === 'details') as (Node & { open: boolean })[]
  const panes = nodes.filter(node => node.tag === 'pre') as (Node & { scrollTop: number })[]
  return {
    boxes, panes,
    position: () => ({ open: boxes.map(box => !!box.open), tops: panes.map(pane => pane.scrollTop ?? 0) }),
  }
}

function samples(ui: ReturnType<typeof fixture>, legacy = false) {
  const body = legacy ? { body: ['legacy'] } : {
    client_request: { headers: [['Example', 'one']], body: 'client', body_bytes: 6, complete: true },
  }
  ui.calls.at(-2)!.respond(Response.json({ available: true, payload: { ...body, response_body: ['returned'] } }))
  ui.calls.at(-1)!.respond(Response.json({
    available: true, upstream: { headers: { Example: 'two' }, wire_body: ['wire'], body_bytes: 12 },
    response: { body: 'sample' },
  }))
}

test.each(['current', 'legacy'])('tab return restores independent %s preview panes once, before either refresh', async mode => {
  const ui = fixture()
  samples(ui, mode === 'legacy')
  await flush()
  const original = previewControls(ui)
  original.boxes.forEach(box => { box.open = true })
  original.panes.slice(0, -1).forEach((pane, i) => { pane.scrollTop = (i + 1) * 61 })
  const expected = original.position()
  await ui.click('执行过程')
  expect(previewText(ui)).toEqual([])
  await ui.click('调用概览')
  await ui.click('请求与响应')
  const back = previewControls(ui)
  expect(back.panes[0]).not.toBe(original.panes[0])
  expect(back.position()).toEqual(expected)
  back.panes[0].scrollTop = 249
  back.boxes.at(-2)!.open = false
  const changed = back.position()
  samples(ui, mode === 'legacy')
  await flush()
  expect(previewControls(ui).position()).toEqual(changed)
  expect(ui.calls).toHaveLength(4)
  expect(ui.recordReads()).toBe(1)
})

test.each(['client', 'snapshot', 'usage'])('a native %s collapse drops only that section and skips hidden layout', async mode => {
  const ui = fixture()
  samples(ui)
  await flush()
  const { boxes, panes } = previewControls(ui)
  const open = ['client', 'snapshot', 'usage'].map(name => name !== mode)
  boxes.forEach((box, i) => { box.open = open[i] })
  const tops = [open[0], true, open[1], open[1], open[1], true, false].map((shown, i) => shown ? i + 101 : 0)
  panes.forEach((pane, i) => {
    if (tops[i]) pane.scrollTop = tops[i]
    else Object.defineProperty(pane, 'scrollTop', { get() { throw new Error('unexpected layout') } })
  })
  await ui.click('执行过程')
  await ui.click('请求与响应')
  expect(previewControls(ui).position()).toEqual({ open, tops })
})

test.each(['close', 'change', 'session', 'clear', 'missing', 'visit', 'reused'])(
  'a preview position belongs to a single dialog visit: %s', async mode => {
    const ui = fixture(finished, true)
    samples(ui)
    ui.history[0].reply(ui.response())
    await flush()
    const { boxes, panes } = previewControls(ui)
    boxes.forEach(box => { box.open = true })
    panes[4].scrollTop = 645
    if (mode !== 'reused') await ui.click('执行过程')
    if (mode === 'close' || mode === 'change') {
      if (mode === 'close') { ui.props.requestId = ''; await nextTick() }
      ui.props.requestId = mode === 'close' ? 'A +/汉字' : 'B'
      await nextTick()
    } else if (mode === 'session') setToken(getToken())
    else if (mode === 'clear') {
      const clearing = ui.clear()
      ui.history.at(-1)!.reply(Response.json({ removed: 1 }))
      await clearing
    } else if (mode === 'missing') {
      await ui.click('刷新')
      ui.history.at(-1)!.reply(Response.json({ detail: 'missing' }, { status: 404 }))
      await flush()
      await ui.click('重试')
    } else ui.props.logVisit = { page: 1, top: 0 }
    await nextTick()
    if (ui.history.length > 1) ui.history.at(-1)!.reply(ui.response())
    await flush()
    if (mode !== 'reused') await ui.click('请求与响应')
    if (ui.calls.length === 4) samples(ui)
    await flush()
    const current = previewControls(ui)
    expect(current.position()).toEqual({ open: [false, false, false], tops: Array(7).fill(0) })
    expect(ui.calls).toHaveLength(mode === 'session' || mode === 'reused' ? 2 : 4)
  })

test('preview errors and retries do not replay positions or reopen a native disclosure', async () => {
  const ui = fixture()
  samples(ui)
  await flush()
  const { boxes, panes } = previewControls(ui)
  boxes[1].open = true
  panes[4].scrollTop = 645
  await ui.click('执行过程')
  await ui.click('请求与响应')
  ui.calls[2].reply('body failed', 503)
  ui.calls[3].reply('snapshot failed', 503)
  await flush()
  const back = previewControls(ui)
  expect(back.boxes[1].open).toBe(true)
  expect(back.panes[4].scrollTop).toBe(645)
  expect(ui.root.label).toContain('snapshot failed')
  back.panes[4].scrollTop = 230
  back.boxes[1].open = false
  await ui.click('刷新')
  samples(ui)
  await flush()
  expect(previewControls(ui).boxes[1].open).toBe(false)
  expect(previewControls(ui).panes[4].scrollTop).toBe(230)
  expect(ui.root.label).not.toContain('snapshot failed')
})

test('no scroll handoff to a different body format or a newly available snapshot', async () => {
  const ui = fixture()
  samples(ui)
  await flush()
  const { boxes, panes } = previewControls(ui)
  boxes[1].open = true
  panes[1].scrollTop = 366
  panes[4].scrollTop = 645
  await ui.click('执行过程')
  await ui.click('请求与响应')
  expect(previewControls(ui).panes[1].scrollTop).toBe(366)
  ui.calls[2].respond(Response.json({ available: true, payload: { body: ['legacy'] } }))
  ui.calls[3].respond(Response.json({ available: false }))
  await flush()
  expect(previewControls(ui).panes[0].scrollTop ?? 0).toBe(0)
  await ui.click('刷新')
  samples(ui)
  await flush()
  expect(previewControls(ui).position()).toEqual({ open: [false, true, false], tops: Array(7).fill(0) })
})

test('only a successful matching detail can confirm a recent-calls summary on departure', async () => {
  const ui = fixture(finished, true, createPinia(), 'r1', 'overview')
  const row = { ...finished, request_id: 'r1', account_id: 'A', model: 'sample', started_at: 1, elapsed_ms: 3,
    delivery_state: 'delivered', is_stream: false, protocol: 'openai', account_name: null, first_byte_ms: 1,
    attempt_count: 1, total_tokens: 7 }
  const check = (change = {}) => ui.detail.value!.matchesRecent({ ...row, ...change })
  expect(check()).toBe(false)
  ui.history[0].reply(ui.response(row))
  await flush()
  expect(check()).toBe(true)
  for (const change of [{ request_id: 'r2' }, { started_at: 2 }, { account_id: 'B' }, { model: 'other' },
    { result: 'cancelled' }, { status_code: 504 }, { elapsed_ms: 23 }, { delivery_state: 'broken' }]) {
    expect(check(change)).toBe(false)
  }
  await ui.click('刷新')
  expect(check()).toBe(false)
  ui.history[1].reply(Response.json({ detail: 'test error' }, { status: 503 }))
  await flush()
  expect(check()).toBe(false)
})
