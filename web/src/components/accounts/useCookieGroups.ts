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

    for (let i = 0; i < rawAccounts.length; i++) {
      const acc = rawAccounts[i]
      const cid =
        acc.cookie_id ||
        `cookie_${acc.created_at ? acc.created_at.slice(0, 16) : acc.id}`
      const group = groups.get(cid)
      if (group) group.push(acc)
      else groups.set(cid, [acc])
    }

    const currentActiveId = activeId.value
    const result: CookieGroup[] = []

    for (const [cid, accList] of groups) {
      let totalRequests: number | null = 0
      let totalRateLimited: number | null = 0
      let hasActive = false
      for (let j = 0; j < accList.length; j++) {
        const a = accList[j]
        totalRequests = addKnown(totalRequests, a.requests)
        totalRateLimited = addKnown(totalRateLimited, a.rate_limited)
        if (a.id === currentActiveId) {
          hasActive = true
        }
      }

      accList.sort((a, b) => {
        const uA = parseInt(a.auth_user || '0', 10)
        const uB = parseInt(b.auth_user || '0', 10)
        return uA - uB
      })

      const earliestCreatedAt = accList[0]?.created_at || ''
      const sessionTitle = `Cookie 凭据组 #${result.length + 1}`

      result.push({
        id: cid,
        name: sessionTitle,
        createdAt: earliestCreatedAt,
        accounts: accList,
        totalRequests,
        totalRateLimited,
        hasActive,
      })
    }

    return result
  })

  return { cookieGroups }
}
