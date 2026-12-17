import { computed, type Ref } from 'vue'
import type { AccountWithStats } from '@/types/accounts.ts'

export interface CookieGroup {
  id: string
  name: string
  createdAt: string
  accounts: AccountWithStats[]
  totalRequests: number | null
  totalRateLimited: number | null
  hasActive: boolean
}

// A missing member's counter is unknown, not a zero contribution to the group.
function addKnown(sum: number | null, value?: number) {
  return sum === null || value == null ? null : sum + value
}

export function useCookieGroups(accounts: Ref<AccountWithStats[]>, activeId: Ref<string>) {
  const cookieGroups = computed<CookieGroup[]>(() => {
    const rawAccounts = accounts.value
    if (!rawAccounts || rawAccounts.length === 0) return []

    const groups = new Map<string, AccountWithStats[]>()
    for (const acc of rawAccounts) {
      const id = acc.cookie_id || `cookie_${acc.created_at ? acc.created_at.slice(0, 16) : acc.id}`
      const members = groups.get(id)
      if (members) members.push(acc)
      else groups.set(id, [acc])
    }

    const currentActiveId = activeId.value
    const result: CookieGroup[] = []
    for (const [id, members] of groups) {
      let totalRequests: number | null = 0
      let totalRateLimited: number | null = 0
      let hasActive = false
      for (const row of members) {
        totalRequests = addKnown(totalRequests, row.requests)
        totalRateLimited = addKnown(totalRateLimited, row.rate_limited)
        if (row.id === currentActiveId) hasActive = true
      }
      if (members.length > 1) {
        members.sort((a, b) => parseInt(a.auth_user || '0', 10) - parseInt(b.auth_user || '0', 10))
      }
      // 每组至少有一人。导入时间取显示顺序的首行，不是最早的时间。
      result.push({
        id, name: `Cookie 凭据组 #${result.length + 1}`, createdAt: members[0].created_at || '',
        accounts: members, totalRequests, totalRateLimited, hasActive,
      })
    }
    return result
  })

  return { cookieGroups }
}
