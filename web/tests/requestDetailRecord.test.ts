import { expect, test } from 'bun:test'
import { effectScope, nextTick, ref } from 'vue'
import { ApiError } from '../src/api/client.ts'
import type { RequestRecord } from '../src/api/operations.ts'
import { useRequestDetailRecord } from '../src/components/useRequestDetailRecord.ts'

function snapshot(request_id: string, result = 'success'): RequestRecord {
  return {
    request_id, result, started_at: 1, method: 'POST', path: '/test',
    model: '', account_id: '', key_id: '', proxy: '', signer: '', error: '',
    finish_reason: '', status_code: 0, is_stream: false, elapsed_ms: null,
    first_byte_ms: null, usage: {}, attempts: [],
  }
}

function fixture() {
  const id = ref('')
  const scope = effectScope()
  const pending: {
    id: string
    signal: AbortSignal
    reply: (data: unknown) => void
    ok: (result: string) => void
    fail: (err: Error) => void
  }[] = []
  const detail = scope.run(() => useRequestDetailRecord(() => id.value, (id, signal) =>
    new Promise<RequestRecord>((resolve, fail) => {
      pending.push({
        id, signal, fail,
        reply: data => resolve(data as RequestRecord),
        ok: result => resolve(snapshot(id, result)),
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

test.each(['initial', 'refresh'])('%s: an incomplete response or a different ID is not a detail', async phase => {
  const { id, scope, detail, take, pending } = fixture()
  try {
    id.value = 'A'
    if (phase === 'refresh') {
      take('A').ok('running')
      await nextTick()
    }
    const previous = detail.record.value
    const row = snapshot('A')
    for (const reply of [
      {}, null, [], snapshot('B'), { ...row, result: '' }, { ...row, started_at: null },
      { ...row, is_stream: 'false' }, { ...row, model: {} }, { ...row, elapsed_ms: '1' },
      { ...row, status_code: 1.5 }, { ...row, usage: [] }, { ...row, attempts: undefined },
      { ...row, attempts: {} }, { ...row, attempts: [null] }, { ...row, attempts: [{}] },
      { ...row, events: [null] }, { ...row, events: [{}] }, { ...row, thought_signature: {} },
    ]) {
      const read = detail.initialRead() ?? detail.load()
      take('A').reply(reply)
      await read
      expect(detail.error.value).toBe('请求详情数据不完整')
      expect(detail.loading.value).toBe(false)
      expect(detail.record.value).toBe(previous)
      expect(pending).toHaveLength(0)
    }
    const retry = detail.load()
    take('A').ok('success')
    await retry
    expect(detail.record.value?.result).toBe('success')
    expect(detail.error.value).toBe('')
  } finally { scope.stop() }
})

test('accepts omitted or null optional fields and preserves the original detail for export', async () => {
  const { id, scope, detail, take } = fixture()
  try {
    id.value = 'A'
    const row = {
      ...snapshot('A', 'awaiting_delivery'), first_byte_ms: undefined, usage: undefined,
      events: null, protocol: null, thought_signature: null, proxy: undefined, signer: undefined, extra: { nested: 1 },
    }
    take('A').reply(row)
    await nextTick()
    expect(detail.record.value).toBe(row)
    expect(detail.error.value).toBe('')
  } finally { scope.stop() }
})

test('a hidden signature tab requires its collections, but not new optional counters', async () => {
  const { id, scope, detail, take } = fixture()
  try {
    id.value = 'A'
    const trace = {
      client_in: { sources: [], items: [] }, replay: { items: [], miss_reasons: [] },
      upstream_out: { items: [], fingerprints: [] }, upstream_in: { items: [], fingerprints: [], by_carrier: {} },
      client_out: { items: [], fingerprints: [], carriers: [], drop_reasons: [] },
    }
    const row = {
      ...snapshot('A'), thought_signature: trace, attempts: [{ status_code: 0, elapsed_ms: 0 }],
      events: [{ stage: 'received', message: '', elapsed_ms: 0 }],
    }
    take('A').reply(row)
    await nextTick()
    const previous = detail.record.value
    expect(previous).toEqual(row)
    for (const change of [
      { client_in: null }, { replay: { ...trace.replay, miss_reasons: null } },
      { upstream_in: { ...trace.upstream_in, by_carrier: null } },
      { upstream_out: { ...trace.upstream_out, items: [null] } },
      { client_out: { ...trace.client_out, fingerprints: [1] } },
    ]) {
      const read = detail.load()
      take('A').reply({ ...row, thought_signature: { ...trace, ...change } })
      await read
      expect(detail.record.value).toBe(previous)
      expect(detail.error.value).toBe('请求详情数据不完整')
    }
  } finally { scope.stop() }
})

test('late incomplete replies and cross-ID retries cannot revive a cleared detail', async () => {
  const { id, scope, detail, take } = fixture()
  try {
    id.value = 'A'
    take('A').ok('running')
    await nextTick()
    const beforeClear = detail.load()
    const stale = take('A')
    detail.resetAndLoad()
    expect(stale.signal.aborted).toBe(true)
    take('A').reply(null)
    await nextTick()
    expect(detail.record.value).toBeNull()
    expect(detail.error.value).toBe('请求详情数据不完整')
    id.value = 'B'
    take('B').reply(snapshot('A'))
    await nextTick()
    expect(detail.record.value).toBeNull()
    const retry = detail.load()
    take('B').ok('success')
    await retry
    stale.reply({})
    await beforeClear
    expect(detail.record.value?.request_id).toBe('B')
    expect(detail.error.value).toBe('')
  } finally { scope.stop() }
})
