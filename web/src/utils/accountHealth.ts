import type { AccountWithStats } from '@/types/accounts.ts'

type HealthFields = Pick<
  AccountWithStats,
  'verification_required' | 'enabled' | 'session_expired' | 'availability' | 'is_available'
>
export type AccountHealthStatus = 'ready' | 'limited' | 'verification' | 'expired' | 'disabled'

/** 池统计和表格筛选使用互斥状态；账号行的激活徽标不在此列。 */
export function accountHealth(account: HealthFields): AccountHealthStatus {
  if (account.verification_required) return 'verification'
  if (account.enabled === false) return 'disabled'
  if (account.session_expired) return 'expired'
  if (account.availability === 'partial' || account.is_available === false) return 'limited'
  return 'ready'
}

export function countAccountHealth(accounts: readonly HealthFields[]) {
  const counts = { all: accounts.length, ready: 0, limited: 0, verification: 0, expired: 0, disabled: 0 }
  for (const account of accounts) counts[accountHealth(account)] += 1
  return counts
}
