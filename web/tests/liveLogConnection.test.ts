import { afterEach, expect, jest, test } from 'bun:test'
import { createRenderer, nextTick, ref } from 'vue'
import { useLiveLogConnection } from '../src/composables/useLiveLogConnection.ts'

const renderer = createRenderer<object, object>({
  createElement: () => ({}), createText: () => ({}), createComment: () => ({}),
  insert() {}, remove() {}, patchProp() {}, setText() {}, setElementText() {},
  parentNode: () => null, nextSibling: () => null,
})

let cleanup: (() => void) | undefined
afterEach(() => { cleanup?.() })

function mount(hidden = false) {
  jest.useFakeTimers()
  const original = Object.getOwnPropertyDescriptor(globalThis, 'document')
  const doc = Object.assign(new EventTarget(), { hidden })
  Object.defineProperty(globalThis, 'document', { configurable: true, value: doc })
  const live = ref(true), archive = ref(false), level = ref('INFO'), model = ref('')
  const opens: string[][] = [], actions: string[] = []
  let gate!: ReturnType<typeof useLiveLogConnection>
  const app = renderer.createApp({
    setup() {
      gate = useLiveLogConnection({
        enabled: () => live.value && !archive.value, level, scope: [model],
        open: async () => { opens.push([level.value, model.value]) },
        close: () => { actions.push('flush/close') },
        clearScope: () => { actions.push('clear') },
        idle: () => {},
      })
      return () => null
    },
  })
  app.mount({})
  let mounted = true
  const unmount = () => { if (mounted) app.unmount(); mounted = false }
  cleanup = () => {
    unmount()
    if (original) Object.defineProperty(globalThis, 'document', original)
    else Reflect.deleteProperty(globalThis, 'document')
    jest.useRealTimers()
  }
  function visibility(value: boolean) {
    doc.hidden = value
    doc.dispatchEvent(new Event('visibilitychange'))
  }
  return { live, archive, level, model, opens, actions, gate, unmount, visibility }
}

test.each([299, 300, 301])('hidden mount and reveal at %ims open one latest snapshot', async ms => {
  const ui = mount(true)
  ui.level.value = 'WARNING'
  ui.model.value = 'a'
  await nextTick()
  jest.advanceTimersByTime(ms)
  expect(ui.opens).toEqual([])
  ui.visibility(false)
  ui.visibility(false)
  jest.advanceTimersByTime(301)
  expect(ui.opens).toEqual([['WARNING', 'a']])
  ui.visibility(true)
  void ui.gate.reconnect()
  expect(ui.opens).toHaveLength(1)
  ui.visibility(false)
  expect(ui.opens).toHaveLength(2)
})

test('visible scope and level share the last deadline but only a scope edit clears flushed rows', async () => {
  const ui = mount()
  ui.actions.length = 0
  ui.level.value = 'WARNING'
  await nextTick()
  expect(ui.actions).toEqual(['flush/close'])
  jest.advanceTimersByTime(299)
  ui.model.value = 'a'
  await nextTick()
  expect(ui.actions).toEqual(['flush/close', 'flush/close', 'clear'])
  jest.advanceTimersByTime(299)
  expect(ui.opens).toEqual([['INFO', '']])
  jest.advanceTimersByTime(1)
  expect(ui.opens).toEqual([['INFO', ''], ['WARNING', 'a']])
})

test('pause, archive and unmount supersede pending reconnects', async () => {
  const ui = mount()
  ui.level.value = 'WARNING'
  await nextTick()
  ui.visibility(true)
  ui.live.value = false
  await nextTick()
  ui.visibility(false)
  jest.advanceTimersByTime(300)
  expect(ui.opens).toHaveLength(1)
  ui.archive.value = true
  ui.live.value = true
  await nextTick()
  ui.visibility(true)
  ui.visibility(false)
  expect(ui.opens).toHaveLength(1)
  ui.archive.value = false
  await nextTick()
  expect(ui.opens).toEqual([['INFO', ''], ['WARNING', '']])
  ui.model.value = 'a'
  await nextTick()
  ui.unmount()
  ui.visibility(true)
  ui.visibility(false)
  void ui.gate.reconnect()
  jest.advanceTimersByTime(300)
  expect(ui.opens).toHaveLength(2)
})
