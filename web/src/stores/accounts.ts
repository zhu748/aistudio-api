import { defineStore } from 'pinia'
import { ref, shallowRef, computed, reactive, toRaw, type Ref } from 'vue'
import { accountsApi, editRevision, validProfileRevision, type ActiveAccount, type EditField, type EditResult, type CookieGroupPreview, type ToggleTarget } from '@/api/accounts.ts'
import { systemApi } from '@/api/system.ts'
import { useSystemStore } from './system.ts'
import type {
  Account,
  AccountWithStats,
  AccountRotationStats,
  ImportCookiesRequest,
  ProbeAndImportRequest,
  ImportBundleRequest,
  AccountPreset,
  SnapshotPresetRequest,
  PresetPreview,
} from '@/types'
import { useToastStore } from './toast.ts'
import { errorMessage } from '@/utils/errors.ts'
import { applyAccountHealth, summarizeAccountPool, type AccountPoolSummary } from '@/utils/accountHealth.ts'
import { ApiError, getTokenGeneration } from '@/api/client.ts'
import { useReadOwner } from '@/composables/useReadOwner.ts'

export const editOrder = ['proxy_url', 'notes', 'name'] as const
export type EditBase = EditResult & Pick<Account, EditField>
export type AccountEdits = Partial<Pick<Account, EditField>>

export const batchLabels = { enable: '启用', disable: '停用', probe: '探测邮箱与等级' }
export type BatchAction = keyof typeof batchLabels

export function profileIssue(base: EditResult, listed?: Account) {
  if (!listed) return '最新列表中没有此账号，无法保存。'
  if (!validProfileRevision(base.edit_instance) || !validProfileRevision(listed.edit_instance) ||
    editOrder.some(field => !validProfileRevision(editRevision(base, field)) || !validProfileRevision(editRevision(listed, field)))) {
    return '无法核对账号资料版本，请升级服务、刷新列表后重新打开编辑窗口。'
  }
  if (listed.edit_instance !== base.edit_instance) return '账号实例已变化，草稿已保留。请关闭后重新核对账号，再编辑资料。'
  return ''
}

const toggleUpgrade = '无法核对账号状态，请升级服务并刷新列表。'
export const groupUpgrade = '无法核对账号分组，请升级服务并刷新列表。'

function hasToggleCondition(target: ToggleTarget) {
  return validProfileRevision(target.delete_revision) && typeof target.enabled === 'boolean' &&
    typeof target.verification_required === 'boolean'
}

function checkedUnsupported(err: unknown) {
  return err instanceof ApiError && (err.status === 404 || err.status === 405)
}

type ReadMode = 'join' | 'fresh'
type PoolRead = (signal: AbortSignal, current: () => boolean) => Promise<boolean | undefined>

// 同一会话、同一种读取才共享在途结果。写后对账必须另起一代，不能复用写前的快照。
function usePoolRead() {
  const owner = useReadOwner()
  let pending: { session: number; read: PoolRead; result: Promise<boolean | undefined> } | undefined

  // Keep timing only; the snapshot remains in the existing store.
  const succeeded = new Map<PoolRead, { session: number; at: number; tick: number }>()
  function invalidate() {
    succeeded.clear()
    pending = undefined
    owner.cancel()
  }

  function run(read: PoolRead, mode: ReadMode) {
    const session = getTokenGeneration()
    if (mode === 'join' && pending?.session === session && pending.read === read) return pending.result
    if (mode === 'fresh') succeeded.clear()
    else succeeded.delete(read)
    const signal = owner.begin()
    if (!signal) return Promise.resolve(undefined)
    const current = () => owner.owns(signal) && session === getTokenGeneration()
    const result = read(signal, current).then(ok => {
      if (current()) {
        if (ok === true) succeeded.set(read, { session, at: Date.now(), tick: performance.now() })
        // A current partial failure may mix newly read fields with the older
        // full report. Do not defer revalidation on either view.
        else if (ok === false) succeeded.clear()
      }
      return ok
    }).finally(() => {
      if (owner.owns(signal)) {
        pending = undefined
        owner.finish(signal)
      }
    })
    pending = { session, read, result }
    return result
  }
  function remaining(read: PoolRead, intervalMs: number) {
    const session = getTokenGeneration()
    // Let the current view join, or supersede an unfinished read of the
    // other view. A pending read could have an incomplete/failed snapshot.
    if (pending?.session === session) return 0
    const last = succeeded.get(read)
    if (last?.session !== session) return 0
    // As for dashboard metrics, a suspended monotonic clock or a wall clock
    // correction must not buy an old snapshot another polling interval.
    const age = Date.now() - last.at
    if (age < 0) return 0
    return Math.max(0, intervalMs - Math.max(age, performance.now() - last.tick))
  }
  return { run, remaining, invalidate, expire: (read: PoolRead) => succeeded.delete(read) }
}

export type AccountInstance = Pick<Account, 'id' | 'edit_instance' | 'created_at'>

export function sameAccountInstance(a: AccountInstance, b: AccountInstance) {
  return a.id === b.id && a.edit_instance === b.edit_instance && a.created_at === b.created_at
}

// 调度统计按 ID 返回。只有名单确认还是同一实例，才能复用上轮报告。
// 正常同序刷新不建索引；增删、替换或重排时按 ID 比较，不能按行号淘汰。
function changedInstances(previous: Account[], next: Account[]) {
  if (previous.length === next.length && next.every((row, i) => sameAccountInstance(row, previous[i]))) return []
  const old = new Map(previous.map(row => [row.id, row]))
  const changed: string[] = []
  for (const row of next) {
    const prior = old.get(row.id)
    if (!prior || !sameAccountInstance(prior, row)) changed.push(row.id)
    old.delete(row.id)
  }
  return [...changed, ...old.keys()]
}

function useDirectory<T>(items: Ref<T[]>, list: (signal: AbortSignal) => Promise<T[]>) {
  const state = ref<'loading' | 'ready' | 'error'>('loading')
  const { run, remaining, invalidate } = usePoolRead()
  const read: PoolRead = async (signal, current) => {
    try {
      const data = await list(signal)
      if (!current()) return
      items.value = data
      state.value = 'ready'
      return true
    } catch {
      if (!current()) return
      state.value = 'error'
      return false
    }
  }
  return {
    state,
    refresh: (mode: ReadMode = 'join') => run(read, mode),
    initialDelay: (intervalMs: number) => remaining(read, intervalMs),
    invalidate,
  }
}

export const useAccountsStore = defineStore('accounts', () => {
  const accounts = ref<Account[]>([])
  const listReady = ref(false)
  // undefined：首读未完成；false：未取得名单；true：本会话有快照（包括空名单）。
  // 后续刷新失败仍保留快照，但不能替代写操作要求的 listReady。
  const hasList = ref<boolean>()
  const listNotice = computed(() => {
    if (listReady.value) return ''
    if (hasList.value === undefined) return '正在加载账号…'
    if (!hasList.value) return '账号列表加载失败，请点击顶部刷新按钮重试。'
    const previous = accounts.value.length ? '显示上次读取的账号' : '上次读取时没有账号'
    return `暂时无法确认最新名单，${previous}。请刷新核对。`
  })
  const activeAccount = ref<ActiveAccount | null>(null)
  const activeRead = ref<boolean>()
  const activeStatus = computed(() => {
    if (activeRead.value === undefined) return 'pending'
    if (activeRead.value) return activeAccount.value ? 'current' : 'empty'
    return activeAccount.value ? 'stale' : 'unknown'
  })
  const systemStore = useSystemStore()
  const rotationAccounts = computed<Record<string, AccountRotationStats>>(() => {
    return systemStore.rotation?.accounts || {}
  })
  const loading = ref(false)
  const activatingId = ref<string | null>(null)
  const importing = ref(false)
  // Directory reads replace immutable rows as a unit. A dialog keeps the row
  // it opened on, not the next poll's version or a proxy per selector.
  const presets = shallowRef<AccountPreset[]>([])
  const deletingPresetId = ref<string | null>(null)
  const groups = ref<string[]>([])
  const batchAction = ref<BatchAction | null>(null)
  const applyingPresetId = ref<string | null>(null)
  const activeId = computed(() => activeAccount.value?.id || '')

  // 按 id 复用行对象引用（P8）：轮询每 8s 全量替换数组时，若账号数据与其
  // 调度统计均未变化，复用上一次的对象引用，避免几百账号 × 每账号模型
  // 配额网格的整棵组件树全量重渲染。嵌套统计字段按值递归比较，其余浅比较。
  const rowCache = new Map<string, AccountWithStats>()

  // rotation 响应每次轮询都是新对象：其中嵌套 Record 字段必须按值
  // 递归比较（限深 3 层：today_models 为 模型 → 字段 → 原始值），否则
  // 引用不等会让行缓存永不命中。
  const NESTED_ROW_FIELDS = [
    'model_requests',
    'model_rate_limited',
    'model_drip_mode',
    'model_cooldowns',
    'today_models',
    'unsupported_models',
  ]

  function sameValue(a: unknown, b: unknown, depth: number): boolean {
    if (a === b) return true
    if (depth <= 0 || typeof a !== 'object' || typeof b !== 'object' || a === null || b === null) {
      return false
    }
    const ra = a as Record<string, unknown>
    const rb = b as Record<string, unknown>
    const ka = Object.keys(ra)
    if (ka.length !== Object.keys(rb).length) return false
    for (const k of ka) {
      if (!sameValue(ra[k], rb[k], depth - 1)) return false
    }
    return true
  }

  function sameRow(fresh: Record<string, unknown>, prev: Record<string, unknown>): boolean {
    // 键数前置：只遍历 fresh 键检测不到「字段从有值变为消失」（prev 独有键），
    // 后端一旦引入 exclude_none 类优化就会出现 429 徽标永久残留式 UI 停更。
    const keys = Object.keys(fresh)
    if (keys.length !== Object.keys(prev).length) return false
    for (const k of keys) {
      if (fresh[k] === prev[k]) continue
      if (!NESTED_ROW_FIELDS.includes(k)) return false
      if (!sameValue(fresh[k], prev[k], 3)) return false
    }
    return true
  }

  const accountRows = computed<AccountWithStats[]>((previous) => {
    const details = rotationAccounts.value
    const health = systemStore.rotationHealth
    const rows = accounts.value.map((a) => {
      // 面板只更新列表和健康摘要。回访时仍复用完整报告中的配额和调度时间，
      // 但其中的账号元数据、启停和冷却状态不能覆盖更新的列表和摘要。
      const rot = details[a.id]
      const row = { ...rot, ...a }
      if (rot && Object.prototype.hasOwnProperty.call(rot, 'last_used')) row.last_used = rot.last_used
      applyAccountHealth(row, a, health[a.id])
      const prev = rowCache.get(a.id)
      return prev && sameRow(row, prev) ? prev : row
    })
    if (previous?.length === rows.length && rows.every((row, index) => row === previous[index])) {
      return previous
    }
    // 全部行比较完才能替换旧索引；等值刷新不需要另建一份。
    rowCache.clear()
    for (const row of rows) rowCache.set(row.id, row)
    return rows
  })

  const summary = computed<AccountPoolSummary>((previous) =>
    summarizeAccountPool(accounts.value, systemStore.rotationHealth, previous),
  )
  // 旧快照仍供查看和筛选，但不能把「没读到异常」当成「已确认就绪」。
  // 名单全是停用或待验证时，单凭名单就能确认没有就绪账号。
  const scheduleUnconfirmed = computed(() =>
    systemStore.rotationError !== null || (hasList.value === true && !listReady.value),
  )
  const quotaUnconfirmed = computed(() => scheduleUnconfirmed.value || systemStore.rotationDetailsFailed)
  const poolHealth = computed(() => {
    const counts = summary.value.counts
    return scheduleUnconfirmed.value && counts.all > counts.disabled + counts.verification
      ? { ...counts, ready: null } : counts
  })
  const sidebarReady = computed(() => scheduleUnconfirmed.value ? null : summary.value.sidebarReady)

  const { run: runPool, remaining: remainingPool, invalidate: invalidatePool, expire } = usePoolRead()
  const presetReads = useDirectory(presets, signal => accountsApi.listPresets(signal))
  const groupReads = useDirectory(groups, signal => accountsApi.listGroups(signal))
  const { state: presetState, refresh: fetchPresets } = presetReads
  const { state: groupState, refresh: fetchGroups } = groupReads
  // fetchAll 错误去重：同一错误文本只弹一次 toast，恢复后重新武装
  let lastFetchError = ''

  // 单字段回执没有可排序的版本：回执仅参与本账号、本字段的跳写判断，不覆盖列表或编辑框。
  const receipts = new Map<string, { value: string; version: number }>()
  let receiptVersion = 0

  function rememberReceipt(base: EditBase, field: EditField, submitted: string | null, updated: EditResult) {
    const value = updated[field]
    // 代理可能只回显脱敏地址，不能要求逐字匹配；清空仍须返回 null。
    const masked = field === 'proxy_url' && submitted !== null && /[@?#]/.test(submitted) && value === '***'
    const matches = value === submitted || masked
    if (updated.id !== base.id || updated.edit_instance !== base.edit_instance || !matches) throw new Error('未能确认账号资料保存结果，草稿已保留，请核对后重试。')
    receipts.set(`${base.edit_instance}:${field}`, { value: value ?? '', version: ++receiptVersion })
  }

  const full: PoolRead = (signal, current) => fetchAccounts('full', signal, current)
  const summaryOnly: PoolRead = (signal, current) => fetchAccounts('summary', signal, current)
  const fetchAll = (mode: ReadMode = 'fresh') => runPool(full, mode)
  const fetchDashboard = (mode: ReadMode = 'fresh') => runPool(summaryOnly, mode)

  let accountSession = getTokenGeneration()
  function syncReadSession() {
    const session = getTokenGeneration()
    if (accountSession === session) return
    accountSession = session
    invalidatePool()
    presetReads.invalidate()
    groupReads.invalidate()
    importing.value = false
    applyingPresetId.value = null
    deletingPresetId.value = null
    batchAction.value = null
    listReady.value = false
    hasList.value = undefined
    accounts.value = []
    activeAccount.value = null
    activeRead.value = undefined
    activatingId.value = null
    presets.value = []
    groups.value = []
    presetState.value = 'loading'
    groupState.value = 'loading'
    loading.value = false
    lastFetchError = ''
    rowCache.clear()
    receipts.clear()
    systemStore.resetSessionSnapshots()
  }

  function initialPoolDelay(view: 'full' | 'dashboard', intervalMs: number) {
    // 单独核对调度也可能失败，不能用较早的组合读取推迟重试。
    if (systemStore.rotationError !== null || (view === 'full' && systemStore.rotationDetailsFailed)) return 0
    return remainingPool(view === 'full' ? full : summaryOnly, intervalMs)
  }

  async function fetchAccounts(scope: 'full' | 'summary', signal: AbortSignal, isLatest: () => boolean) {
    const receiptsAtStart = receiptVersion
    loading.value = true
    try {
      const [accsRes, activeRes, rotationRes] = await Promise.allSettled([
        accountsApi.list(signal),
        accountsApi.getActive(signal),
        systemStore.prepareRotation(scope),
      ])
      // 独立的报告代次允许切到面板后仍收下详情，但不接管新摘要或账号名单。
      const update = rotationRes.status === 'fulfilled' && rotationRes.value()
      if (!isLatest()) return

      if (accsRes.status === 'fulfilled') {
        // 仅本代成功的账号 GET 能消解它开始前收到的回执；失败/过期的读取不是确认。
        for (const [key, receipt] of receipts) {
          if (receipt.version <= receiptsAtStart) receipts.delete(key)
        }
        if (update !== 'full') {
          const changed = changedInstances(toRaw(accounts.value), accsRes.value)
          if (changed.length) {
            systemStore.discardRotation(changed, update)
            if (update === 'summary') expire(full)
          }
        }
        if (!update) systemStore.useListedAccountFlags()
        accounts.value = accsRes.value
        hasList.value = true
        listReady.value = true
        // 恢复后清零去重门：下次故障重新提示
        lastFetchError = ''
      } else {
        hasList.value ??= false
        listReady.value = false
        const reasonMsg = accsRes.reason instanceof Error ? accsRes.reason.message : String(accsRes.reason)
        console.warn('获取账号列表失败，保留当前展示数据:', accsRes.reason)
        // 去重门（与 statsError 同款）：服务故障期轮询退避封顶 60s，
        // 每次都弹错会刷屏；同一错误只报一次，恢复后重新武装。
        if (reasonMsg !== lastFetchError) {
          lastFetchError = reasonMsg
          useToastStore().error(`获取账号列表失败: ${reasonMsg}`)
        }
      }

      // 名单和激活选择是独立快照。即使两边都返回 200，也不能将旧选择挂到同 ID 的新实例。
      // 仅同实例可在暂时失败时展示上次选择，用名单里的资料，不沿用旧激活版本。
      const selected = activeRes.status === 'fulfilled' ? activeRes.value : toRaw(activeAccount.value)
      const listed = selected && toRaw(accounts.value).find(row => sameAccountInstance(row, selected))
      activeRead.value = activeRes.status === 'fulfilled' && (selected === null || !!listed)
      activeAccount.value = !listed ? null : activeRead.value ? selected : listed
      if (activeRes.status === 'rejected') console.warn('获取激活账号失败:', activeRes.reason)
      return (
        accsRes.status === 'fulfilled' &&
        activeRead.value &&
        update === scope
      )
    } finally {
      if (isLatest()) loading.value = false
    }
  }

  /**
   * 账号操作的统一外壳（私有 helper，不导出给组件用）：成功/失败提示、
   * 失败返回值（统一 null）与刷新都在这里收口；需要返回 boolean 的
   * action 自己把 null 映射成 false，因此对外返回类型保持不变。
   */
  async function withAction<T>(
    fn: () => Promise<T>,
    opts: {
      failure: string
      /** 固定文案，或按结果动态生成（返回空串则不提示） */
      success?: string | ((result: T) => string | void)
      /** 成功后的刷新动作，默认只刷账号列表 */
      refresh?: () => Promise<unknown>
      /** activateAccount 失败时也要刷新，避免列表与激活态不一致 */
      refreshOnError?: boolean
    },
  ): Promise<T | null> {
    const toast = useToastStore()
    const session = getTokenGeneration()
    try {
      const result = await fn()
      if (session !== getTokenGeneration()) return null
      if (typeof opts.success === 'function') {
        const message = opts.success(result)
        if (message) toast.success(message)
      } else if (opts.success) {
        toast.success(opts.success)
      }
      await (opts.refresh ?? fetchAll)()
      return session === getTokenGeneration() ? result : null
    } catch (err: unknown) {
      if (session !== getTokenGeneration()) return null
      toast.error(errorMessage(err, opts.failure))
      if (opts.refreshOnError) await (opts.refresh ?? fetchAll)()
      return null
    }
  }

  async function checkedChange<T>(run: () => Promise<T>, upgrade: string, unknownResult: string) {
    if (!listReady.value) throw new Error('账号列表读取失败，请刷新后再操作。')
    try {
      return await run()
    } catch (err) {
      if (checkedUnsupported(err)) throw Object.assign(new Error(upgrade), { cause: err })
      if (err instanceof ApiError && err.status >= 400 && err.status < 500) throw err
      throw Object.assign(new Error(unknownResult), { cause: err })
    }
  }

  async function toggleAccountEnabled(target: ToggleTarget, enabled: boolean) {
    return withAction(() => {
      if (!hasToggleCondition(target)) throw new Error(toggleUpgrade)
      return checkedChange(() => accountsApi.toggle(target, enabled), toggleUpgrade, '未能确认启停结果，请核对最新账号状态。')
    }, {
      success: (updated) => `账号已${updated.enabled ? '启用' : '停用'}`,
      failure: '切换状态失败',
      refreshOnError: true,
    })
  }

  // 已确认的名单不随筛选变动。切换路由仍共用一个批次，切换登录会话则停止后续请求。
  async function runAccountBatch(action: BatchAction, members: readonly ToggleTarget[]) {
    if (!members.length || batchAction.value) return
    const toast = useToastStore()
    if (action !== 'probe' && (!listReady.value || !members.every(hasToggleCondition))) {
      toast.error(listReady.value ? toggleUpgrade : '账号列表读取失败，请刷新后再操作。')
      return
    }
    const session = getTokenGeneration()
    batchAction.value = action
    const completed: string[] = []
    let conflicts = 0
    let unsupported = false
    try {
      for (let index = 0; index < members.length && !unsupported; index += 4) {
        const chunk = members.slice(index, index + 4)
        const results = await Promise.allSettled(chunk.map(member =>
          action === 'probe' ? accountsApi.detectEmail(member.id) : accountsApi.toggle(member, action === 'enable'),
        ))
        if (session !== getTokenGeneration()) return
        results.forEach((result, i) => {
          if (result.status === 'fulfilled') completed.push(chunk[i].id)
          else if (action !== 'probe') {
            if (checkedUnsupported(result.reason)) unsupported = true
            if (result.reason instanceof ApiError && result.reason.code === 'account_toggle_conflict') conflicts++
          }
        })
      }
      await Promise.all([fetchAll(), conflicts ? fetchGroups('fresh') : undefined])
      if (session !== getTokenGeneration()) return
      const failed = members.length - completed.length
      if (!failed) toast.success(action === 'probe' ? `已探测 ${members.length} 个账号` : `已${batchLabels[action]} ${members.length} 个账号`)
      else if (action === 'probe') toast.error(`已完成 ${completed.length} 个，${failed} 个请求失败，请核对后重试`)
      else if (unsupported) toast.error(`已完成 ${completed.length} 个，批次已停止。${toggleUpgrade}`)
      else {
        const skipped = conflicts ? `，${conflicts} 个已变化并跳过` : ''
        const unknown = failed > conflicts ? `，${failed - conflicts} 个未能确认结果` : ''
        toast.error(`已完成 ${completed.length} 个${skipped}${unknown}，请核对最新账号状态。`)
      }
      return completed
    } finally {
      if (session === getTokenGeneration()) batchAction.value = null
    }
  }

  function refreshPoolAndGroups() {
    return Promise.all([fetchAll(), fetchGroups('fresh')])
  }

  async function updateAccountGroup(id: string, group: string, revision: string) {
    return withAction(() => {
      if (!validProfileRevision(revision)) throw new Error(groupUpgrade)
      return checkedChange(() => accountsApi.updateGroup(id, group, revision), groupUpgrade, '未能确认分组保存结果，请核对最新账号和分组。')
    }, {
      success: '分组已更新',
      failure: '更新分组失败',
      refreshOnError: true,
      refresh: refreshPoolAndGroups,
    })
  }

  async function applyPreset(plan: PresetPreview) {
    if (deletingPresetId.value !== null || applyingPresetId.value !== null || plan.blocked || !(plan.enable_ids.length || plan.disable_ids.length)) return false
    const session = getTokenGeneration()
    applyingPresetId.value = plan.preset_id
    try {
      const result = await accountsApi.applyPreset(plan)
      if (session !== getTokenGeneration()) return false
      useToastStore().success(`已应用「${result.preset_name}」：本次启用 ${plan.enable_ids.length} 个，停用 ${plan.disable_ids.length} 个`)
      return true
    } finally {
      // A dropped response may have committed. Supersede any pre-write poll,
      // even if the dialog was closed or the user left the account view.
      if (session === getTokenGeneration()) {
        applyingPresetId.value = null
        void fetchAll()
      }
    }
  }

  async function createSnapshotPreset(request: SnapshotPresetRequest) {
    const session = getTokenGeneration()
    return withAction(async () => {
      try {
        return await accountsApi.createSnapshotPreset(request)
      } catch (err) {
        if (session === getTokenGeneration() && err instanceof ApiError) {
          if (err.status === 404 || err.status === 405) {
            throw Object.assign(new Error('当前服务不支持快照重试去重，请升级服务后再保存。'), { cause: err })
          }
          if (err.code === 'snapshot_conflict') {
            // Supersede any poll started before the conflict. Only a successful
            // list read can make this pool usable again, even when it is empty.
            listReady.value = false
            await fetchAll()
          }
        }
        if (!(err instanceof ApiError) || err.status < 400 || err.status >= 500) {
          // The write might have landed. Don't replay or fetch on a failed
          // submission, but don't defer the next check on a pre-write poll.
          if (session === getTokenGeneration()) {
            presetReads.invalidate()
            if (presetState.value === 'loading') presetState.value = 'error'
          }
          throw Object.assign(new Error('未能确认快照保存结果。请在本窗口原样重试；修改内容或重新打开将新建方案。'), { cause: err })
        }
        throw err
      }
    }, {
      success: (created) => `方案「${created.name}」已保存`,
      failure: '保存方案失败',
      refresh: () => fetchPresets('fresh'),
    })
  }

  const presetUpgrade = '无法核对方案版本，请升级服务并刷新列表。'
  function presetDeleteIssue(target: AccountPreset) {
    if (target.is_system !== false) return '系统预设不能删除。'
    if (!validProfileRevision(target.delete_revision)) return presetUpgrade
    if (presetState.value !== 'ready') return '方案列表未就绪，请刷新后重新核对。'
    const current = presets.value.find(row => row.id === target.id)
    if (current?.delete_revision !== target.delete_revision || current.is_system) return '方案已变化或不存在，请关闭窗口后重新核对。'
    return ''
  }

  async function deletePreset(target: AccountPreset) {
    const { id, delete_revision: revision } = target
    if (deletingPresetId.value !== null || applyingPresetId.value !== null ||
      presetDeleteIssue(target) || !validProfileRevision(revision)) return false
    const session = getTokenGeneration()
    deletingPresetId.value = id
    try {
      let failure = ''
      try {
        await accountsApi.deletePreset(id, revision)
      } catch (err) {
        if (err instanceof ApiError && err.code === 'preset_not_found') failure = '方案已不存在。'
        else if (checkedUnsupported(err)) failure = presetUpgrade
        else if (err instanceof ApiError && err.status >= 400 && err.status < 500) failure = err.message || '删除方案失败，请重新核对。'
        else failure = '未能确认方案删除结果，请核对最新列表。'
      }
      if (session !== getTokenGeneration()) return false
      // A lost reply can still mean a committed delete. Never replay or trust
      // a poll started before the write, even if the dialog has been closed.
      const fresh = await fetchPresets('fresh')
      if (session !== getTokenGeneration()) return false
      if (failure) throw new Error(failure)
      if (!fresh) throw new Error('收到删除回执，但未能核对最新列表。请刷新后查看。')
      if (presets.value.some(row => row.id === id)) throw new Error('列表中仍有相同 ID 的方案，请重新核对。')
      useToastStore().success(`已删除方案 ${id}`)
      return true
    } finally {
      if (session === getTokenGeneration()) deletingPresetId.value = null
    }
  }

  // Different rows still write one shared selection. Hold it through the fresh
  // read; a delayed receipt must never replace newer account data on its own.
  async function activateAccount(target: Pick<Account, 'id' | 'edit_instance'>, from = activeAccount.value) {
    if (activatingId.value) return
    const session = getTokenGeneration()
    const { id, edit_instance: instance } = target
    const revision = from?.active_revision
    const upgrade = '无法核对账号激活版本，请升级服务并刷新列表。'
    activatingId.value = id
    try {
      const receipt = await withAction(() => {
        if (!activeRead.value || !from) throw new Error('未读到活跃账号，请刷新列表后再激活。')
        if (!validProfileRevision(instance) || !validProfileRevision(revision)) throw new Error(upgrade)
        return checkedChange(() => accountsApi.activate(id, instance, revision), upgrade, '未能确认激活结果，请核对最新活跃账号。')
      }, {
        failure: '激活失败',
        refreshOnError: true,
        refresh: () => {
          activeRead.value = false
          return fetchAll()
        },
      })
      if (!receipt || session !== getTokenGeneration()) return
      const current = activeAccount.value
      if (!activeRead.value || current?.id !== id || current.edit_instance !== instance ||
        !validProfileRevision(current.active_revision) || current.active_revision === revision) {
        useToastStore().warning('激活请求已提交，未确认当前活跃账号，请刷新核对。')
      } else {
        useToastStore().success(`已成功激活账号: ${current.name || current.email || id}`)
      }
    } finally {
      if (session === getTokenGeneration()) activatingId.value = null
    }
  }

  // 断线或回执不符时也可能已提交。重新读完整列表和分组，不能自动重发删除。
  function runDelete(remove: () => Promise<boolean>, success: string) {
    return withAction(async () => {
      try {
        return await remove()
      } catch (err) {
        if (err instanceof ApiError && err.status >= 400 && err.status < 500) {
          if (err.status !== 404 && err.status !== 405) throw err
          throw Object.assign(new Error('无法核对删除结果，请检查服务版本并刷新账号列表。'), { cause: err })
        }
        throw Object.assign(new Error('未能确认删除结果，请核对最新账号列表。'), { cause: err })
      }
    }, {
      success: deleted => deleted ? success : useToastStore().info('子账号已不存在，本次未执行删除。'),
      failure: '删除失败',
      refreshOnError: true,
      refresh: refreshPoolAndGroups,
    })
  }

  async function deleteAccount(id: string, revision: string) {
    await runDelete(async () => (await accountsApi.delete(id, revision)).deleted, '账号已删除')
  }

  async function deleteCookieGroup(cookieId: string, preview: CookieGroupPreview) {
    const count = preview.members.length
    await runDelete(async () => {
      const receipt = await accountsApi.deleteCookieGroup(cookieId, preview.revision)
      if (receipt.deleted !== count) throw new Error('删除数量与预览不符')
      return true
    }, `已成功删除该 Cookie 凭据下的全部 ${count} 个子账号`)
  }

  // 同一账号跨弹窗/组件实例互斥；不阻塞其它账号，也不替用户排队重放草稿。
  const editing = reactive(new Set<string>())
  function isSavingAccount(id: string) {
    return editing.has(id)
  }

  function hasDifferentReceipt(base: EditBase, field: EditField, value: string) {
    const receipt = receipts.get(`${base.edit_instance}:${field}`)
    return !!receipt && receipt.value !== value
  }

  async function saveAccountEdits(
    original: EditBase,
    edits: AccountEdits,
    settled?: (field: EditField, result: EditResult) => void,
    conflicted?: () => void,
  ) {
    const base = { ...original }
    const { id } = base
    const current = () => accounts.value.find(account => account.id === id)
    if (editing.has(id)) return false
    const session = getTokenGeneration()
    const submitted = { ...edits }
    const toast = useToastStore()
    let attempted = false
    editing.add(id)
    try {
      // 按字段顺序写，遇错停止；已确认的字段不随重试重发。整次保存结束后只刷新一次。
      const saved = await withAction(async () => {
        for (const field of editOrder) {
          const value = submitted[field]
          if (value === undefined) continue
          if (session !== getTokenGeneration()) return false
          const listed = current()
          const issue = profileIssue(base, listed)
          if (issue) throw new Error(issue)
          if (listed && (listed[field] ?? '') === (value ?? '') && !hasDifferentReceipt(base, field, value ?? '')) {
            settled?.(field, listed)
          } else {
            attempted = true
            const updated = await accountsApi.updateProfile(id, field, value, editRevision(base, field)!).catch((err: unknown) => {
              if (session === getTokenGeneration() && err instanceof ApiError) {
                if (err.code === 'account_edit_conflict') conflicted?.()
                if (err.status === 404 || err.status === 405) throw new Error('账号不存在或服务不支持条件保存，请刷新列表或更新服务。')
              }
              throw err
            })
            if (session !== getTokenGeneration()) return false
            const changed = profileIssue(base, current())
            if (changed) throw new Error(changed)
            rememberReceipt(base, field, value, updated)
            if (field === 'proxy_url') toast.success(value ? '账号代理已更新' : '已恢复使用全局代理')
            if (field === 'name') toast.success('账号名称已更新')
            settled?.(field, updated)
          }
        }
        return true
      }, {
        failure: '账号资料保存失败',
        refreshOnError: true,
        refresh: async () => { if (attempted) await fetchAll() },
      })
      return saved === true && !profileIssue(base, current())
    } finally {
      editing.delete(id)
    }
  }

  // Imports can add groups too. A missing receipt may still mean a write.
  async function runImport<T>(submit: () => Promise<T>, success: (result: T) => string, failure: string) {
    const session = getTokenGeneration()
    importing.value = true
    try {
      const result = await withAction(submit, { success, failure, refresh: refreshPoolAndGroups, refreshOnError: true })
      return result !== null
    } finally {
      if (session === getTokenGeneration()) importing.value = false
    }
  }

  function importCookies(payload: ImportCookiesRequest) {
    return runImport(() => accountsApi.importCookies(payload),
      result => `导入成功: 解析出 ${result.cookie_count} 个 Cookie (u/${result.auth_user})`, '导入失败')
  }

  function probeAndImport(payload: ProbeAndImportRequest) {
    return runImport(() => accountsApi.probeAndImport(payload),
      result => `已完成探测并导入 ${result.imported_count} 个账号`, '自动探活导入失败')
  }

  function importBundle(payload: ImportBundleRequest) {
    return runImport(() => accountsApi.importBundle(payload),
      result => `批量导入成功: 已入库 ${result.imported_count} 个账号`, '批量导入失败')
  }

  async function detectAccountEmail(id: string) {
    return withAction(() => accountsApi.detectEmail(id), {
      // 未识别到邮箱时用 info 提示（不是 success），故在此自行分支
      success: (res) => {
        const tierSuffix = res.tier ? ` · 等级: ${res.tier}` : ''
        if (res.email) {
          useToastStore().success(`已成功识别账号邮箱: ${res.email}${tierSuffix}`)
        } else {
          useToastStore().info(`未在当前页面识别到有效邮箱${tierSuffix}`)
        }
      },
      failure: '识别邮箱失败',
    })
  }

  async function detectAccountTier(id: string) {
    return withAction(() => accountsApi.detectTier(id), {
      success: (res) => `已更新账号订阅等级: ${res.tier || 'Free'}`,
      failure: '探测订阅等级失败',
    })
  }

  async function clearModelUnsupported(accountId: string, model: string) {
    return withAction(() => systemApi.clearUnsupported({ account_id: accountId, model }), {
      success: () => `已解除模型隔离: ${model}`,
      failure: '解除模型隔离失败',
      refresh: refreshPoolAndGroups,
    })
  }

  return {
    accounts,
    listReady,
    hasList,
    listNotice,
    activeAccount,
    activeStatus,
    activeReady: () => loading.value ? undefined : activeRead.value === true,
    activeId,
    rotationAccounts,
    accountRows,
    poolHealth,
    scheduleUnconfirmed,
    quotaUnconfirmed,
    sidebarReady,
    loading,
    activatingId,
    importing,
    fetchAll,
    fetchDashboard,
    initialPoolDelay,
    initialPresetDelay: presetReads.initialDelay,
    initialGroupDelay: groupReads.initialDelay,
    syncReadSession,
    activateAccount,
    deleteAccount,
    deleteCookieGroup,
    isSavingAccount,
    hasDifferentReceipt,
    saveAccountEdits,
    importCookies,
    probeAndImport,
    importBundle,
    detectAccountEmail,
    detectAccountTier,
    clearModelUnsupported,
    presets,
    presetState,
    groups,
    groupState,
    applyingPresetId,
    deletingPresetId,
    presetDeleteIssue,
    batchAction,
    runAccountBatch,
    fetchPresets,
    fetchGroups,
    toggleAccountEnabled,
    updateAccountGroup,
    applyPreset,
    createSnapshotPreset,
    deletePreset,
  }
})
