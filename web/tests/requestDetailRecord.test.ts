import { expect, test } from 'bun:test'
import { effectScope, nextTick, ref } from 'vue'
import { ApiError } from '../src/api/client.ts'
import type { RequestRecord } from '../src/api/operations.ts'
import { useRequestDetailRecord } from '../src/components/useRequestDetailRecord.ts'

function fixture() {
  const id = ref('')
  const scope = effectScope()
  const pending: {
    id: string
    signal: AbortSignal
    ok: (result: string) => void
    fail: (err: Error) => void
  }[] = []
  const detail = scope.run(() => useRequestDetailRecord(() => id.value, (id, signal) =>
    new Promise<RequestRecord>((resolve, fail) => {
      pending.push({
        id, signal, fail,
        ok: (result) => resolve({
          request_id: id, result, started_at: 1, method: 'POST', path: '/test',
          model: '', account_id: '', key_id: '', proxy: '', signer: '', error: '',
          finish_reason: '', status_code: 0, is_stream: false, elapsed_ms: null,
          first_byte_ms: null, usage: {}, attempts: [],
        }),
      })
    }),
  ))!
  function take(id: string) {
    const call = pending.shift()
    expect(call?.id).toBe(id)
    return call!
  }
  return { id, scope, detail, take, pending }
}

const gone = () => new ApiError(404, 'not found')
const transient = () => new ApiError(503, 'unavailable')

test.each(['running', 'success'])('%s snapshot: detail 404 discards it, 503 or transport errors keep it', async (result) => {
  const { id, scope, detail, take } = fixture()
  try {
    id.value = 'A'
    take('A').ok(result)
    await nextTick()
    const previous = detail.record.value
    expect(previous?.result).toBe(result)
    for (const err of [transient(), new TypeError('network 404')]) {
      const refresh = detail.load()
      take('A').fail(err)
      await refresh
      expect(detail.record.value).toBe(previous)
      expect(detail.error.value).toBe(err.message)
    }
    const refresh = detail.load()
    take('A').fail(gone())
    await refresh
    expect(detail.record.value).toBeNull()
    expect(detail.error.value).toBe('not found')
    expect(detail.loading.value).toBe(false)
  } finally { scope.stop() }
})

test('an initial transient error can retry without changing the selected id', async () => {
  const { id, scope, detail, take } = fixture()
  try {
    id.value = 'A'
    take('A').fail(transient())
    await nextTick()
    expect(detail.record.value).toBeNull()
    expect(detail.error.value).toBe('unavailable')
    const retry = detail.load()
    expect(detail.loading.value).toBe(true)
    take('A').ok('success')
    await retry
    expect(detail.record.value?.result).toBe('success')
    expect(detail.error.value).toBe('')
    expect(detail.loading.value).toBe(false)
  } finally { scope.stop() }
})

test('same-id refresh and A → B → A reject obsolete successes, 404s and loading updates', async () => {
  const { id, scope, detail, take } = fixture()
  try {
    id.value = 'A'
    const oldA = take('A')
    id.value = 'B'
    const oldB = take('B')
    id.value = 'A'
    const first = take('A')
    const retry = detail.load()
    const last = take('A')
    expect([oldA, oldB, first].map(call => call.signal?.aborted)).toEqual([true, true, true])
    expect(last.signal?.aborted).toBe(false)
    oldB.ok('success')
    first.fail(gone())
    await nextTick()
    expect(detail.record.value).toBeNull()
    expect(detail.error.value).toBe('')
    expect(detail.loading.value).toBe(true)
    last.ok('running')
    await retry
    oldA.fail(gone())
    await nextTick()
    expect(detail.record.value?.result).toBe('running')
    expect(detail.error.value).toBe('')
    expect(detail.loading.value).toBe(false)
  } finally { scope.stop() }
})

test('close invalidates outstanding loads even when the same id reopens', async () => {
  const { id, scope, detail, take } = fixture()
  try {
    id.value = 'A'
    const first = take('A')
    id.value = ''
    expect(first.signal?.aborted).toBe(true)
    expect(detail.loading.value).toBe(false)
    first.ok('running')
    await nextTick()
    expect(detail.record.value).toBeNull()
    id.value = 'A'
    const second = take('A')
    id.value = ''
    id.value = 'A'
    const third = take('A')
    third.fail(transient())
    await nextTick()
    second.fail(gone())
    await nextTick()
    expect(detail.error.value).toBe('unavailable')
    expect(detail.loading.value).toBe(false)
  } finally { scope.stop() }
})

test('unmounting cancels pending detail and rejects detached reads', async () => {
  const { id, scope, detail, take, pending } = fixture()
  id.value = 'A'
  const inFlight = take('A')
  scope.stop()
  expect(inFlight.signal?.aborted).toBe(true)
  const loading = detail.loading.value
  inFlight.fail(gone())
  await nextTick()
  expect(detail.record.value).toBeNull()
  expect(detail.error.value).toBe('')
  expect(detail.loading.value).toBe(loading)
  await detail.load()
  expect(pending).toEqual([])
})
