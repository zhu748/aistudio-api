import { installGlobals } from './browserGlobals.ts'
import { headlessRenderer as renderer } from './headlessRenderer.ts'
import { expect, spyOn, test } from 'bun:test'
import { usePolling, type PollingOptions } from '../src/composables/usePolling.ts'

// Exercise the real component lifecycle without a browser or wall-clock timers.

function mountPoll(fn: () => Promise<unknown>, options?: PollingOptions) {
  const app = renderer.createApp({
    setup() {
      usePolling(fn, 1000, options)
      return () => null
    },
  })
  app.mount({})
  return () => app.unmount()
}

function clock(protocol = 'https:') {
  const visibility = Object.assign(new EventTarget(), { hidden: false })
  const attach = spyOn(visibility, 'addEventListener')
  const detach = spyOn(visibility, 'removeEventListener')
  const timers = new Map<number, { fn: () => void; delay: number }>()
  let nextTimer = 0
  const restore = installGlobals({
    window: {
      location: { protocol },
      setTimeout: (fn: () => void, delay: number) => {
        const id = nextTimer++
        timers.set(id, { fn, delay })
        return id
      },
    },
    document: visibility,
    clearTimeout: (id: number) => timers.delete(id),
  })
  return {
    attach, detach,
    delays: () => Array.from(timers.values(), t => t.delay),
    hide(hidden: boolean) {
      visibility.hidden = hidden
      visibility.dispatchEvent(new Event('visibilitychange'))
    },
    tick() {
      expect(timers.size).toBe(1)
      const [id, { fn }] = [...timers][0]
      timers.delete(id)
      fn()
    },
    restore,
  }
}

test('non-HTTP previews never register a visibility listener or start polling', () => {
  const page = clock('file:')
  let calls = 0
  const unmount = mountPoll(async () => { calls++ })
  try {
    page.hide(true)
    page.hide(false)
    expect(calls).toBe(0)
    expect(page.attach).not.toHaveBeenCalled()
    expect(page.delays()).toEqual([])
  } finally {
    unmount()
    page.restore()
  }
})

test('only the live registration replays queued returns to the tab, even with the same callback', async () => {
  const page = clock()
  const calls: (() => void)[] = []
  const fn = () => new Promise<void>(resolve => calls.push(resolve))
  const unmountOld = mountPoll(fn)
  page.hide(true)
  page.hide(false)
  unmountOld()

  const unmountLive = mountPoll(fn)
  try {
    for (let i = 0; i < 3; i++) {
      page.hide(true)
      page.hide(false)
    }
    expect(calls).toHaveLength(2)
    calls[0]() // Old completion must not start a third call.
    await Promise.resolve()
    expect(calls).toHaveLength(2)
    calls[1]() // Live completion owes exactly one coalesced run.
    await Promise.resolve()
    expect(calls).toHaveLength(3)
    expect(page.delays()).toEqual([])
    calls[2]()
    await Promise.resolve()
    expect(calls).toHaveLength(3)
    expect(page.delays()).toEqual([1000])
  } finally {
    unmountLive()
    page.restore()
    for (const finish of calls) finish()
  }
})

test('visibility refresh and its queued rerun schedule only after they finish', async () => {
  const page = clock()
  const calls: ((result: boolean) => void)[] = []
  let retired = 0
  const unmount = mountPoll(() => new Promise(resolve => calls.push(resolve)), {
    initialDelayMs: 350, onHidden: () => retired++,
  })
  try {
    const unmountSibling = mountPoll(async () => {}, { immediate: false })
    unmountSibling()
    expect(page.attach).toHaveBeenCalledTimes(1)
    expect(page.detach).not.toHaveBeenCalled()
    expect(calls).toHaveLength(0)
    expect(page.delays()).toEqual([350])
    page.hide(true)
    expect(page.delays()).toEqual([])
    expect(retired).toBe(0)
    page.hide(false)
    expect(calls).toHaveLength(1)
    expect(page.delays()).toEqual([])
    page.hide(true)
    page.hide(false)
    expect(retired).toBe(1)
    calls[0](false)
    await Promise.resolve()
    expect(calls).toHaveLength(2)
    expect(page.delays()).toEqual([])
    calls[1](false)
    await Promise.resolve()
    expect(page.delays()).toEqual([1500])
    page.hide(true)
    expect(page.delays()).toEqual([])
  } finally {
    unmount()
    page.restore()
  }
  expect(page.detach).toHaveBeenCalledTimes(1)
  expect(page.detach.mock.calls[0]).toEqual(page.attach.mock.calls[0])
})

test('deferred polls cap consecutive failures at one minute and reset on success', async () => {
  const page = clock()
  let calls = 0
  const unmount = mountPoll(async () => ++calls > 13, { immediate: false })
  try {
    expect(calls).toBe(0)
    expect(page.delays()).toEqual([1000])
    for (let i = 1; i <= 13; i++) {
      page.tick()
      await Promise.resolve()
      expect(page.delays()).toEqual([Math.min(1000 * 1.5 ** (i - 1), 60000)])
    }
    page.tick()
    await Promise.resolve()
    expect(page.delays()).toEqual([1000])
  } finally {
    unmount()
    page.restore()
  }
  expect(page.delays()).toEqual([])
})

test('mount schedules the initial remaining delay it actually observed', () => {
  const page = clock()
  let reads = 0
  const unmount = mountPoll(async () => true, { get initialDelayMs() { return ++reads === 1 ? 350 : undefined } })
  try { expect([reads, page.delays()]).toEqual([1, [350]]) }
  finally { unmount(); page.restore() }
})

test('visibility refresh during initial delay lookup does not arm a second timer', async () => {
  const page = clock()
  const unmount = mountPoll(async () => true, {
    immediate: false,
    get initialDelayMs() {
      page.hide(true)
      page.hide(false)
      return 350
    },
  })
  try {
    expect(page.delays()).toEqual([])
    await Promise.resolve()
    expect(page.delays()).toEqual([1000])
  } finally {
    unmount()
    page.restore()
  }
})
