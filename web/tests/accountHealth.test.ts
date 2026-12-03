import { expect, test } from 'bun:test'
import { createPinia } from 'pinia'
import { watchSyncEffect } from 'vue'
import { useAccountsStore } from '../src/stores/accounts.ts'
import { useSystemStore } from '../src/stores/system.ts'
import { accountHealth, countAccountHealth, summarizeAccountPool } from '../src/utils/accountHealth.ts'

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

test('fresh snapshots retain counts; in-place additions, undefined and removals update the right consumers', () => {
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
  system.rotation = snapshot()
  const original = pool.poolHealth
  let renders = 0
  const stop = watchSyncEffect(() => { void pool.poolHealth; renders++ })
  try {
    expect([original.verification, pool.sidebarReady]).toEqual([1, 1])
    pool.accounts = [{ ...account, name: 'new name' }]
    system.rotation = snapshot()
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
