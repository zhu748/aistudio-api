import { afterEach, expect, mock, spyOn, test } from 'bun:test'
import { createPinia, disposePinia } from 'pinia'
import * as vue from 'vue'
import { operationsApi } from '../src/api/operations.ts'
import { useAuthStore } from '../src/stores/auth.ts'
import { useHistoryExport } from '../src/stores/historyExport.ts'
import { useSystemStore } from '../src/stores/system.ts'
import { useToastStore } from '../src/stores/toast.ts'
import * as files from '../src/utils/requests.ts'
import { Node, renderer } from './dashboardRenderer.ts'

afterEach(() => mock.restore())

function visit(open: () => void) {
  const app = renderer.createApp({
    setup() {
      open()
      return () => null
    },
  })
  app.mount(new Node('root'))
  app.unmount()
}

// Vue's component watch captures the current instance even for a synchronous
// callback in a separate scope. Check the boundary, not GC timing or Pinia internals.
test.each(['history', 'system'])('%s store does not register component watches on its first visit', kind => {
  const pinia = createPinia()
  try {
    const watch = spyOn(vue, 'watch')
    visit(() => {
      if (kind === 'history') useHistoryExport(pinia)
      else useSystemStore(pinia)
    })
    expect(watch).not.toHaveBeenCalled()
  } finally {
    disposePinia(pinia)
  }
})

test.each(['customSince', 'customUntil'] as const)('%s resets the error synchronously only while the store is alive', field => {
  const pinia = createPinia()
  visit(() => useSystemStore(pinia))
  const system = useSystemStore(pinia)
  system.statsRangeError = 'first'
  system[field] = '2026-01-01T12:00'
  expect(system.statsRangeError).toBeNull()
  system.statsRangeError = 'second'
  disposePinia(pinia)
  system[field] = ''
  expect(system.statsRangeError).toBe('second')
})

test.each(['token', 'access', 'dispose'])('all three downloads survive navigation but stop on %s', async change => {
  const pinia = createPinia()
  const auth = useAuthStore(pinia)
  auth.state = 'verified'
  const toast = useToastStore(pinia)
  const save = spyOn(files, 'downloadBlob').mockImplementation(() => {})
  const signals: AbortSignal[] = []
  const gate = Promise.withResolvers<void>()
  async function read(signal?: AbortSignal) {
    signals.push(signal!)
    await gate.promise
    return new Blob(['{}'])
  }
  spyOn(operationsApi, 'exportRequests').mockImplementation(async (_, signal) => ({
    blob: await read(signal), count: 1, total: 1, truncated: false,
  }))
  spyOn(operationsApi, 'clientCaptureBlob').mockImplementation((_, signal) => read(signal))
  spyOn(operationsApi, 'upstreamBlob').mockImplementation(async (_, signal) => {
    await read(signal)
    throw new Error('late failure')
  })
  const start = () => {
    const store = useHistoryExport(pinia)
    return Promise.all([store.start(new URLSearchParams()), store.downloadClient('a'), store.downloadUpstream('b')])
  }
  let first!: ReturnType<typeof start>
  visit(() => { first = start() })
  const duplicate = start() // All slots are still occupied, not reissued after leaving.
  expect(signals.map(s => s.aborted)).toEqual([false, false, false])
  if (change === 'token') auth.token = 'next'
  else if (change === 'access') auth.state = 'unavailable'
  else disposePinia(pinia)
  expect(signals.map(s => s.aborted)).toEqual([true, true, true])
  gate.resolve()
  await Promise.all([first, duplicate])
  expect(save).not.toHaveBeenCalled()
  expect(toast.toasts).toHaveLength(0)
  if (change !== 'dispose') disposePinia(pinia)
})
