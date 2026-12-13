import type { AccountWithStats } from '@/types/accounts.ts'

type HealthFields = Pick<
  AccountWithStats,
  'verification_required' | 'enabled' | 'session_expired' | 'availability' | 'is_available'
>
export type AccountHealthStatus = 'ready' | 'limited' | 'verification' | 'expired' | 'disabled'

/** 池统计和表格筛选使用互斥状态；账号行的激活徽标不在此列。 */
export function accountHealth(account: HealthFields): AccountHealthStatus {
  return account.verification_required ? 'verification' : schedulingHealth(account)
}

function schedulingHealth(account: HealthFields): AccountHealthStatus {
  if (account.enabled === false) return 'disabled'
  if (account.session_expired) return 'expired'
  if (account.availability === 'partial' || account.is_available === false) return 'limited'
  return 'ready'
}

function emptyCounts(all: number) {
  return { all, ready: 0, limited: 0, verification: 0, expired: 0, disabled: 0 }
}

export function countAccountHealth(accounts: readonly HealthFields[]) {
  const counts = emptyCounts(accounts.length)
  for (const account of accounts) counts[accountHealth(account)] += 1
  return counts
}

export interface AccountPoolSummary {
  counts: ReturnType<typeof emptyCounts>
  sidebarReady: number
}

type Source = Partial<HealthFields>

function ownsField(source: Source | undefined, key: keyof HealthFields): source is Source {
  // 展开运算符只取自有可枚举字段；in 让 Vue 也能追踪尚未出现的字段。
  return source != null && typeof source === 'object' && key in source &&
    Object.prototype.propertyIsEnumerable.call(source, key)
}

function field<K extends keyof HealthFields>(account: Source, rotation: Source | undefined, key: K) {
  return ownsField(rotation, key) ? rotation[key] : ownsField(account, key) ? account[key] : undefined
}

// 摘要和账号行使用同一份最新调度状态；完整报告可能比它更旧，缺项只回退到账号列表。
export function applyAccountHealth(target: HealthFields, account: Source, rotation: Source | undefined) {
  target.enabled = field(account, rotation, 'enabled') !== false
  target.session_expired = field(account, rotation, 'session_expired')
  target.availability = field(account, rotation, 'availability')
  target.is_available = field(account, rotation, 'is_available')
  target.verification_required = field(account, rotation, 'verification_required')
}

/** 列表决定成员与顺序，调度快照可覆盖健康字段；汇总不构建详情行，也不读取模型配额。 */
export function summarizeAccountPool(
  accounts: readonly (Source & { id: string })[], rotations: Readonly<Record<string, Source>>,
  previous?: AccountPoolSummary,
): AccountPoolSummary {
  const counts = emptyCounts(accounts.length)
  // 循环复用健康字段，不复制每个账号的详情行或配额。
  const scheduling: HealthFields = { enabled: true }
  let sidebarReady = 0
  for (const account of accounts) {
    applyAccountHealth(scheduling, account, rotations[account.id])
    const status = schedulingHealth(scheduling)
    // 侧栏徽标只反映四项调度状态；面板中待验证优先于这些状态。
    if (status === 'ready') sidebarReady++
    counts[scheduling.verification_required ? 'verification' : status]++
  }
  if (previous && (Object.keys(counts) as (keyof typeof counts)[]).every(k => previous.counts[k] === counts[k])) {
    return previous.sidebarReady === sidebarReady ? previous : { counts: previous.counts, sidebarReady }
  }
  return { counts, sidebarReady }
}
