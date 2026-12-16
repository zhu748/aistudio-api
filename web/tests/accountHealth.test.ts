import { afterEach, expect, mock, spyOn, test } from 'bun:test'
import { createPinia } from 'pinia'
import { watchSyncEffect } from 'vue'
import { systemApi } from '../src/api/system.ts'
import type { RotationStatusResponse, RotationSummaryResponse } from '../src/types/rotation.ts'
import { useAccountsStore } from '../src/stores/accounts.ts'
import { useSystemStore } from '../src/stores/system.ts'
import { accountHealth, countAccountHealth, summarizeAccountPool } from '../src/utils/accountHealth.ts'

afterEach(() => mock.restore())

test('overlapping account states count once across rows and pool totals', () => {
  const rows = Array.from({ length: 32 }, (_, mask) => ({
    verification_required: Boolean(mask & 16),
    enabled: !(mask & 8),
    session_expired: Boolean(mask & 4),
    availability: mask & 2 ? 'partial' as const : 'ready' as const,
    is_available: !(mask & 1),
  }))

  const expected = [
    'ready', ...Array(3).fill('limited'), ...Array(4).fill('expired'),
    ...Array(8).fill('disabled'), ...Array(16).fill('verification'),
  ]
  expect(rows.map(accountHealth)).toEqual(expected)
  expect(countAccountHealth(rows)).toEqual({ all: 32, ready: 1, limited: 3, verification: 16, expired: 4, disabled: 8 })
})

test('missing rotation fields and standalone availability labels retain their original meaning', () => {
  expect(accountHealth({ enabled: true })).toBe('ready')
  expect(accountHealth({ enabled: true, availability: 'disabled' })).toBe('ready')
  expect(accountHealth({ enabled: true, availability: 'expired' })).toBe('ready')
  expect(countAccountHealth([])).toEqual({ all: 0, ready: 0, limited: 0, verification: 0, expired: 0, disabled: 0 })
})

test('row classification skips lower-priority fields for disabled and expired accounts', () => {
  const unexpected = () => { throw new Error('row status read beyond its deciding field') }
  expect(accountHealth({
    enabled: false, get session_expired() { return unexpected() },
  })).toBe('disabled')
  expect(accountHealth({
    enabled: true, session_expired: true, get availability() { return unexpected() },
  })).toBe('expired')
})

test('the lightweight pool projection matches merged rows for every mixed-source status', () => {
  function flags(mask: number) {
    return {
      enabled: !(mask & 1), session_expired: Boolean(mask & 2), is_available: !(mask & 4),
      availability: mask & 8 ? 'partial' as const : 'ready' as const, verification_required: Boolean(mask & 16),
    }
  }
  const accounts = Array.from({ length: 32 }, (_, i) => ({ id: String(i), ...flags(i) }))
  for (let mask = 0; mask < 32; mask++) {
    const rotations = Object.fromEntries(accounts.map((a, i) => [
      a.id, Object.fromEntries(Object.entries(flags(~i)).filter((_, bit) => mask & (1 << bit))),
    ]))
    // Extra rotation records are not pool members; repeated account IDs remain separate rows.
    rotations.orphan = flags(31)
    const members = [...accounts, accounts[0]]
    const rows = members.map(a => ({ ...a, ...rotations[a.id] }))
    expect(summarizeAccountPool(members, rotations)).toEqual({
      counts: countAccountHealth(rows),
      sidebarReady: rows.filter(a =>
        a.enabled !== false && !a.session_expired && a.is_available !== false && a.availability !== 'partial',
      ).length,
    })
  }
})

test('dashboard and sidebar read only own enumerable health fields, including explicit null and undefined', () => {
  const account = Object.assign(Object.create({ session_expired: true }), {
    id: 'a', enabled: false, verification_required: true,
  })
  Object.defineProperty(account, 'availability', { value: 'partial' })
  const rotation = Object.assign(Object.create({ availability: 'partial' }), { enabled: null, verification_required: undefined })
  Object.defineProperty(rotation, 'today_models', { enumerable: true, get() { throw new Error('not a summary field') } })
  Object.defineProperty(rotation, 'is_available', { value: false })
  expect(summarizeAccountPool([account], { a: rotation })).toEqual({
    counts: { all: 1, ready: 1, limited: 0, verification: 0, expired: 0, disabled: 0 }, sidebarReady: 1,
  })
})

test('fresh snapshots retain counts; in-place additions, undefined and removals update the right consumers', async () => {
  const pinia = createPinia(), pool = useAccountsStore(pinia), system = useSystemStore(pinia)
  const account = { id: 'a', name: 'fixture', email: null, created_at: '', auth_user: '0', group: '', enabled: true, verification_required: true }
  let detailReads = 0
  const snapshot = () => ({
    enabled: true, mode: 'fixture', accounts: { a: {
      requests: 0, success: 0, rate_limited: 0, errors: 0,
      get model_requests() { detailReads++; return { model: 3 } },
    } },
  })
  pool.accounts = [account]
  spyOn(systemApi, 'getRotation').mockImplementation(async () => snapshot())
  await system.fetchRotation()
  const original = pool.poolHealth
  let renders = 0
  const stop = watchSyncEffect(() => { void pool.poolHealth; renders++ })
  try {
    expect([original.verification, pool.sidebarReady]).toEqual([1, 1])
    pool.accounts = [{ ...account, name: 'new name' }]
    await system.fetchRotation()
    expect(pool.poolHealth).toBe(original)
    const rot = system.rotation!.accounts.a
    rot.enabled = false
    expect(pool.sidebarReady).toBe(0)
    expect(pool.poolHealth).toBe(original)
    expect(renders).toBe(1)

    rot.verification_required = undefined
    expect(pool.poolHealth.disabled).toBe(1)
    delete rot.enabled
    expect([pool.poolHealth.ready, pool.sidebarReady]).toEqual([1, 1])
    delete rot.verification_required
    expect(pool.poolHealth.verification).toBe(1)
    expect(detailReads).toBe(0)
    // The full model data is still available on demand for the Accounts route.
    expect(pool.accountRows[0].model_requests).toEqual({ model: 3 })
    expect(detailReads).toBeGreaterThan(0)
  } finally { stop() }
})

function pending<T>() {
  let resolve!: (value: T) => void
  const promise = new Promise<T>(done => { resolve = done })
  return { promise, resolve }
}

test('the first complete snapshot can land after a newer summary, without reverting visible health', async () => {
  const pinia = createPinia(), pool = useAccountsStore(pinia), system = useSystemStore(pinia)
  pool.accounts = [{ id: 'a', name: 'test', email: null, created_at: '', auth_user: '0', group: '', enabled: true }]
  const detail = pending<RotationStatusResponse>()
  spyOn(systemApi, 'getRotation').mockReturnValueOnce(detail.promise)
  spyOn(systemApi, 'getRotationSummary').mockResolvedValue({
    enabled: true, mode: 'sticky', accounts: { a: { availability: 'partial' } },
  })
  const reading = system.fetchRotation()
  expect(await system.fetchRotationSummary()).toBe(true)
  detail.resolve({
    enabled: true, mode: 'sticky', accounts: { a: {
      availability: 'ready', requests: 2, success: 2, rate_limited: 0, errors: 0, model_requests: { first: 2 },
    } },
  })
  expect(await reading).toBe(true)
  expect(pool.poolHealth.limited).toBe(1)
  expect(pool.sidebarReady).toBe(0)
  expect(accountHealth(pool.accountRows[0])).toBe('limited')
  expect(pool.accountRows[0].model_requests).toEqual({ first: 2 })
})

test('old summary and full responses cannot mask a later complete success; a subsequent failure retains it', async () => {
  const pinia = createPinia(), pool = useAccountsStore(pinia), system = useSystemStore(pinia)
  pool.accounts = [{ id: 'a', name: 'test', email: null, created_at: '', auth_user: '0', group: '', enabled: true }]
  const oldDetail = pending<RotationStatusResponse>(), oldSummary = pending<RotationSummaryResponse>()
  const newer = { enabled: true, mode: 'sticky', accounts: { a: {
    requests: 1, success: 1, rate_limited: 0, errors: 0, session_expired: true, model_requests: { kept: 1 },
  } } }
  const api = spyOn(systemApi, 'getRotation').mockReturnValueOnce(oldDetail.promise).mockResolvedValueOnce(newer)
  spyOn(systemApi, 'getRotationSummary').mockReturnValueOnce(oldSummary.promise)
  const detail = system.fetchRotation(), summary = system.fetchRotationSummary()
  expect(await system.fetchRotation()).toBe(true)
  oldSummary.resolve({ enabled: true, mode: 'sticky', accounts: {} })
  oldDetail.resolve({ ...newer, accounts: {} })
  expect(await Promise.all([summary, detail])).toEqual([false, false])
  api.mockRejectedValueOnce(new Error('detail unavailable'))
  expect(await system.fetchRotation()).toBe(false)
  expect(pool.poolHealth.expired).toBe(1)
  expect(pool.accountRows[0].model_requests).toEqual({ kept: 1 })
})

test('an actual empty map or a changed membership still replaces stale health', async () => {
  const pinia = createPinia(), pool = useAccountsStore(pinia), system = useSystemStore(pinia)
  const account = { id: 'a', name: 'test', email: null, created_at: '', auth_user: '0', group: '', enabled: true }
  pool.accounts = [account]
  const full = { enabled: true, mode: 'sticky', accounts: { a: {
    requests: 2, success: 2, rate_limited: 0, errors: 0, enabled: false, model_requests: { kept: 2 },
  } } }
  const getFull = spyOn(systemApi, 'getRotation').mockResolvedValue(full)
  const getSummary = spyOn(systemApi, 'getRotationSummary')
  for (const raw of [{ accounts: {} }, { accounts: { other: { availability: 'partial' } } }]) {
    expect(await system.fetchRotation()).toBe(true)
    expect(pool.poolHealth.disabled).toBe(1)
    getSummary.mockResolvedValueOnce(raw as unknown as RotationSummaryResponse)
    expect(await system.fetchRotationSummary()).toBe(true)
    expect(pool.poolHealth.ready).toBe(1)
    expect(accountHealth(pool.accountRows[0])).toBe('ready')
    expect(pool.accountRows[0].model_requests).toEqual({ kept: 2 })
    getFull.mockResolvedValueOnce(raw as unknown as RotationStatusResponse)
    expect(await system.fetchRotation()).toBe(true)
    expect(pool.poolHealth.ready).toBe(1)
    expect(pool.accountRows[0].model_requests).toBeUndefined()
  }
  expect(await system.fetchRotation()).toBe(true)
  pool.accounts = []
  expect([pool.poolHealth.all, pool.sidebarReady]).toEqual([0, 0])
})

test.each(['full', 'summary'] as const)('an invalid %s report cannot turn expired accounts ready or clear usage', async scope => {
  const pinia = createPinia(), pool = useAccountsStore(pinia), system = useSystemStore(pinia)
  pool.accounts = [{ id: 'a', name: 'test', email: null, created_at: '', auth_user: '0', group: '', enabled: true }]
  const valid = { enabled: true, mode: 'sticky', accounts: { a: {
    requests: 9, success: 8, rate_limited: 0, errors: 1, session_expired: true, model_requests: { kept: 9 },
  } } }
  const full = spyOn(systemApi, 'getRotation').mockResolvedValue(valid)
  const summary = spyOn(systemApi, 'getRotationSummary')
  expect(await system.fetchRotation()).toBe(true)
  const saved = system.rotation
  const invalid = [{}, null, [], { accounts: null }, { accounts: [] }, { accounts: 1 },
    ...[null, [], false, { enabled: 1 }, { is_available: 'false' }, { verification_required: {} },
      { session_expired: 0 }, { availability: [] }].map(b => ({ accounts: { a: {}, b } }))]
  if (scope === 'full') invalid.push({ accounts: { a: { requests: '0' } } })
  for (const raw of invalid) {
    if (scope === 'full') full.mockResolvedValueOnce(raw as unknown as RotationStatusResponse)
    else summary.mockResolvedValueOnce(raw as unknown as RotationSummaryResponse)
    expect(await (scope === 'full' ? system.fetchRotation() : system.fetchRotationSummary())).toBe(false)
    expect(system.rotationError).toContain('调度报告')
    expect(system.rotationDetailsFailed).toBe(scope === 'full')
    expect(system.rotation).toBe(saved)
    expect(pool.accountRows[0].model_requests).toEqual({ kept: 9 })
    expect([pool.poolHealth.expired, pool.poolHealth.ready, pool.sidebarReady]).toEqual([1, null, null])
  }
})
