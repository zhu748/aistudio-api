import { expect, spyOn, test } from 'bun:test'
import { createPinia, disposePinia } from 'pinia'
import { nextTick } from 'vue'
import { routerKey } from 'vue-router'
import { Node, renderer } from './dashboardRenderer.ts'

const { default: Sidebar } = await import('../src/components/layout/Sidebar.vue')
const { default: Summary } = await import('../src/components/accounts/AccountPoolSummary.vue')

test('pool overview labels the same scheduler count even when none are ready', () => {
  const root = new Node('root')
  const app = renderer.createApp(Summary, { available: true, total: 1, enabled: 1, ready: 0 })
  app.mount(root)
  try {
    expect(root.find('dt').map(node => node.label)).toEqual(['账号总数', '已启用', '调度就绪'])
    expect(root.find('dd').map(node => node.label)).toEqual(['1', '1', '0'])
  } finally { app.unmount() }
})

test('sidebar separates local candidates from model health and clears old details on incomplete reads', async () => {
  const root = new Node('root')
  const pinia = createPinia()
  const app = renderer.createApp(Sidebar, { mobile: false, open: false }).use(pinia)
  app.provide(routerKey, { getRoutes: () => [] } as never)
  app.component('RouterLink', { render: () => null })
  const saved = ['window', 'document'].map(k => [k, Object.getOwnPropertyDescriptor(globalThis, k)] as const)
  const reads = spyOn(globalThis, 'fetch').mockRejectedValue(new Error('unexpected request'))
  let timer = Promise.withResolvers<() => void>()
  Object.defineProperty(globalThis, 'document', { configurable: true, value: new EventTarget() })
  Object.defineProperty(globalThis, 'window', { configurable: true, value: {
    location: { protocol: 'https:' },
    setTimeout(fn: () => void) { timer.resolve(fn) },
  } })
  let run = () => { app.mount(root) }
  async function probe(data: object, status = 200) {
    reads.mockResolvedValueOnce(Response.json(data, { status }))
    if (!('ready' in data)) reads.mockResolvedValueOnce(Response.json({}))
    run()
    run = await timer.promise
    timer = Promise.withResolvers<() => void>()
    await nextTick()
    return root.find('div', 'status')[0]
  }
  try {
    const mixed = await probe({ ready: true, available_accounts: 2, credential_errors: 2, signer_ok: true })
    expect(mixed.label).toContain('探测通过 · 候选账号 2')
    expect(mixed.label).toContain('凭据异常 2')
    expect(mixed.props.title).toContain('模型冷却')
    expect((await probe({ ready: false, available_accounts: 0, credential_errors: 1, signer_ok: true }, 503)).label)
      .toMatch(/候选账号 0.*凭据异常 1/)
    const starting = await probe({ ready: false, available_accounts: 1, signer_ok: false, signer_starting: true }, 503)
    expect(starting.label).toContain('签名启动中')
    expect(starting.label).not.toContain('不可用')
    expect((await probe({ ready: false, signer_ok: false }, 503)).label).toContain('签名不可用')
    expect((await probe({ ready: true, enabled_accounts: 0, available_accounts: 1 })).label).toContain('独立凭据')
    const partial = await probe({ ready: true })
    expect(partial.label.trim()).toBe('探测通过')
    expect(partial.props.title).not.toMatch(/undefined|签名不可用/)
    const malformed = await probe({ ready: false, available_accounts: -1, signer_ok: 'false' }, 503)
    expect(malformed.label.trim()).toBe('探测未通过')
    expect(malformed.props.title).not.toMatch(/-1|签名正常/)
    const fallback = await probe({}, 503)
    expect(fallback.label).toContain('就绪未知')
    expect(fallback.props.title).toBeUndefined()
    expect(reads.mock.calls.map(([url]) => url)).toEqual([...Array(8).fill('/api/ready'), '/health'])
  } finally {
    app.unmount()
    disposePinia(pinia)
    reads.mockRestore()
    for (const [key, old] of saved) {
      if (old) Object.defineProperty(globalThis, key, old)
      else Reflect.deleteProperty(globalThis, key)
    }
  }
})
