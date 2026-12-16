<script setup lang="ts">
import { ref, shallowRef, computed, watch } from 'vue'
import { ALL_GROUPS_KEY, useDirectoryFilters } from '@/components/accounts/directoryFilters.ts'
import { useAccountsStore } from '@/stores/accounts.ts'
import { useSystemStore } from '@/stores/system.ts'
import { usePolling } from '@/composables/usePolling.ts'
import { refreshSuperseded, usePageRefresh } from '@/composables/usePageRefresh.ts'
import { onVisitChange } from '@/composables/historyEntry.ts'
import { useConfirm } from '@/composables/useConfirm.ts'
import { useLatest } from '@/composables/useLatest.ts'
import { getTokenGeneration } from '@/api/client.ts'
import type { AccountPreset, SnapshotPresetRequest } from '@/types'
import Button from '@/components/ui/Button.vue'
import Modal from '@/components/ui/Modal.vue'
import PresetDeleteModal from '@/components/accounts/PresetDeleteModal.vue'
import PresetApplyModal from '@/components/accounts/PresetApplyModal.vue'
import AccountTable from '@/components/accounts/AccountTable.vue'
import AccountPoolSummary from '@/components/accounts/AccountPoolSummary.vue'
import CookieImportModal from '@/components/modals/CookieImportModal.vue'
import {
  Plus,
  RotateCcw,
  ArrowRightLeft,
  BookmarkPlus,
  SlidersHorizontal,
  Trash2,
  Folder,
  Check,
} from 'lucide-vue-next'
import SegmentedControl from '@/components/ui/SegmentedControl.vue'

const accountsStore = useAccountsStore()
const systemStore = useSystemStore()
const { confirm } = useConfirm('visit')

const importModalOpen = ref(false)
const snapshotModalOpen = ref(false)
const snapshotName = ref('')
const snapshotDesc = ref('')
const snapshotSaving = ref(false)
const snapshotOwner = useLatest()
watch([snapshotModalOpen, snapshotName, snapshotDesc], snapshotOwner.invalidate, { flush: 'sync' })

function trackSnapshotInput(event: Event, committed: string) {
  // 输入法组合期间 v-model 还没提交；旧回执也不能关掉正在输入的草稿。
  if ((event.target as HTMLInputElement).value !== committed) snapshotOwner.invalidate()
}

// SegmentedControl 用字符串做标识；每个业务组名都加前缀，不会与全池选项碰撞。
const NAMED_GROUP_PREFIX = 'group:'
const { selectedGroupKey } = useDirectoryFilters()
const selectedGroupName = computed(() => selectedGroupKey.value.slice(NAMED_GROUP_PREFIX.length))

// 账号池每 8 秒、预设和分组各每 60 秒。返回时沿用各自的到期时间，
// 不能因一项失败或正在重读就重复拉取另一项。手动刷新仍核对全部数据。
const readPool = () => accountsStore.fetchAll('join')
async function readDirectory() {
  const results = await Promise.all([accountsStore.fetchPresets(), accountsStore.fetchGroups()])
  return results.includes(undefined) ? refreshSuperseded : results.every(Boolean)
}
const poolPollInterval = 8000
usePolling(readPool, poolPollInterval, { initialDelayMs: accountsStore.initialPoolDelay('full', poolPollInterval) })
const directoryInterval = 60000
usePolling(accountsStore.fetchPresets, directoryInterval, { initialDelayMs: accountsStore.initialPresetDelay(directoryInterval) })
usePolling(accountsStore.fetchGroups, directoryInterval, { initialDelayMs: accountsStore.initialGroupDelay(directoryInterval) })
usePageRefresh(async () => (await readPool()) ?? refreshSuperseded)
usePageRefresh(readDirectory)

const allGroups = computed(() => {
  const set = new Set<string>()
  accountsStore.accounts.forEach((a) => {
    if (a.group) set.add(a.group)
  })
  accountsStore.groups.forEach((g) => {
    if (g) set.add(g)
  })
  return Array.from(set).sort()
})

const groupOptions = computed(() => [
  {
    value: ALL_GROUPS_KEY,
    label: '全部分组',
    count: accountsStore.hasList ? accountsStore.accounts.length : undefined,
  },
  ...allGroups.value.map((grp) => ({
    value: NAMED_GROUP_PREFIX + grp,
    label: grp,
    icon: Folder,
    iconClass: 'size-3 shrink-0 opacity-75',
  })),
])

const filteredAccounts = computed(() => {
  if (selectedGroupKey.value === ALL_GROUPS_KEY) {
    return accountsStore.accountRows
  }
  const name = selectedGroupName.value
  return accountsStore.accountRows.filter((a) => (a.group || 'default') === name)
})

const enabledCount = computed(() => {
  return accountsStore.accountRows.filter((a) => a.enabled !== false).length
})

async function handleClearAllCooldowns() {
  const ok = await confirm({
    title: '重置全部 429 冷却锁定',
    message: '确定要清除所有账号下的全部模型 429 冷却与配额耗尽标记吗？',
    confirmText: '确认重置',
    variant: 'warning',
  })
  if (ok) await systemStore.clearCooldown({}, accountsStore.fetchAll)
}

async function handleForceNext() {
  await systemStore.forceNextAccount(accountsStore.fetchAll)
}

// A snapshot covers the entire account pool, not the filtered table. The
// independently polled rotation report can temporarily disagree with the list.
const snapshotCurrent = computed(() => {
  if (!snapshotModalOpen.value || !accountsStore.listReady) return undefined
  const rows = accountsStore.accountRows
  const ids = new Set<string>()
  for (const [index, account] of accountsStore.accounts.entries()) {
    if (rows[index]?.enabled !== account.enabled) return undefined
    if (account.enabled) ids.add(account.id)
  }
  return ids
})
const snapshotBase = shallowRef<Set<string>>()
// Keep just the last submission in this dialog. Polls don't replace the
// reviewed set; accepting a different list or reopening starts a new intent.
let snapshotAttempt: { session: number; base: Set<string>; request: SnapshotPresetRequest } | undefined
watch([snapshotModalOpen, snapshotCurrent], ([open, current]) => {
  if (!open) {
    snapshotAttempt = undefined
    snapshotBase.value = undefined
  } else if (!snapshotBase.value) snapshotBase.value = current
}, { flush: 'sync' })

const snapshotIds = computed(() => [...(snapshotBase.value ?? [])].join('、'))
const snapshotChanges = computed(() => {
  const base = snapshotBase.value
  const current = snapshotCurrent.value
  if (!base || !current || base === current) return undefined
  const added = [...current].filter(id => !base.has(id))
  const removed = [...base].filter(id => !current.has(id))
  return added.length || removed.length ? { added: added.join('、'), removed: removed.join('、') } : undefined
})

// 核对、变更和已确认三种预览相互替换。只在即将移除的控件仍有焦点时，
// 在 DOM 更新前交给同一预览区，不让下一次 Enter 直接接受变更或保存。
const snapshotPreview = shallowRef<HTMLElement>()
watch([() => !!snapshotCurrent.value, () => !!snapshotChanges.value], () => {
  const preview = snapshotPreview.value
  if (snapshotModalOpen.value && preview?.contains(preview.ownerDocument.activeElement)) {
    preview.focus({ preventScroll: true })
  }
})

function retrySnapshot() {
  if (snapshotModalOpen.value && !snapshotCurrent.value && !accountsStore.loading) return readPool()
}

function reviewSnapshot() {
  if (!snapshotSaving.value && snapshotChanges.value) snapshotBase.value = snapshotCurrent.value
}

// Go's TrimSpace also trims U+0085. Match the receipt without changing
// whitespace inside a name or description.
function snapshotText(value: string) {
  const spaces = value.replace(/\u0085/g, ' ')
  return value.slice(value.length - spaces.trimStart().length, spaces.trimEnd().length)
}
const snapshotTitle = computed(() => snapshotText(snapshotName.value))
const canSaveSnapshot = computed(() => !!snapshotCurrent.value && !snapshotChanges.value &&
  !!snapshotTitle.value && !snapshotSaving.value)

async function handleSaveSnapshot() {
  const base = snapshotBase.value
  if (!canSaveSnapshot.value || !base) return
  const session = getTokenGeneration()
  const name = snapshotTitle.value
  const description = snapshotText(snapshotDesc.value)
  if (snapshotAttempt?.session !== session || snapshotAttempt.base !== base ||
      snapshotAttempt.request.name !== name || snapshotAttempt.request.description !== description) {
    // getRandomValues also works for consoles served over ordinary HTTP.
    const bytes = crypto.getRandomValues(new Uint8Array(16))
    const request_id = Array.from(bytes, n => n.toString(16).padStart(2, '0')).join('')
    snapshotAttempt = { session, base, request: { request_id, name, description, expected_account_ids: [...base] } }
  }
  const isCurrent = snapshotOwner.begin()
  snapshotSaving.value = true
  try {
    const created = await accountsStore.createSnapshotPreset(snapshotAttempt.request)
    if (created && isCurrent()) {
      snapshotName.value = ''
      snapshotDesc.value = ''
      snapshotModalOpen.value = false
    }
  } finally {
    snapshotSaving.value = false
  }
}

const presetHeading = ref<HTMLElement | null>(null)
type PresetAction = 'apply' | 'delete'
const presetReview = shallowRef<{ action: PresetAction; preset: AccountPreset; ownsVisit: () => boolean }>()
// 预览和确认只属于打开它们的历史项。切换时销毁窗口，不撤回已提交的写入，
// 也不清空快照草稿。前进、后退已移动，守卫尚未决定时，旧列表不能打开新窗口或确认写入。
const position = onVisitChange(next => {
  visit = next
  presetReview.value = undefined
})
let visit = position()

function reviewPreset(action: PresetAction, preset: AccountPreset) {
  const origin = visit
  if (origin === undefined || origin !== position()) return
  presetReview.value = { action, preset, ownsVisit: () => origin === position() }
}

const presetBusy = computed(() => accountsStore.applyingPresetId !== null || accountsStore.deletingPresetId !== null)
const duplicateNames = computed(() => {
  const seen = new Set<string>()
  const duplicates = new Set<string>()
  for (const { name } of accountsStore.presets) {
    if (seen.has(name)) duplicates.add(name)
    else seen.add(name)
  }
  return duplicates
})
</script>

<template>
  <div class="space-y-5">
    <section
      class="surface-card overflow-hidden rounded-2xl"
      aria-labelledby="account-pool-title"
    >
      <div class="flex flex-wrap items-start justify-between gap-4 border-b border-slate-100 px-4 py-4 sm:items-center sm:px-6 sm:py-5">
        <div>
          <p class="mb-1.5 flex items-center gap-2 text-[10px] font-semibold tracking-[0.18em] text-brand-700">
            <span class="size-1.5 rounded-full bg-brand-500" />
            ACCOUNT POOL
          </p>
          <h2
            id="account-pool-title"
            class="text-lg font-semibold tracking-tight text-slate-900"
          >
            账号池概览
          </h2>
          <p class="mt-1 text-xs leading-relaxed text-slate-600">
            有模型冷却就不算调度就绪。不检查本地凭据。
          </p>
        </div>
        <div class="flex flex-wrap items-center gap-2">
          <Button
            variant="outline"
            size="sm"
            :loading="systemStore.resettingCooldown"
            title="清除所有账号的 429 冷却与配额耗尽标记"
            @click="handleClearAllCooldowns"
          >
            <RotateCcw class="size-3.5" />
            <span>重置锁定</span>
          </Button>
          <Button
            variant="outline"
            size="sm"
            :loading="systemStore.switchingNext"
            title="手动顺延切换至下一个可用账号"
            @click="handleForceNext"
          >
            <ArrowRightLeft class="size-3.5" />
            <span>切换下一账号</span>
          </Button>
          <Button
            variant="brand"
            size="sm"
            @click="importModalOpen = true"
          >
            <Plus class="size-3.5" />
            <span>导入凭据</span>
          </Button>
        </div>
      </div>
      <div class="bg-slate-50/60 px-4 py-4 sm:px-6">
        <AccountPoolSummary
          :available="!!accountsStore.hasList"
          :total="accountsStore.poolHealth.all"
          :enabled="enabledCount"
          :ready="accountsStore.poolHealth.ready"
        />
        <p
          v-if="accountsStore.listNotice"
          role="status"
          class="mt-3 text-xs"
          :class="accountsStore.hasList === undefined ? 'text-slate-600' : 'text-amber-800'"
        >
          {{ accountsStore.listNotice }}
        </p>
        <p
          v-if="accountsStore.activeStatus === 'unknown'"
          role="status"
          class="mt-3 text-xs text-amber-800"
        >
          暂时无法确认激活账号，请刷新后再操作。
        </p>
        <p
          v-if="systemStore.rotationError"
          role="alert"
          class="mt-3 text-xs text-amber-800 wrap-anywhere"
        >
          调度状态刷新失败，账号开关和配额可能已过期，请刷新后再操作。{{ systemStore.rotationError }}
        </p>
      </div>
    </section>

    <section
      class="surface-card space-y-3 rounded-2xl px-4 py-4 sm:px-6"
      aria-labelledby="account-presets-title"
    >
      <div class="flex flex-wrap items-center justify-between gap-3">
        <div class="flex min-w-0 items-start gap-3">
          <span class="flex size-8 shrink-0 items-center justify-center rounded-lg bg-brand-50 text-brand-700">
            <SlidersHorizontal class="size-4" />
          </span>
          <div>
            <h2
              id="account-presets-title"
              ref="presetHeading"
              tabindex="-1"
              class="text-sm font-semibold text-slate-900"
            >
              预设池方案
            </h2>
            <p class="mt-0.5 text-xs leading-relaxed text-slate-600">
              点击方案名预览全部分组的变化，确认后再应用。
            </p>
          </div>
        </div>
        <Button
          variant="outline"
          size="sm"
          @click="snapshotModalOpen = true"
        >
          <BookmarkPlus class="size-3.5 text-brand-600" />
          <span>保存当前方案</span>
        </Button>
      </div>
      <p
        v-if="accountsStore.presetState === 'error'"
        role="alert"
        class="text-xs text-amber-800"
      >
        预设方案加载失败，请刷新重试。{{ accountsStore.presets.length ? '当前显示上次读取的方案。' : '' }}
      </p>
      <div
        v-if="accountsStore.presets.length"
        class="flex flex-wrap gap-2 border-t border-slate-100 pt-3"
      >
        <div
          v-for="p in accountsStore.presets"
          :key="p.id + ':' + (p.delete_revision ?? '')"
          class="inline-flex max-w-full items-center rounded-lg border text-xs font-medium"
          :class="accountsStore.applyingPresetId === p.id
            ? 'border-brand-200 bg-brand-50 text-brand-800'
            : 'border-slate-200 bg-slate-50/80 text-slate-700'"
        >
          <button
            type="button"
            class="min-h-8 min-w-0 wrap-anywhere rounded-lg px-2.5 text-left hover:text-brand-700 disabled:cursor-wait"
            :title="p.description || p.name"
            :disabled="presetBusy"
            @click="reviewPreset('apply', p)"
          >
            {{ p.name }}
            <span
              v-if="duplicateNames.has(p.name)"
              class="block font-mono text-[11px] text-slate-500 wrap-anywhere"
            >{{ p.id }}</span>
          </button>
          <button
            v-if="!p.is_system"
            type="button"
            class="mr-1 flex size-7 shrink-0 items-center justify-center rounded-md text-slate-500 hover:bg-rose-50 hover:text-rose-700"
            :aria-label="`删除方案 ${p.name}，ID ${p.id}`"
            :disabled="presetBusy"
            title="删除此方案"
            @click.stop="reviewPreset('delete', p)"
          >
            <Trash2 class="size-3.5" />
          </button>
        </div>
      </div>
      <p
        v-else-if="accountsStore.presetState !== 'error'"
        class="border-t border-slate-100 pt-3 text-xs text-slate-600"
      >
        {{ accountsStore.presetState === 'loading' ? '正在加载预设方案…' : '暂无可用方案。' }}
      </p>
    </section>

    <AccountTable
      :accounts="filteredAccounts"
      :active-id="accountsStore.activeId"
      :group-filtered="selectedGroupKey !== ALL_GROUPS_KEY"
      @open-import="importModalOpen = true"
      @clear-group-filter="selectedGroupKey = ALL_GROUPS_KEY"
    >
      <template #groups>
        <p
          v-if="accountsStore.groupState === 'error'"
          role="alert"
          class="text-xs text-amber-800"
        >
          账号分组加载失败，分组列表可能不是最新的，请刷新重试。
        </p>
        <p
          v-if="selectedGroupKey !== ALL_GROUPS_KEY && !allGroups.includes(selectedGroupName)"
          role="status"
          class="text-xs text-amber-800 wrap-anywhere"
        >
          分组选项中没有「{{ selectedGroupName }}」，仍按此分组筛选。
        </p>
        <div class="flex min-w-0 flex-wrap items-start gap-2.5">
          <span class="inline-flex min-h-8 shrink-0 items-center gap-1.5 text-xs font-medium text-slate-600">
            <Folder class="size-3.5 text-slate-500" />
            账号分组
          </span>
          <SegmentedControl
            v-model="selectedGroupKey"
            :options="groupOptions"
            role="group"
            aria-label="账号分组"
            count-style="muted"
            container-class="flex min-w-0 flex-wrap items-center gap-1.5"
            item-class="inline-flex min-h-8 min-w-0 max-w-full items-center gap-1.5 break-all rounded-lg border px-2.5 py-1.5 text-left text-xs font-medium cursor-pointer"
            active-class="border-brand-200 bg-brand-50 text-brand-700"
            idle-class="border-slate-200 bg-white text-slate-600 hover:bg-slate-50 hover:text-slate-900"
          />
        </div>
      </template>
    </AccountTable>

    <PresetDeleteModal
      v-if="presetReview?.action === 'delete'"
      :preset="presetReview.preset"
      :owns-visit="presetReview.ownsVisit"
      :fallback-focus="presetHeading"
      @close="presetReview = undefined"
    />

    <PresetApplyModal
      v-else-if="presetReview?.action === 'apply'"
      :key="presetReview.preset.id"
      :preset-id="presetReview.preset.id"
      :owns-visit="presetReview.ownsVisit"
      @close="presetReview = undefined"
    />

    <!-- Snapshot Save Modal (Unified Modal Component) -->
    <Modal
      v-model="snapshotModalOpen"
      max-width="sm"
      title="保存账号启用快照"
      subtitle="包含所有分组，不受当前筛选条件影响。"
    >
      <div class="space-y-3.5 text-xs">
        <div
          ref="snapshotPreview"
          tabindex="-1"
          role="group"
          aria-label="启用名单预览"
          class="rounded-lg focus-visible:outline-2 focus-visible:outline-offset-2 focus-visible:outline-brand-500"
        >
          <div
            v-if="!snapshotCurrent"
            class="space-y-2 text-amber-800"
          >
            <p role="status">
              {{ accountsStore.loading ? '正在核对启用名单…' : '名单未就绪或与调度状态不一致，请刷新。' }}
            </p>
            <Button
              size="xs"
              :aria-disabled="accountsStore.loading"
              :aria-busy="accountsStore.loading"
              class="aria-disabled:cursor-wait aria-disabled:opacity-50"
              @click="retrySnapshot"
            >
              刷新账号列表
            </Button>
          </div>
          <div
            v-else-if="snapshotChanges"
            class="space-y-2 rounded-lg border border-amber-200 bg-amber-50 p-2.5 text-amber-900"
          >
            <p role="alert">
              启用名单已变化，现有 {{ snapshotCurrent.size }} 个账号。请核对后再保存。
            </p>
            <div
              class="max-h-24 overflow-y-auto leading-5 wrap-anywhere"
              tabindex="0"
            >
              <p v-if="snapshotChanges.added">
                新增：{{ snapshotChanges.added }}
              </p>
              <p v-if="snapshotChanges.removed">
                移出：{{ snapshotChanges.removed }}
              </p>
            </div>
            <Button
              size="xs"
              :disabled="snapshotSaving"
              @click="reviewSnapshot"
            >
              使用最新名单
            </Button>
          </div>
          <div
            v-else-if="snapshotBase"
            class="space-y-1.5 p-2.5 bg-brand-50/60 border border-brand-200/70 rounded-lg text-slate-700 tabular-nums"
          >
            <p>当前快照将记录 <strong class="text-brand-700 font-mono">{{ snapshotBase.size }}</strong> 个已启用账号</p>
            <details v-if="snapshotBase.size">
              <summary class="cursor-pointer text-brand-700">
                查看账号 ID
              </summary>
              <p
                tabindex="0"
                class="mt-1 max-h-24 overflow-y-auto leading-5 wrap-anywhere"
              >
                {{ snapshotIds }}
              </p>
            </details>
            <p
              v-else
              class="text-amber-800"
            >
              应用此方案时会停用全部账号。
            </p>
          </div>
        </div>
        <div class="space-y-1.5">
          <label
            for="account-snapshot-name"
            class="block font-semibold text-slate-700"
          >方案名称</label>
          <input
            id="account-snapshot-name"
            v-model="snapshotName"
            type="text"
            placeholder="如：主力高并发池、夜间备份池"
            class="field-input w-full"
            @input="trackSnapshotInput($event, snapshotName)"
          >
        </div>
        <div class="space-y-1.5">
          <label
            for="account-snapshot-notes"
            class="block font-semibold text-slate-700"
          >方案备注 <span class="text-slate-400 font-normal">(可选)</span></label>
          <input
            id="account-snapshot-notes"
            v-model="snapshotDesc"
            type="text"
            placeholder="说明此预设方案的适用场景"
            class="field-input w-full"
            @input="trackSnapshotInput($event, snapshotDesc)"
          >
        </div>
      </div>

      <template #footer>
        <Button
          variant="ghost"
          size="sm"
          @click="snapshotModalOpen = false"
        >
          取消
        </Button>
        <Button
          variant="primary"
          size="sm"
          :disabled="!canSaveSnapshot"
          :loading="snapshotSaving"
          @click="handleSaveSnapshot"
        >
          <Check class="w-3.5 h-3.5" />
          <span>确认保存</span>
        </Button>
      </template>
    </Modal>

    <!-- Cookie Import Modal -->
    <CookieImportModal v-model="importModalOpen" />
  </div>
</template>
