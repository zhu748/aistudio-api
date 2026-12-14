import { expect, spyOn, test } from 'bun:test'
import { createRenderer } from 'vue'
import { usePolling, type PollingHandle, type PollingOptions } from '../src/composables/usePolling.ts'

// Exercise the real component lifecycle without a browser or wall-clock timers.
const renderer = createRenderer<object, object>({
  createElement: () => ({}), createText: () => ({}), createComment: () => ({}),
  insert() {}, remove() {}, patchProp() {}, setText() {}, setElementText() {},
  parentNode: () => null, nextSibling: () => null,
})

function mountPoll(fn: () => Promise<unknown>, options: PollingOptions = { immediate: false }) {
  let handle!: PollingHandle
  const app = renderer.createApp({
    setup() {
      handle = usePolling(fn, 1000, options)
      return () => null
    },
  })
  app.mount({})
  return { handle, unmount: () => app.unmount() }
}

test('only the live registration replays queued runs, even with the same callback', async () => {
  const calls: (() => void)[] = []
  const fn = () => new Promise<void>(resolve => calls.push(resolve))
  const old = mountPoll(fn)
  old.handle.run()
  old.handle.run()
  old.unmount()

  const live = mountPoll(fn)
  try {
    live.handle.pause() // Pause stops timers, not manual runs.
    live.handle.run()
    live.handle.run()
    live.handle.run()
    expect(calls).toHaveLength(2)
    calls[0]() // Old completion must not start a third call.
    await Promise.resolve()
    expect(calls).toHaveLength(2)
    calls[1]() // Live completion owes exactly one coalesced run.
    await Promise.resolve()
    expect(calls).toHaveLength(3)
    calls[2]()
    await Promise.resolve()
    expect(calls).toHaveLength(3)
  } finally {
    live.unmount()
    for (const finish of calls) finish()
  }
})

test('visibility refresh and queued manual refresh schedule only after they finish', async () => {
  const saved = ['window', 'document', 'clearTimeout'].map(
    key => [key, Object.getOwnPropertyDescriptor(globalThis, key)] as const,
  )
  const install = (key: string, value: unknown) => Object.defineProperty(globalThis, key, {
    configurable: true, writable: true, value,
  })
  const visibility = Object.assign(new EventTarget(), { hidden: false })
  const attach = spyOn(visibility, 'addEventListener')
  const detach = spyOn(visibility, 'removeEventListener')
  const timers = new Map<number, number>()
  let nextTimer = 0
  const calls: ((result: boolean) => void)[] = []
  install('window', {
    location: { protocol: 'https:' },
    setTimeout: (_: () => void, delay: number) => {
      const id = nextTimer++
      timers.set(id, delay)
      return id
    },
  })
  install('document', visibility)
  install('clearTimeout', (id: number) => timers.delete(id))
  const poll = mountPoll(() => new Promise(resolve => calls.push(resolve)), { initialDelayMs: 350 })
  try {
    const sibling = mountPoll(async () => {})
    sibling.unmount()
    expect(attach).toHaveBeenCalledTimes(1)
    expect(detach).not.toHaveBeenCalled()
    expect(calls).toHaveLength(0)
    expect([...timers.values()]).toEqual([350])
    visibility.hidden = true
    visibility.dispatchEvent(new Event('visibilitychange'))
    expect(timers.size).toBe(0)
    visibility.hidden = false
    visibility.dispatchEvent(new Event('visibilitychange'))
    expect(calls).toHaveLength(1)
    expect(timers.size).toBe(0)
    poll.handle.run()
    calls[0](false)
    await Promise.resolve()
    expect(calls).toHaveLength(2)
    expect(timers.size).toBe(0)
    calls[1](false)
    await Promise.resolve()
    expect([...timers.values()]).toEqual([1500])
    poll.handle.pause()
    expect(timers.size).toBe(0)
  } finally {
    poll.unmount()
    for (const [key, descriptor] of saved) {
      if (descriptor) Object.defineProperty(globalThis, key, descriptor)
      else Reflect.deleteProperty(globalThis, key)
    }
  }
  expect(detach).toHaveBeenCalledTimes(1)
  expect(detach.mock.calls[0]).toEqual(attach.mock.calls[0])
})
