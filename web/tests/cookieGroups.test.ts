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
