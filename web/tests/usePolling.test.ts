import { expect, test } from 'bun:test'
import { createRenderer } from 'vue'
import { usePolling, type PollingHandle } from '../src/composables/usePolling.ts'

// Exercise the real component lifecycle without a browser or wall-clock timers.
const renderer = createRenderer<object, object>({
  createElement: () => ({}), createText: () => ({}), createComment: () => ({}),
  insert() {}, remove() {}, patchProp() {}, setText() {}, setElementText() {},
  parentNode: () => null, nextSibling: () => null,
})

function mountPoll(fn: () => Promise<void>) {
  let handle!: PollingHandle
  const app = renderer.createApp({
    setup() {
      handle = usePolling(fn, 1000, { immediate: false })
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
