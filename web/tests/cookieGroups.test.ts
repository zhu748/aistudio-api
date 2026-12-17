import { expect, test } from 'bun:test'
import { ref } from 'vue'
import { useCookieGroups } from '../src/components/accounts/useCookieGroups'
import type { AccountWithStats } from '../src/types/accounts'

test('imported cookie group IDs preserve order and membership', () => {
  const rows = ['constructor', 'ops/eu', 'constructor'].map((cookie_id, index) => ({
    cookie_id, id: String(index), auth_user: String(index), requests: 1,
  } as AccountWithStats))
  const { cookieGroups } = useCookieGroups(ref(rows), ref('2'))
  expect(cookieGroups.value.map(group => group.id)).toEqual(['constructor', 'ops/eu'])
  expect(cookieGroups.value[0].totalRequests).toBe(2)
  expect(cookieGroups.value[0].hasActive).toBe(true)
})

test('missing counters do not turn a partial group sum into a complete total', () => {
  const rows = ref([
    { cookie_id: 'pair', id: '1', requests: 5, rate_limited: 2 },
    { cookie_id: 'pair', id: '2' },
    { cookie_id: 'other', id: '3', requests: 0, rate_limited: 0 },
  ] as AccountWithStats[])
  const { cookieGroups } = useCookieGroups(rows, ref(''))
  const totals = () => cookieGroups.value.map(group => [group.totalRequests, group.totalRateLimited])
  expect(totals()).toEqual([[null, null], [0, 0]])
  rows.value[1].requests = 3
  expect(totals()).toEqual([[8, null], [0, 0]])
  rows.value[1].rate_limited = 0
  expect(totals()).toEqual([[8, 2], [0, 0]])
})

test('group titles follow first appearance, but the import time follows the first displayed member', () => {
  const minute = '2026-01-02 03:04'
  const rows = ref([
    { id: 'a', auth_user: '10', created_at: minute + ':01', requests: 2 },
    { id: 'b', cookie_id: '__proto__', auth_user: '1', created_at: '', requests: 9 },
    { id: 'c', auth_user: '2', created_at: minute + ':59', requests: 3 },
    { id: 'd', auth_user: '2', created_at: minute + ':30', requests: 0 },
  ] as AccountWithStats[])
  const active = ref('a')
  const { cookieGroups } = useCookieGroups(rows, active)
  const [first, second] = cookieGroups.value
  expect(first).toMatchObject({ id: 'cookie_' + minute, name: 'Cookie 凭据组 #1', hasActive: true,
    createdAt: minute + ':59', totalRequests: 5, totalRateLimited: null })
  expect(first.accounts.map(row => row.id)).toEqual(['c', 'd', 'a'])
  expect(second).toMatchObject({ id: '__proto__', name: 'Cookie 凭据组 #2', hasActive: false })
  expect(rows.value.map(row => row.id)).toEqual(['a', 'b', 'c', 'd'])
  active.value = 'b'
  rows.value[0].auth_user = '0'
  expect(cookieGroups.value.map(g => [g.createdAt, g.hasActive])).toEqual([[minute + ':01', false], ['', true]])
})
