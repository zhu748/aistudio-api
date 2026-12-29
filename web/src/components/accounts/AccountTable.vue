<script setup lang="ts">
import { ref, shallowRef, computed, toRef, watch, nextTick, provide } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { usePolling } from '@/composables/usePolling.ts'
import { useReadOwner } from '@/composables/useReadOwner.ts'
import { getTokenGeneration } from '@/api/client.ts'
import { validProfileRevision } from '@/api/accounts.ts'
import { operationsApi } from '@/api/operations.ts'
import Modal from '@/components/ui/Modal.vue'
import ModelQuotaGrid from './ModelQuotaGrid.vue'
import { duration, requestResultLabel, validHistory } from '@/utils/requests.ts'
import { lastQueryValue } from '@/utils/operationalQuery.ts'
import type { AccountWithStats } from '@/types/accounts.ts'
import { accountHealth, countAccountHealth } from '@/utils/accountHealth.ts'
import { batchLabels, sameAccountInstance, useAccountsStore } from '@/stores/accounts.ts'
import { useSystemStore } from '@/stores/system.ts'
import { useToastStore } from '@/stores/toast.ts'
import { useConfirm } from '@/composables/useConfirm.ts'
import { systemApi } from '@/api/system.ts'
import { useQuotaReturn } from './quotaReturn.ts'
import { useDetailReturn } from './detailReturn.ts'
import { recentLimit, useRequestHistorySnapshot, type RequestHistoryRow } from '@/composables/requestHistorySnapshot.ts'
import { onVisitChange } from '@/composables/historyEntry.ts'
import { useDirectoryFilters } from './directoryFilters.ts'
import { useCookieGroups } from './useCookieGroups.ts'
import { accountClock, accountResetCountdown, quotaResetCountdown } from './quotaReset.ts'
import { useAccountBatch } from './useAccountBatch.ts'
import { useCookieGroupDelete } from './useCookieGroupDelete.ts'
import CookieGroupBlock from './CookieGroupBlock.vue'
import AccountRow from './AccountRow.vue'
import AccountGroupEditor from './AccountGroupEditor.vue'
import EditAccountModal from '@/components/modals/EditAccountModal.vue'
import Button from '@/components/ui/Button.vue'
import { Cookie, Search, SearchX, Layers, Clock, Trash2, Plus, ChevronsUpDown, ListChecks } from 'lucide-vue-next'
import { errorMessage } from '@/utils/errors.ts'
import { AI_STUDIO_VERIFY_URL } from '@/utils/constants.ts'
import SegmentedControl from '@/components/ui/SegmentedControl.vue'

const props = defineProps<{
  accounts: AccountWithStats[]
  activeId: string
  groupFiltered?: boolean
}>()

const emit = defineEmits<{
  openImport: []
  clearGroupFilter: []
}>()

const accountsStore = useAccountsStore()
const systemStore = useSystemStore()
const toast = useToastStore()
const { confirm } = useConfirm('visit')
const route = useRoute()
const router = useRouter()
const clock = ref(Date.now())
provide(accountClock, clock)
usePolling(() => {
  clock.value = Date.now()
}, 1000)

// Search & status filter
const { searchKeyword, statusFilter } = useDirectoryFilters()
const searchField = ref<HTMLInputElement | null>(null)
type StatusKey = typeof statusFilter.value
const editingAccount = shallowRef<AccountWithStats | null>(null)
const groupEditor = shallowRef<AccountWithStats>()
async function closeGroupEditor() {
  groupEditor.value = undefined
  await nextTick()
  // 分组变化可能使原按钮从筛选结果消失。优先让弹窗恢复原焦点。
  if (document.activeElement === document.body) searchField.value?.focus()
}

// 目录按组筛选，详情按完整账号池跟随同一实例。移组不等于删除。
const linkedId = computed(() => lastQueryValue(route.query.account_id) ?? '')
const detailsId = ref(linkedId.value)
const detailAccount = computed(() => {
  const id = detailsId.value
  return id ? accountsStore.accountRows.find(account => account.id === id) ?? null : null
})

function clearDetailLink() {
  if (route.query.account_id === undefined) return
  const query = { ...route.query }
  delete query.account_id
  void router.replace({ query, hash: route.hash })
}

function openDetails(id: string) {
  detailsId.value = id
  clearDetailLink()
}

function closeDetails() {
  detailsId.value = ''
  clearDetailLink()
}

watch(linkedId, (id, previous) => {
  // 清除旧链接的导航可能晚于用户点开另一行。
  if (id || detailsId.value === previous) detailsId.value = id
})

// 只在完整名单更新后核对，不凭首帧缓存或读取失败判定删除。
// 最近调用只能按 ID 查询。同 ID 换实例时结束旧详情，不把预览或在途响应转给新账号。
watch([() => accountsStore.accounts, detailAccount], ([list, row], [oldList, oldRow]) => {
  if (list === oldList || !detailsId.value) return
  if (!row) {
    closeDetails()
    toast.warning('最新账号列表中没有此账号。')
  } else if (oldRow?.id === row.id && !sameAccountInstance(oldRow, row)) {
    closeDetails()
    toast.warning('账号实例已变化，请重新打开详情核对。')
  }
})

// An unread account and a confirmed empty page need different retry states.
const recentRequests = shallowRef<RequestHistoryRow[]>()
const recentReads = useReadOwner()
const recentSession = getTokenGeneration()
const snapshot = useRequestHistorySnapshot()
const fromHistory = ref(false)
const recentError = ref('')
const recentLoading = ref(false)
const recentStatus = computed(() => {
  if (recentError.value) return recentError.value
  if (recentLoading.value) return recentRequests.value ? '正在刷新，仍显示上次读取的结果。' : '正在读取最近调用…'
  return fromHistory.value ? '来自请求记录页快照，不会自动更新。' : `最多显示 ${recentLimit} 条，不会自动更新。`
})
const recentButton = ref<HTMLButtonElement>()
const { content: detailContent, owner: detailOwner, activate, clear, returning, opened } =
  useDetailReturn(accountsStore, detailsId, recentLoading, () => systemStore.historyGeneration)

async function refreshRecent() {
  const account = detailAccount.value
  if (!account || recentLoading.value || recentSession !== getTokenGeneration()) return
  const signal = recentReads.begin()
  if (!signal) return
  const generation = systemStore.historyGeneration
  const current = () => recentReads.owns(signal) && recentSession === getTokenGeneration() &&
    generation === systemStore.historyGeneration && detailAccount.value && sameAccountInstance(account, detailAccount.value)
  recentLoading.value = true
  recentError.value = ''
  try {
    const params = new URLSearchParams({ account_id: account.id, page_size: String(recentLimit) })
    const page = await operationsApi.requests(params, signal)
    if (!current()) return
    if (!validHistory(page, 1, recentLimit) || !page.items.every(row => row.account_id === account.id)) {
      throw new Error('最近调用列表与当前账号不符或不完整')
    }
    const { items } = page
    // 等待时用户可能已 Tab 到旧链接。只有它被挤出前五条时才回到刷新按钮。
    const focused = recentButton.value?.ownerDocument?.activeElement
    const id = focused?.getAttribute('data-recent-id')
    if (focused && id && detailContent.value?.contains(focused) && !items.some(row => row.request_id === id)) {
      recentButton.value?.focus({ preventScroll: true })
    }
    fromHistory.value = false
    recentRequests.value = items
  } catch {
    if (current()) recentError.value = recentRequests.value
      ? '刷新失败，仍显示上次读取的结果。'
      : '最近调用加载失败，请重试。'
  } finally {
    if (recentReads.owns(signal)) {
      recentReads.finish(signal)
      recentLoading.value = false
      if (recentSession !== getTokenGeneration()) recentRequests.value = undefined
    }
  }
}

watch(
  // 清空请求历史的回执可能在切换到账号详情后才到达。
  [() => detailAccount.value?.id, () => systemStore.historyGeneration],
  ([id, generation]) => {
    recentReads.cancel()
    recentLoading.value = false
    recentError.value = ''
    // 只有后退时复用列表快照（包括空列表），手动刷新始终重新查询。
    const origin = returning()
    const preview = id && origin ? snapshot.recent(id, generation, origin.leftAt, origin.requestId) : undefined
    fromHistory.value = !!preview
    recentRequests.value = preview
    if (id && !preview) void refreshRecent()
  },
  { immediate: true },
)
async function editDetails() {
  const account = detailAccount.value
  if (!account) return
  closeDetails()
  // 先恢复目录焦点，避免编辑弹窗记住即将被卸载的「编辑资料」按钮。
  await nextTick()
  editingAccount.value = account
}

const statusCounts = computed(() => countAccountHealth(props.accounts))

const statusLabels: Record<StatusKey, string> = {
  all: '全部',
  ready: '调度就绪',
  limited: '受限',
  verification: '待验证',
  expired: '失效',
  disabled: '停用',
}
const statusOptions = computed(() =>
  (Object.keys(statusLabels) as StatusKey[]).map((key) => ({
    value: key,
    // 保留筛选、焦点和已显示的行，不把待核实的账号数标作就绪数。
    label: key === 'ready' && accountsStore.scheduleUnconfirmed ? '调度未知' : statusLabels[key],
    count: accountsStore.hasList ? statusCounts.value[key] : undefined,
  })),
)
const hasFilters = computed(() =>
  Boolean(searchKeyword.value.trim() || statusFilter.value !== 'all' || props.groupFiltered),
)

function setStatusFilter(value: string) {
  statusFilter.value = value as StatusKey
}

function clearFilters() {
  searchKeyword.value = ''
  statusFilter.value = 'all'
  emit('clearGroupFilter')
  searchField.value?.focus()
}

const filteredAccounts = computed<AccountWithStats[]>(() => {
  const kw = searchKeyword.value.trim().toLowerCase()
  const status = statusFilter.value
  return props.accounts.filter((acc) => {
    if (status !== 'all' && accountHealth(acc) !== status) return false

    if (!kw) return true
    const inName = (acc.name || '').toLowerCase().includes(kw)
    const inEmail = (acc.email || '').toLowerCase().includes(kw)
    const inId = acc.id.toLowerCase().includes(kw)
    const inAuthUser = `u/${acc.auth_user}`.toLowerCase().includes(kw) || acc.auth_user === kw
    const inTier = (acc.tier || 'free').toLowerCase().includes(kw)
    const inVerify = Boolean(acc.verification_required && ('待验证'.includes(kw) || 'verify'.includes(kw)))
    return inName || inEmail || inId || inAuthUser || inTier || inVerify || (acc.notes || '').toLowerCase().includes(kw)
  })
})

const { cookieGroups } = useCookieGroups(filteredAccounts, toRef(props, 'activeId'))

// Persist collapsed cookie group IDs
const STORAGE_COLLAPSED_KEY = 'aistudio_collapsed_cookie_ids'
// The pool is often already available on return. Read the preference before
// the first render, not after mounting all the rows that will be hidden.
function readCollapsedGroups(): Set<string> {
  try {
    const raw = localStorage.getItem(STORAGE_COLLAPSED_KEY)
    if (raw) {
      const ids = JSON.parse(raw)
      if (Array.isArray(ids)) return new Set(ids.filter(id => typeof id === 'string'))
    }
  } catch {
    // Unavailable storage or an unreadable preference: start expanded.
  }
  return new Set()
}

const collapsedCookieIds = ref(readCollapsedGroups())

function saveCollapsedState() {
  try {
    localStorage.setItem(STORAGE_COLLAPSED_KEY, JSON.stringify([...collapsedCookieIds.value]))
  } catch {
    // ignore
  }
}

function isGroupCollapsed(cid: string): boolean {
  return collapsedCookieIds.value.has(cid)
}

function toggleCookieGroup(cid: string) {
  if (!collapsedCookieIds.value.delete(cid)) collapsedCookieIds.value.add(cid)
  saveCollapsedState()
}

const allGroupsCollapsed = computed(() =>
  cookieGroups.value.length > 0 && cookieGroups.value.every(group => isGroupCollapsed(group.id)),
)

function toggleAllGroups() {
  if (!cookieGroups.value.length) return
  // 只改当前筛选的凭据组，保留搜索、状态和业务分组隐藏的折叠记录。
  const expand = allGroupsCollapsed.value
  for (const group of cookieGroups.value) {
    if (expand) collapsedCookieIds.value.delete(group.id)
    else collapsedCookieIds.value.add(group.id)
  }
  saveCollapsedState()
}

const {
  batchMode, selectedIds, visibleCount, toggleBatchMode, toggleSelected, selectAllKey, selectVisible,
  batchPreview, batchChanged, previewBatch, confirmBatch,
} = useAccountBatch(cookieGroups, collapsedCookieIds)

const {
  directory, restored: quotaOrigin, activateQuota, clearQuota, forceExpandAllModels, quotaVisit, toggleQuota,
} = useQuotaReturn(
  accountsStore, systemStore,
  id => cookieGroups.value.some(g => !isGroupCollapsed(g.id) && g.accounts.some(a => a.id === id)),
  () => !!detailsId.value,
)

// Global expand/collapse per-model quota grid
function toggleAllModels() {
  quotaOrigin.value = undefined
  forceExpandAllModels.value = !forceExpandAllModels.value
}

const resetCountdown = computed(() => quotaResetCountdown(clock.value))
provide(accountResetCountdown, resetCountdown)

const cleaningGhosts = ref(false)

async function handleCleanupGhosts() {
  cleaningGhosts.value = true
  try {
    const res = await systemApi.cleanupGhosts()
    if (res.cleaned_count > 0) {
      toast.success(`已清理 ${res.cleaned_count} 个已删除账号的状态残留`)
    } else {
      toast.info('未发现幽灵状态残留，凭据库与调度器完全一致')
    }
    await accountsStore.fetchAll()
  } catch (err: unknown) {
    const msg = errorMessage(err, '清理失败')
    toast.error(msg)
  } finally {
    cleaningGhosts.value = false
  }
}

async function handleDeleteAccount(acc: AccountWithStats) {
  const { id, delete_revision: revision } = acc
  if (!validProfileRevision(revision)) {
    toast.error('无法核对子账号资料，请升级服务并刷新后再删除。')
    return
  }
  const session = getTokenGeneration()
  const name = acc.name || acc.email || id
  const ok = await confirm({
    title: '删除子账号',
    message: `确定永久删除子账号「${name}」（ID：${id}）及其本地凭据吗？不会删除同组其他账号。此操作不可撤销。`,
    confirmText: '确认删除',
    variant: 'danger',
  })
  if (!ok || session !== getTokenGeneration()) return
  if (!accountsStore.listReady || accountsStore.accounts.find(a => a.id === id)?.delete_revision !== revision) {
    toast.warning('子账号已变化或列表未就绪，未删除。请刷新后重新核对。')
    return
  }
  await accountsStore.deleteAccount(id, revision)
}

const { groupDelete, previewGroupDelete, confirmGroupDelete, cancelGroupDelete } = useCookieGroupDelete()
const groupPreviewOwner = ref(0)
onVisitChange(() => {
  if (!groupDelete.value) return
  // 组头仍在，但属于另一个历史项。不要把焦点移回原按钮。
  groupPreviewOwner.value++
  cancelGroupDelete()
})

async function handleReverifyAccount(acc: AccountWithStats) {
  const session = getTokenGeneration()
  const from = accountsStore.activeAccount
  await systemStore.clearCooldown({ account_id: acc.id })
  if (session === getTokenGeneration()) await accountsStore.activateAccount(acc, from)
}

async function handleClearAccountCooldown(accountId: string) {
  await systemStore.clearCooldown({ account_id: accountId }, accountsStore.fetchAll)
}

async function handleClearModelCooldown(accountId: string, model: string) {
  await systemStore.clearCooldown({ account_id: accountId, model }, accountsStore.fetchAll)
}
</script>

<template>
  <section
    class="surface-card overflow-hidden rounded-2xl"
    aria-labelledby="account-directory-title"
  >
    <div class="flex flex-wrap items-center justify-between gap-3 border-b border-slate-100 px-4 py-4 sm:px-6">
      <div>
        <h2
          id="account-directory-title"
          class="text-base font-semibold tracking-tight text-slate-900"
        >
          凭据目录
        </h2>
        <p class="mt-1 text-xs text-slate-600">
          按分组和状态查看账号与模型用量。
        </p>
      </div>
      <span
        class="inline-flex items-center gap-1.5 rounded-lg bg-slate-100 px-2.5 py-1.5 text-xs text-slate-600"
        title="美西时间 00:00 (PST/PDT) 重置每日模型配额计数，按浏览器时钟显示剩余整分钟"
      >
        <Clock class="size-3.5 text-brand-600" />
        配额重置 <strong class="font-mono font-medium tabular-nums">{{ resetCountdown }}</strong>
      </span>
    </div>

    <div class="min-w-0 space-y-3 border-b border-slate-100 bg-slate-50/60 px-4 py-4 sm:px-6">
      <slot name="groups" />
      <div class="flex flex-wrap items-center gap-2.5">
        <div class="relative min-w-0 w-full sm:w-60">
          <Search
            aria-hidden="true"
            class="pointer-events-none absolute left-3 top-1/2 size-3.5 -translate-y-1/2 text-slate-500"
          />
          <input
            ref="searchField"
            v-model="searchKeyword"
            type="search"
            aria-label="搜索账号"
            placeholder="搜索邮箱、备注、u/0、等级…"
            class="field-input w-full pl-9"
          >
        </div>
        <SegmentedControl
          :model-value="statusFilter"
          :options="statusOptions"
          role="group"
          aria-label="账号状态"
          count-style="muted"
          container-class="flex flex-wrap items-center gap-0.5 rounded-lg bg-slate-200/55 p-0.5 text-xs font-medium"
          active-class="bg-white text-brand-700 font-semibold shadow-2xs"
          @update:model-value="setStatusFilter"
        />
      </div>
      <p
        v-if="statusFilter === 'ready' && accountsStore.scheduleUnconfirmed && accountsStore.hasList"
        role="status"
        class="text-xs text-amber-800"
      >
        暂时显示未发现异常的账号。刷新成功后继续筛选调度就绪的账号。
      </p>
    </div>

    <div class="flex flex-wrap items-center justify-between gap-x-3 gap-y-2 border-b border-slate-100 px-4 py-2.5 sm:px-6">
      <div class="flex items-center gap-2">
        <p
          v-if="accountsStore.hasList"
          role="status"
          class="text-xs font-medium text-slate-600 tabular-nums"
        >
          {{ accountsStore.listReady ? '' : '上次名单 · ' }}显示 {{ filteredAccounts.length }} / {{ accounts.length }} 个账号
        </p>
        <p
          v-else
          class="text-xs text-slate-600"
        >
          {{ accountsStore.listNotice }}
        </p>
        <Button
          v-if="hasFilters"
          size="xs"
          variant="ghost"
          class="text-brand-700"
          @click="clearFilters"
        >
          清空筛选
        </Button>
      </div>
      <div
        class="flex flex-wrap items-center gap-1"
        role="group"
        aria-label="目录工具"
      >
        <Button
          variant="ghost"
          size="xs"
          :aria-pressed="batchMode"
          :class="{ 'bg-brand-50 text-brand-700': batchMode }"
          :disabled="!!accountsStore.batchAction"
          @click="toggleBatchMode"
        >
          <ListChecks class="size-3.5" />
          <span v-if="!batchMode && accountsStore.batchAction">正在批量{{ batchLabels[accountsStore.batchAction] }}</span>
          <span v-else>{{ batchMode ? '结束批量管理' : '批量管理' }}</span>
        </Button>
        <Button
          variant="ghost"
          size="xs"
          data-quota-control
          :aria-pressed="forceExpandAllModels"
          title="一键展开或收起所有账号的模型今日配额面板"
          @click="toggleAllModels"
        >
          <Layers class="size-3.5" />
          {{ forceExpandAllModels ? '收起配额' : '展开配额' }}
        </Button>
        <Button
          variant="ghost"
          size="xs"
          :disabled="!cookieGroups.length"
          @click="toggleAllGroups"
        >
          <ChevronsUpDown class="size-3.5" />
          {{ allGroupsCollapsed ? '展开分组' : '折叠分组' }}
        </Button>
        <Button
          variant="ghost"
          size="xs"
          title="清除已从存储中删除但残留在调度器中的幽灵状态"
          :loading="cleaningGhosts"
          @click="handleCleanupGhosts"
        >
          <Trash2 class="size-3.5" />
          清理残留
        </Button>
      </div>
    </div>

    <div
      v-if="detailsId && !detailAccount"
      role="status"
      class="flex items-center gap-2 px-4 py-2 text-xs text-slate-600 sm:px-6"
    >
      等待刷新账号列表以核对链接中的账号。
      <Button
        size="xs"
        variant="ghost"
        @click="closeDetails(); searchField?.focus()"
      >
        取消查看
      </Button>
    </div>
    <!-- Tree Body -->
    <div
      v-if="batchMode"
      class="flex flex-wrap items-center gap-2.5 border-b border-brand-100 bg-brand-50 px-4 py-3 text-xs sm:px-6"
    >
      <Button
        :key="selectAllKey"
        size="xs"
        variant="outline"
        :disabled="!visibleCount || !!accountsStore.batchAction"
        @click="selectVisible"
      >
        {{ visibleCount && selectedIds.size === visibleCount ? '取消全选' : '全选可见账号' }}
      </Button>
      <span
        role="status"
        class="font-medium text-brand-700"
      >已选 {{ selectedIds.size }} / {{ visibleCount }} 个可见账号</span>
      <Button
        v-for="(label, action) in batchLabels"
        :key="action"
        size="xs"
        aria-haspopup="dialog"
        :loading="accountsStore.batchAction === action"
        :disabled="!selectedIds.size || !!accountsStore.batchAction"
        @click="previewBatch(action)"
      >
        {{ label }}
      </Button>
      <p class="basis-full text-slate-600">
        {{ accountsStore.batchAction ? '正在按确认名单执行，更改筛选不会改变本次名单。' : '只选择当前展开的账号。筛选或折叠后，隐藏的账号会取消勾选。' }}
      </p>
    </div>
    <div
      ref="directory"
      class="divide-y divide-slate-100"
      @click.capture="activateQuota"
      @blur.capture="clearQuota"
    >
      <CookieGroupBlock
        v-for="group in cookieGroups"
        :key="group.id"
        :group="group"
        :active-stale="group.hasActive && accountsStore.activeStatus === 'stale'"
        :collapsed="isGroupCollapsed(group.id)"
        @toggle="toggleCookieGroup(group.id)"
        @delete-group="previewGroupDelete(group.id)"
      >
        <AccountRow
          v-for="acc in group.accounts"
          :key="acc.id"
          :account="acc"
          :active="acc.id === activeId"
          :quota-visit="quotaVisit"
          :force-expanded="forceExpandAllModels || quotaOrigin?.id === acc.id"
          :selectable="batchMode"
          :selected="selectedIds.has(acc.id)"
          @select="toggleSelected(acc.id)"
          @toggle-quota="toggleQuota(acc.id)"
          @details="openDetails(acc.id)"
          @edit-group="groupEditor = acc"
          @delete="handleDeleteAccount(acc)"
          @edit-name="editingAccount = acc"
          @clear-cooldown="
            acc.session_expired ? handleReverifyAccount(acc) : handleClearAccountCooldown(acc.id)
          "
          @clear-model="handleClearModelCooldown(acc.id, $event)"
        />
      </CookieGroupBlock>

      <div
        v-if="accountsStore.listReady && !filteredAccounts.length"
        class="space-y-3 px-5 py-10 text-center sm:py-14"
      >
        <div class="mx-auto flex size-12 items-center justify-center rounded-2xl border border-brand-100 bg-brand-50 text-brand-700">
          <component
            :is="hasFilters ? SearchX : Cookie"
            class="size-5"
            aria-hidden="true"
          />
        </div>
        <div class="space-y-1.5">
          <h3 class="text-sm font-semibold text-slate-800">
            {{ hasFilters ? '未找到匹配的账号' : '凭据池为空' }}
          </h3>
          <p class="mx-auto max-w-sm text-xs leading-relaxed text-slate-600">
            {{ hasFilters ? '清空筛选，或调整关键词、分组和状态。' : '导入凭据后，可在这里查看账号状态和用量。' }}
          </p>
        </div>
        <Button
          v-if="!hasFilters"
          variant="brand"
          size="sm"
          @click="emit('openImport')"
        >
          <Plus class="size-3.5" />
          <span>立即导入凭据</span>
        </Button>
      </div>
    </div>
    <!-- 跨条目退出批量模式时连同浮层一起卸载，避免离场动画遮住返回目标。 -->
    <Modal
      v-if="batchMode"
      :model-value="!!batchPreview"
      :title="batchPreview ? '批量' + batchLabels[batchPreview.action] : ''"
      @update:model-value="batchPreview = undefined"
    >
      <div
        v-if="batchPreview"
        class="space-y-3 text-sm"
      >
        <p>只对以下 {{ batchPreview.members.length }} 个账号执行操作。确认后，更改筛选不会改变这份名单。</p>
        <p v-if="batchPreview.action === 'probe'">
          将向上游查询邮箱和订阅等级，查到的结果会更新到账号资料。
        </p>
        <p v-else>
          逐个核对后执行，资料已变更的账号将跳过，不影响其他账号。<span v-if="batchPreview.action === 'enable' && batchPreview.members.some(m => m.verification_required)">启用会清除待验证标记，请先完成验证。</span>
        </p>
        <ul class="max-h-48 overflow-y-auto divide-y divide-slate-100 rounded-lg border border-slate-200 px-3">
          <li
            v-for="member in batchPreview.members"
            :key="member.id"
            class="py-1.5 break-all"
          >
            {{ member.name || member.email || member.id }}
            <span v-if="member.name && member.email && member.name !== member.email"> · {{ member.email }}</span>
            <span class="font-mono text-xs text-slate-500"> ID: {{ member.id }}</span>
            <span> · {{ member.group || 'default' }} · {{ member.enabled ? '已启用' : '已停用' }}</span>
            <span v-if="member.verification_required"> · 待验证</span>
          </li>
        </ul>
        <p
          v-if="batchChanged"
          role="alert"
          class="text-amber-800"
        >
          账号或勾选范围已变化，请取消后重新核对。
        </p>
      </div>
      <template #footer>
        <Button
          size="sm"
          variant="ghost"
          @click="batchPreview = undefined"
        >
          取消
        </Button>
        <Button
          v-if="batchPreview"
          size="sm"
          :variant="batchPreview.action === 'disable' ? 'danger' : 'primary'"
          :disabled="batchChanged || !!accountsStore.batchAction"
          @click="confirmBatch"
        >
          确认{{ batchLabels[batchPreview.action] }}
        </Button>
      </template>
    </Modal>
    <EditAccountModal
      :model-value="!!editingAccount"
      :account="editingAccount"
      :fallback-focus="searchField"
      @update:model-value="editingAccount = null"
    />
    <AccountGroupEditor
      v-if="groupEditor"
      :account="groupEditor"
      @close="closeGroupEditor"
    />
    <Modal
      :model-value="!!groupDelete"
      :focus-owner="groupPreviewOwner"
      title="删除整组 Cookie 凭据"
      :subtitle="groupDelete?.id"
      @update:model-value="cancelGroupDelete"
    >
      <div
        v-if="groupDelete?.preview"
        class="space-y-3 text-sm"
      >
        <p>将永久删除该凭据组的全部 {{ groupDelete.preview.members.length }} 个子账号，不受当前筛选条件影响。此操作不可撤销。</p>
        <ul class="max-h-48 overflow-y-auto divide-y divide-slate-100 rounded-lg border border-slate-200 px-3">
          <li
            v-for="member in groupDelete.preview.members"
            :key="member.id"
            class="py-1.5 break-all"
          >
            {{ member.name }} <span class="font-mono text-xs text-slate-500">{{ member.id }}</span>
          </li>
        </ul>
      </div>
      <p
        v-else
        class="text-sm text-slate-500"
      >
        正在核对整组成员…
      </p>
      <template #footer>
        <Button
          size="sm"
          variant="ghost"
          @click="cancelGroupDelete"
        >
          取消
        </Button>
        <Button
          size="sm"
          variant="danger"
          :disabled="!groupDelete?.preview"
          @click="confirmGroupDelete"
        >
          删除整组
        </Button>
      </template>
    </Modal>
    <Modal
      :model-value="!!detailAccount"
      title="账号详情"
      :subtitle="detailAccount?.id"
      :focus-owner="detailOwner"
      :fallback-focus="searchField"
      max-width="4xl"
      @opened="opened"
      @update:model-value="closeDetails"
    >
      <div
        v-if="detailAccount"
        ref="detailContent"
        class="space-y-5"
        @click.capture="activate"
        @blur.capture="clear"
      >
        <div class="flex flex-wrap justify-between gap-3">
          <div>
            <h3 class="font-semibold break-all">
              {{ detailAccount.email || detailAccount.name || detailAccount.id }}
            </h3>
            <p class="text-xs text-slate-500 mt-1">
              {{ detailAccount.tier || 'Free' }} · u/{{ detailAccount.auth_user }} ·
              {{ detailAccount.group || 'default' }}
            </p>
          </div>
          <Button
            size="sm"
            @click="editDetails"
          >
            编辑资料
          </Button>
        </div>
        <div
          v-if="detailAccount.verification_required"
          class="flex flex-wrap items-center justify-between gap-3 p-3 rounded-lg bg-orange-50 border border-orange-200 text-xs text-orange-800"
        >
          <span>该账号触发 Google 403 验证拦截，已自动禁用。请完成验证后重新启用该账号即可恢复调度。</span>
          <a
            :href="AI_STUDIO_VERIFY_URL"
            target="_blank"
            rel="noopener noreferrer"
            class="shrink-0 px-2.5 py-1 rounded-md bg-white border border-orange-300 text-orange-700 font-medium hover:bg-orange-100 transition-colors whitespace-nowrap"
          >
            前往验证 ↗
          </a>
        </div>
        <p
          v-if="detailAccount.notes"
          class="p-3 rounded-lg bg-slate-50 text-sm text-slate-600 whitespace-pre-wrap [overflow-wrap:anywhere]"
        >
          {{ detailAccount.notes }}
        </p>
        <div class="grid grid-cols-2 sm:grid-cols-4 gap-3 text-sm">
          <div class="bg-slate-50 p-3 rounded-lg">
            <p class="text-xs text-slate-500">
              账号状态
            </p>
            <p
              class="mt-1"
              :class="detailAccount.verification_required ? 'text-orange-700 font-semibold' : ''"
            >
              {{
                detailAccount.verification_required
                  ? '已停用 · 待验证'
                  : detailAccount.enabled === false
                    ? '已停用'
                    : detailAccount.session_expired
                      ? '凭据失效'
                      : detailAccount.availability === 'partial'
                        ? '部分模型冷却'
                        : accountsStore.scheduleUnconfirmed ? '调度未知' : '调度就绪'
              }}
            </p>
          </div>
          <div class="bg-slate-50 p-3 rounded-lg">
            <p class="text-xs text-slate-500">
              今日调度调用
            </p>
            <p class="mt-1 tabular-nums">
              {{ detailAccount.today_total_requests ?? '—' }}
            </p>
          </div>
          <div class="bg-slate-50 p-3 rounded-lg">
            <p class="text-xs text-slate-500">
              今日 Token
            </p>
            <p class="mt-1 tabular-nums">
              {{ detailAccount.today_total_tokens?.toLocaleString() ?? '—' }}
            </p>
          </div>
          <div class="bg-slate-50 p-3 rounded-lg">
            <p class="text-xs text-slate-500">
              累计 429
            </p>
            <p class="mt-1 tabular-nums">
              {{ detailAccount.rate_limited ?? '—' }}
            </p>
          </div>
        </div>
        <p class="text-xs text-slate-500">
          账号配额按美西日期统计，含调度重试事件；客户端调用的最终结果可在请求记录中查看。
        </p>
        <ModelQuotaGrid
          :account="detailAccount"
          @clear-model="handleClearModelCooldown(detailAccount.id, $event)"
        />
        <div class="space-y-1">
          <div class="flex flex-wrap items-center gap-2">
            <h3 class="text-sm font-semibold">
              最近调用
            </h3>
            <button
              ref="recentButton"
              type="button"
              aria-label="刷新最近调用"
              :aria-disabled="recentLoading"
              class="min-h-8 cursor-pointer rounded-lg px-2 text-xs font-medium text-brand-700 hover:bg-brand-50"
              @click="refreshRecent"
            >
              刷新
            </button>
            <router-link
              :to="{ path: '/requests', query: { account_id: detailAccount.id } }"
              class="ml-auto text-xs text-brand-700 hover:underline"
            >
              查看全部请求 ↗
            </router-link>
          </div>
          <p
            role="status"
            class="text-xs"
            :class="recentError ? 'text-rose-600' : 'text-slate-600'"
          >
            {{ recentStatus }}
          </p>
        </div>
        <div class="min-h-10 divide-y divide-slate-100">
          <router-link
            v-for="request in recentRequests"
            :key="request.request_id"
            :data-recent-id="request.request_id"
            :to="{ path: '/requests', query: { request_id: request.request_id } }"
            class="flex flex-wrap justify-between gap-2 py-3 text-xs hover:text-brand-700"
          >
            <span class="font-mono break-all">{{ request.model || '未解析模型' }}</span><span
              class="text-slate-500"
            >{{ requestResultLabel(request) }} · {{ duration(request.elapsed_ms) }} ·
              {{ new Date(request.started_at * 1000).toLocaleString() }}</span>
          </router-link>
          <p
            v-if="recentRequests?.length === 0"
            class="py-2.5 text-center text-sm text-slate-400"
          >
            {{ recentError || recentLoading || fromHistory ? '上次读取时没有保留期内的请求' : '暂无保留期内的请求' }}
          </p>
        </div>
      </div>
    </Modal>
  </section>
</template>
