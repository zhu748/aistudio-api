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
