import { preserveGlobals } from './browserGlobals.ts'
import { expect, test, spyOn } from 'bun:test'
import { createPinia } from 'pinia'
import { h, nextTick } from 'vue'
import { Node, renderer } from './dashboardRenderer.ts'
import { systemApi } from '../src/api/system.ts'

const { default: Card } = await import('../src/components/settings/CookieKeepaliveCard.vue')
const tick = () => new Promise<void>(resolve => setImmediate(resolve))

test('slow status polls finish without cancelling each other or resetting the edited interval', async () => {
  const config = { enabled: true, interval_minutes: 15, allow_direct_rotate: false, yaml_revision: 'rev' }
  const snapshot = { config, running: false, errors: [], rows: [], ok: 0, skipped: 0, changed: 0, failed: 0 }
  const slow = Promise.withResolvers<typeof snapshot>()
  const status = spyOn(systemApi, 'getCookieKeepaliveStatus').mockResolvedValueOnce(snapshot).mockReturnValue(slow.promise)
  const cfg = spyOn(systemApi, 'getCookieKeepaliveConfig').mockResolvedValue(config)
  const restoreGlobals = preserveGlobals('window', 'document', 'Document')
  class TestDocument { hidden = false }
  Object.defineProperty(globalThis, 'Document', { configurable: true, value: TestDocument })
  let poll!: () => void
  Object.defineProperty(globalThis, 'window', { configurable: true, value: {
    setInterval: (fn: () => void) => { poll = fn; return 1 }, clearInterval() {},
  } })
  Object.defineProperty(globalThis, 'document', { configurable: true, value: new TestDocument() })
  const app = renderer.createApp({ render: () => h(Card, { visible: true }) })
  const root = new Node('main')
  try {
    app.use(createPinia()).mount(root)
    await tick()
    const input = root.find('input')[0]!
    input.value = '27'
    input.dispatchEvent(new Event('input'))
    await nextTick()
    const save = root.find('button').find(button => button.label.includes('保存并生效'))!
    expect(save.props.disabled).toBe(false)
    poll()
    poll()
    expect(status).toHaveBeenCalledTimes(2)
    expect(status.mock.calls[1]![0]!.aborted).toBe(false)
    slow.resolve(snapshot)
    await tick()
    expect(cfg).toHaveBeenCalledTimes(1)
    expect(Number(input.value)).toBe(27)
    expect(save.props.disabled).toBe(false)
  } finally {
    app.unmount()
    status.mockRestore()
    cfg.mockRestore()
    restoreGlobals()
  }
})
