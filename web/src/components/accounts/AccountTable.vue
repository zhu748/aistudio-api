<script setup lang="ts">
import { ref, shallowRef, computed, toRef, onMounted, watch, nextTick } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { usePolling } from '@/composables/usePolling.ts'
import { accountsApi } from '@/api/accounts.ts'
import { operationsApi, type RequestSummary } from '@/api/operations.ts'
import Modal from '@/components/ui/Modal.vue'
import ModelQuotaGrid from './ModelQuotaGrid.vue'
import { duration, resultLabels } from '@/utils/requests.ts'
import type { AccountWithStats } from '@/types/accounts.ts'
import { accountHealth, countAccountHealth, type AccountHealthStatus } from '@/utils/accountHealth.ts'
import { useAccountsStore } from '@/stores/accounts.ts'
import { useSystemStore } from '@/stores/system.ts'
import { useToastStore } from '@/stores/toast.ts'
import { useConfirm } from '@/composables/useConfirm.ts'
import { systemApi } from '@/api/system.ts'
import { useCookieGroups } from './useCookieGroups.ts'
import { useCookieGroupDelete } from './useCookieGroupDelete.ts'
import CookieGroupBlock from './CookieGroupBlock.vue'
import AccountRow from './AccountRow.vue'
import AccountGroupEditor from './AccountGroupEditor.vue'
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
  editName: [account: AccountWithStats]
  openImport: []
  clearGroupFilter: []
}>()

const accountsStore = useAccountsStore()
const systemStore = useSystemStore()
const toast = useToastStore()
const { confirm } = useConfirm()
const route = useRoute()
const router = useRouter()
const clock = ref(Date.now())
usePolling(() => {
  clock.value = Date.now()
}, 30000)
function closeDetails() {
  detailsId.value = ''
  if (route.query.account_id) {
    const query = { ...route.query }
    delete query.account_id
    void router.replace({ query })
  }
}

// Search & status filter
const searchKeyword = ref('')
const searchField = ref<HTMLInputElement | null>(null)
type StatusKey = 'all' | AccountHealthStatus
const statusFilter = ref<StatusKey>('all')
const selectedIds = ref<Set<string>>(new Set())
const batchMode = ref(false)
const batching = ref(false)
const groupEditor = shallowRef<AccountWithStats>()
async function closeGroupEditor() {
  groupEditor.value = undefined
  await nextTick()
  // 分组变化可能使原按钮从筛选结果消失。优先让弹窗恢复原焦点。
  if (document.activeElement === document.body) searchField.value?.focus()
}

const detailsId = ref(String(route.query.account_id || ''))
const detailAccount = computed(() => props.accounts.find((account) => account.id === detailsId.value) || null)
const recentRequests = ref<RequestSummary[]>([])
const recentError = ref('')
watch(
  () => route.query.account_id,
  (id) => {
    detailsId.value = String(id || '')
  },
)
// 账号被删除（另一标签页/管理员）后 Modal 自动关闭，但 URL 中的
// account_id 残留：刷新/分享该链接会发起一次注定为空的最近调用请求。
// 列表非空才判定「已删除」——首帧列表未加载完时不能误清深链参数。
watch(detailAccount, (acc) => {
  if (!acc && props.accounts.length > 0 && route.query.account_id) {
    const query = { ...route.query }
    delete query.account_id
    void router.replace({ query })
  }
})
watch(
  // 清空请求历史的回执可能在切换到账号详情后才到达。
  [() => detailAccount.value?.id, () => systemStore.historyGeneration],
  async ([id], _, onCleanup) => {
    recentRequests.value = []
    recentError.value = ''
    if (!id) return
    const controller = new AbortController()
    const { signal } = controller
    onCleanup(() => controller.abort())
    try {
      const response = await operationsApi.requests(new URLSearchParams({ account_id: id, page_size: '5' }), signal)
      if (!signal.aborted) recentRequests.value = response.items
    } catch {
      if (!signal.aborted) recentError.value = '最近调用加载失败，可前往请求记录查询。'
    }
  },
  { immediate: true },
)
function toggleSelected(id: string) {
  const next = new Set(selectedIds.value)
  if (next.has(id)) next.delete(id)
  else next.add(id)
  selectedIds.value = next
}
function toggleBatchMode() {
  batchMode.value = !batchMode.value
  selectedIds.value = new Set()
}
function editDetails() {
  if (!detailAccount.value) return
  emit('editName', detailAccount.value)
  closeDetails()
}
function selectVisible() {
  const ids = filteredAccounts.value.map((account) => account.id)
  const allSelected = ids.length > 0 && ids.every((id) => selectedIds.value.has(id))
  const next = new Set(selectedIds.value)
  for (const id of ids) {
    if (allSelected) next.delete(id)
    else next.add(id)
  }
  selectedIds.value = next
}
watch(
  () => props.accounts,
  (accounts) => {
    const valid = new Set(accounts.map((account) => account.id))
    selectedIds.value = new Set([...selectedIds.value].filter((id) => valid.has(id)))
  },
)
async function batch(action: 'enable' | 'disable' | 'probe') {
  const ids = [...selectedIds.value]
  if (!ids.length) return
  batching.value = true
  let failed = 0
  try {
    for (let index = 0; index < ids.length; index += 4) {
      const outcomes = await Promise.allSettled(
        ids
          .slice(index, index + 4)
          .map((id) =>
            action === 'probe' ? accountsApi.detectEmail(id) : accountsApi.toggle(id, action === 'enable'),
          ),
      )
      failed += outcomes.filter((item) => item.status === 'rejected').length
    }
    await accountsStore.fetchAll()
    if (failed) toast.error(`已完成 ${ids.length - failed} 个，${failed} 个失败，请重试`)
    else
      toast.success(
        `已${action === 'probe' ? '探测' : action === 'enable' ? '启用' : '停用'} ${ids.length} 个账号`,
      )
  } finally {
    batching.value = false
  }
}

const statusCounts = computed(() => countAccountHealth(props.accounts))

const statusLabels: Record<StatusKey, string> = {
  all: '全部',
  ready: '就绪',
  limited: '受限',
  verification: '待验证',
  expired: '失效',
  disabled: '停用',
}
const statusOptions = computed(() =>
  (Object.keys(statusLabels) as StatusKey[]).map((key) => ({
    value: key,
    label: statusLabels[key],
    count: statusCounts.value[key],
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
const collapsedCookieIds = ref<Set<string>>(new Set())

onMounted(() => {
  try {
    const raw = localStorage.getItem(STORAGE_COLLAPSED_KEY)
    if (raw) {
      const parsed = JSON.parse(raw)
      if (Array.isArray(parsed)) {
        collapsedCookieIds.value = new Set(parsed)
      }
    }
  } catch {
    // ignore
  }
})

function saveCollapsedState(set: Set<string>) {
  try {
    localStorage.setItem(STORAGE_COLLAPSED_KEY, JSON.stringify(Array.from(set)))
  } catch {
    // ignore
  }
}

function isGroupCollapsed(cid: string): boolean {
  return collapsedCookieIds.value.has(cid)
}

function toggleCookieGroup(cid: string) {
  const next = new Set(collapsedCookieIds.value)
  if (next.has(cid)) {
    next.delete(cid)
  } else {
    next.add(cid)
  }
  collapsedCookieIds.value = next
  saveCollapsedState(next)
}

const allGroupsCollapsed = computed(() => {
  if (!cookieGroups.value.length) return false
  return cookieGroups.value.every((g) => collapsedCookieIds.value.has(g.id))
})

function toggleAllGroups() {
  if (allGroupsCollapsed.value) {
    collapsedCookieIds.value = new Set()
  } else {
    collapsedCookieIds.value = new Set(cookieGroups.value.map((g) => g.id))
  }
  saveCollapsedState(collapsedCookieIds.value)
}

// Global expand/collapse per-model quota grid
const forceExpandAllModels = ref(false)

function toggleAllModels() {
  forceExpandAllModels.value = !forceExpandAllModels.value
}

// PST midnight countdown
const hoursUntilPacificMidnight = computed(() => {
  const now = new Date(clock.value)
  try {
    const parts = new Intl.DateTimeFormat('en-US', {
      timeZone: 'America/Los_Angeles',
      hour: 'numeric',
      minute: 'numeric',
      hour12: false,
    }).formatToParts(now)
    const h = Number(parts.find((p) => p.type === 'hour')?.value ?? 0) % 24
    const m = Number(parts.find((p) => p.type === 'minute')?.value ?? 0)
    return `${23 - h}h ${59 - m}m`
  } catch {
    const utcNow = now.getTime() + now.getTimezoneOffset() * 60000
    const pacificNow = new Date(utcNow - 8 * 3600000)
    return `${23 - pacificNow.getHours()}h ${59 - pacificNow.getMinutes()}m`
  }
})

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
  const name = acc.name || acc.email || acc.id
  const ok = await confirm({
    title: '删除子账号',
    message: `确定要删除子账号「${name}」吗？此操作不可撤销。`,
    confirmText: '确认删除',
    variant: 'danger',
  })
  if (ok) {
    await accountsStore.deleteAccount(acc.id)
  }
}

const { groupDelete, previewGroupDelete, confirmGroupDelete, cancelGroupDelete } = useCookieGroupDelete()

async function handleReverifyAccount(acc: AccountWithStats) {
  await systemStore.clearCooldown({ account_id: acc.id })
  await accountsStore.activateAccount(acc.id)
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
        title="美西时间 00:00 (PST/PDT) 自动重置每日模型配额计数"
      >
        <Clock class="size-3.5 text-brand-600" />
        配额重置 <strong class="font-mono font-medium tabular-nums">{{ hoursUntilPacificMidnight }}</strong>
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
    </div>

    <div class="flex flex-wrap items-center justify-between gap-x-3 gap-y-2 border-b border-slate-100 px-4 py-2.5 sm:px-6">
      <div class="flex items-center gap-2">
        <p
          role="status"
          class="text-xs font-medium text-slate-600 tabular-nums"
        >
          显示 {{ filteredAccounts.length }} / {{ accounts.length }} 个账号
        </p>
        <Button
          v-if="hasFilters && filteredAccounts.length"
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
          :disabled="batching"
          @click="toggleBatchMode"
        >
          <ListChecks class="size-3.5" />
          {{ batchMode ? '结束批量管理' : '批量管理' }}
        </Button>
        <Button
          variant="ghost"
          size="xs"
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

    <!-- Tree Body -->
    <div
      v-if="batchMode"
      class="flex flex-wrap items-center gap-2.5 border-b border-brand-100 bg-brand-50 px-4 py-3 text-xs sm:px-6"
    >
      <Button
        size="xs"
        variant="outline"
        :disabled="batching"
        @click="selectVisible"
      >
        选择/取消当前筛选结果
      </Button>
      <span class="font-medium text-brand-700">已选 {{ selectedIds.size }} 个</span>
      <Button
        size="xs"
        :disabled="!selectedIds.size || batching"
        @click="batch('enable')"
      >
        启用
      </Button>
      <Button
        size="xs"
        :disabled="!selectedIds.size || batching"
        @click="batch('disable')"
      >
        停用
      </Button>
      <Button
        size="xs"
        :loading="batching"
        :disabled="!selectedIds.size"
        @click="batch('probe')"
      >
        探测邮箱与等级
      </Button>
    </div>
    <div class="divide-y divide-slate-100">
      <CookieGroupBlock
        v-for="group in cookieGroups"
        :key="group.id"
        :group="group"
        :collapsed="isGroupCollapsed(group.id)"
        @toggle="toggleCookieGroup(group.id)"
        @delete-group="previewGroupDelete(group.id)"
      >
        <AccountRow
          v-for="acc in group.accounts"
          :key="acc.id"
          :account="acc"
          :active="acc.id === activeId"
          :activating="accountsStore.activatingId === acc.id"
          :force-expanded="forceExpandAllModels"
          :selectable="batchMode"
          :selected="selectedIds.has(acc.id)"
          @select="toggleSelected(acc.id)"
          @details="detailsId = acc.id"
          @edit-group="groupEditor = acc"
          @activate="accountsStore.activateAccount(acc.id)"
          @delete="handleDeleteAccount(acc)"
          @edit-name="emit('editName', acc)"
          @clear-cooldown="
            acc.session_expired ? handleReverifyAccount(acc) : handleClearAccountCooldown(acc.id)
          "
          @clear-model="handleClearModelCooldown(acc.id, $event)"
        />
      </CookieGroupBlock>

      <div
        v-if="!filteredAccounts.length"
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
          v-if="hasFilters"
          variant="outline"
          size="sm"
          @click="clearFilters"
        >
          清空筛选
        </Button>
        <Button
          v-else
          variant="brand"
          size="sm"
          @click="emit('openImport')"
        >
          <Plus class="size-3.5" />
          <span>立即导入凭据</span>
        </Button>
      </div>
    </div>
    <AccountGroupEditor
      v-if="groupEditor"
      :account="groupEditor"
      @close="closeGroupEditor"
    />
    <Modal
      :model-value="!!groupDelete"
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
      max-width="4xl"
      @update:model-value="closeDetails"
    >
      <div
        v-if="detailAccount"
        class="space-y-5"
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
                        : '就绪'
              }}
            </p>
          </div>
          <div class="bg-slate-50 p-3 rounded-lg">
            <p class="text-xs text-slate-500">
              今日调度调用
            </p>
            <p class="mt-1 tabular-nums">
              {{ detailAccount.today_total_requests || 0 }}
            </p>
          </div>
          <div class="bg-slate-50 p-3 rounded-lg">
            <p class="text-xs text-slate-500">
              今日 Token
            </p>
            <p class="mt-1 tabular-nums">
              {{ (detailAccount.today_total_tokens || 0).toLocaleString() }}
            </p>
          </div>
          <div class="bg-slate-50 p-3 rounded-lg">
            <p class="text-xs text-slate-500">
              累计 429
            </p>
            <p class="mt-1 tabular-nums">
              {{ detailAccount.rate_limited || 0 }}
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
        <div class="flex justify-between items-center">
          <h3 class="text-sm font-semibold">
            最近调用
          </h3>
          <router-link
            :to="{ path: '/requests', query: { account_id: detailAccount.id } }"
            class="text-xs text-brand-700 hover:underline"
          >
            查看全部请求 ↗
          </router-link>
        </div>
        <p
          v-if="recentError"
          class="text-sm text-rose-600"
        >
          {{ recentError }}
        </p>
        <div class="divide-y divide-slate-100">
          <router-link
            v-for="request in recentRequests"
            :key="request.request_id"
            :to="{ path: '/requests', query: { request_id: request.request_id } }"
            class="flex flex-wrap justify-between gap-2 py-3 text-xs hover:text-brand-700"
          >
            <span class="font-mono break-all">{{ request.model || '未解析模型' }}</span><span
              class="text-slate-500"
            >{{ resultLabels[request.result] }} · {{ duration(request.elapsed_ms) }} ·
              {{ new Date(request.started_at * 1000).toLocaleString() }}</span>
          </router-link>
          <p
            v-if="!recentRequests.length && !recentError"
            class="py-6 text-center text-sm text-slate-400"
          >
            暂无保留期内的请求
          </p>
        </div>
      </div>
    </Modal>
  </section>
</template>
