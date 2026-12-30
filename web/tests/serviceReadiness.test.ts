import { installGlobals } from './browserGlobals.ts'
import { expect, spyOn, test } from 'bun:test'
import { createPinia, disposePinia } from 'pinia'
import { h } from 'vue'
import { routerKey } from 'vue-router'
import { setToken, setUnauthorizedHandler } from '../src/api/client.ts'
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

function sidebar(mobile = false, open = false, onNavigate?: (name: string) => void) {
  const root = new Node('root')
  const pinia = createPinia()
  const app = renderer.createApp(Sidebar, { mobile, open, onNavigate }).use(pinia)
  const requests = { name: 'requests', path: '/requests', meta: { navigation: { group: 'observability', order: 0 } } }
  app.provide(routerKey, { getRoutes: () => onNavigate ? [requests] : [] } as never)
  app.component('RouterLink', { render: () => h('a') })
  const reads = spyOn(globalThis, 'fetch').mockRejectedValue(new Error('unexpected request'))
  const page = Object.assign(new EventTarget(), { hidden: false })
  let timer: (() => void) | undefined
  let delay: number | undefined
  const restoreGlobals = installGlobals({ document: page, window: {
    location: { protocol: 'https:', origin: 'https://console.test' },
    setTimeout(fn: () => void, ms: number) { timer = fn; delay = ms },
  } })
  let mounted = false
  function unmount() {
    if (mounted) app.unmount()
    mounted = false
  }
  return {
    root, reads, unmount, delay: () => delay,
    run() {
      if (!mounted) {
        mounted = true
        app.mount(root)
      } else {
        const tick = timer
        timer = undefined
        if (!tick) throw new Error('poll is not scheduled')
        tick()
      }
    },
    hide(hidden: boolean) {
      page.hidden = hidden
      page.dispatchEvent(new Event('visibilitychange'))
    },
    status: () => root.find('div', 'status')[0],
    paths: () => reads.mock.calls.map(([url]) => url),
    close() {
      unmount()
      disposePinia(pinia)
      reads.mockRestore()
      restoreGlobals()
    },
  }
}

// Allow the response body and Vue's queued render to finish, without running a poll timer.
const settle = () => new Promise<void>(resolve => setImmediate(resolve))

test('the drawer reports the destination before RouterLink can open the settings leave prompt', () => {
  const visits: string[] = []
  const ui = sidebar(true, true, name => visits.push(name))
  try {
    ui.reads.mockResolvedValueOnce(Response.json({ ready: true }))
    ui.run()
    const link = ui.root.find('a')[0]!
    expect(link.props.to).toBe('/requests')
    const activate = link.props.onClickCapture as (event: Event) => void
    expect(typeof activate).toBe('function')
    const event = new Event('click', { cancelable: true })
    activate(event)
    expect(visits).toEqual(['requests'])
    expect(event.defaultPrevented).toBe(false)
  } finally { ui.close() }
})

test('the protocol list distinguishes the Responses route from the base URL copied for an SDK', async () => {
  const ui = sidebar()
  const calls: string[] = []
  const undo = installGlobals({ navigator: { clipboard: { async writeText(text: string) { calls.push(text) } } } })
  try {
    ui.reads.mockResolvedValueOnce(Response.json({ ready: true }))
    ui.run()
    const button = ui.root.find('button').find(n => n.props['aria-label'] === '复制 OpenAI Responses Base URL')
    expect(button?.label).toContain('/v1/responses')
    await (button!.props.onClick as () => void)()
    expect(calls).toEqual(['https://console.test/v1'])
  } finally { ui.close(); undo() }
})

test.each([[true, false], [true, true], [false, false]])(
  'only the closing drawer shields the page under its moving inert panel (mobile=%s open=%s)', (mobile, open) => {
    const ui = sidebar(mobile, open)
    try {
      ui.reads.mockResolvedValueOnce(Response.json({ ready: true }))
      ui.run()
      const drawer = ui.root.find('aside')[0]!
      const frame = drawer.parent!
      expect(drawer.props.inert).toBe(mobile && !open)
      expect(drawer.props.role).toBe(open ? 'dialog' : undefined)
      expect(frame.props.inert).toBeUndefined()
      // Test the motion contract here; navigationResize.html checks actual hit targets.
      const classes = String(frame.props.class).split(' ')
      expect(classes).toContain('motion-reduce:transition-none')
      expect(classes).toContain('transition-[translate]')
      expect(classes.includes('max-lg:translate-x-full')).toBe(mobile && open)
      expect(classes.includes('touch-pinch-zoom')).toBe(mobile && !open)
      const downOnFrame = frame.props.onPointerdown as (event: Event) => void
      for (const target of [frame, drawer]) {
        const down = new Event('pointerdown', { cancelable: true })
        Object.defineProperties(down, { currentTarget: { value: frame }, target: { value: target } })
        downOnFrame(down)
        expect(down.defaultPrevented).toBe(target === frame)
      }
    } finally { ui.close() }
  })

test('sidebar separates local candidates from model health and clears old details on incomplete reads', async () => {
  const ui = sidebar()
  const { reads } = ui
  async function probe(data: object, status = 200) {
    reads.mockResolvedValueOnce(Response.json(data, { status }))
    if (!('ready' in data)) reads.mockResolvedValueOnce(Response.json({}))
    ui.run()
    await settle()
    return ui.status()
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
    expect(ui.paths()).toEqual([...Array(8).fill('/api/ready'), '/health'])
  } finally { ui.close() }
})

test.each(['readiness', 'fallback'])('unmount retires the pending %s even if fetch ignores abort', async phase => {
  const ui = sidebar()
  const late = Promise.withResolvers<Response>()
  try {
    if (phase === 'fallback') ui.reads.mockResolvedValueOnce(Response.json({}))
    ui.reads.mockReturnValueOnce(late.promise)
    ui.run()
    await settle()
    const before = ui.paths()
    const signal = ui.reads.mock.calls.at(-1)![1]!.signal!
    ui.unmount()
    late.resolve(Response.json({}))
    await settle()
    expect(ui.paths()).toEqual(before)
    expect(signal.aborted).toBe(true)
  } finally { ui.close() }
})

test.each([{}, { ready: true }])('a superseded session cannot publish %j or start another probe', async data => {
  setToken('')
  const ui = sidebar()
  const late = Promise.withResolvers<Response>()
  try {
    ui.reads.mockReturnValueOnce(late.promise)
    ui.run()
    setToken('') // A new generation, even if its value is the same.
    late.resolve(Response.json(data))
    await settle()
    expect(ui.status().label).toContain('健康探测中')
    ui.run()
    await settle()
    expect(ui.paths()).toEqual(['/api/ready'])
  } finally { ui.close() }
})

test('a current readiness 401 still goes to the session handler', async () => {
  const ui = sidebar()
  let handled = 0
  setUnauthorizedHandler(() => { handled++; setToken('') })
  try {
    ui.reads.mockResolvedValueOnce(Response.json({}, { status: 401 }))
    ui.run()
    await settle()
    expect(handled).toBe(1)
    expect(ui.paths()).toEqual(['/api/ready'])
  } finally {
    setUnauthorizedHandler(null)
    ui.close()
  }
})

test.each(['hidden', 'resumed'])('a %s page discards the previous poll before starting a fallback', async phase => {
  const ui = sidebar()
  const late = Promise.withResolvers<Response>()
  try {
    ui.reads.mockReturnValueOnce(late.promise).mockResolvedValueOnce(Response.json({ ready: true }))
    ui.run()
    ui.hide(true)
    if (phase === 'resumed') ui.hide(false)
    late.resolve(Response.json({}))
    await settle()
    if (phase === 'hidden') {
      expect(ui.paths()).toEqual(['/api/ready'])
      ui.hide(false)
      await settle()
    }
    expect(ui.paths()).toEqual(['/api/ready', '/api/ready'])
    expect(ui.status().label).toContain('探测通过')
  } finally { ui.close() }
})

test('during a fallback the sidebar no longer reports the previous online state', async () => {
  const ui = sidebar()
  const late = Promise.withResolvers<Response>()
  try {
    ui.reads.mockResolvedValueOnce(Response.json({ ready: true, signer_ok: true }))
      .mockResolvedValueOnce(Response.json({})).mockReturnValueOnce(late.promise)
    ui.run()
    await settle()
    expect(ui.status().label).toContain('签名正常')
    ui.run()
    await settle()
    const pending = ui.status().label
    late.reject(new Error('offline'))
    await settle()
    expect(pending.trim()).toBe('健康探测中…')
    expect(ui.status().label).toContain('网关服务离线')
  } finally { ui.close() }
})

test('a fallback from before hiding cannot publish or extend the first retry after resuming', async () => {
  const ui = sidebar()
  const late = Promise.withResolvers<Response>()
  const fresh = Promise.withResolvers<Response>()
  try {
    ui.reads.mockResolvedValueOnce(Response.json({})).mockReturnValueOnce(late.promise)
      .mockReturnValueOnce(fresh.promise).mockResolvedValueOnce(Response.json({}))
    ui.run()
    await settle()
    expect(ui.paths()).toEqual(['/api/ready', '/health'])
    ui.hide(true)
    ui.hide(false)
    late.reject(new Error('retired'))
    await settle()
    const pending = ui.status().label
    fresh.resolve(Response.json({}))
    await settle()
    expect(pending.trim()).toBe('健康探测中…')
    expect(ui.paths()).toEqual(['/api/ready', '/health', '/api/ready', '/health'])
    expect(ui.status().label).toContain('在线 · 就绪未知')
    expect(ui.delay()).toBe(30000)
  } finally { ui.close() }
})
