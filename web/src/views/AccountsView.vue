<script setup lang="ts">
import { ref, computed, watch } from 'vue'
import { useAccountsStore } from '@/stores/accounts.ts'
import { useSystemStore } from '@/stores/system.ts'
import { usePolling } from '@/composables/usePolling.ts'
import { refreshSuperseded, usePageRefresh } from '@/composables/usePageRefresh.ts'
import { useConfirm } from '@/composables/useConfirm.ts'
import { useLatest } from '@/composables/useLatest.ts'
import type { AccountWithStats } from '@/types/accounts.ts'
import Button from '@/components/ui/Button.vue'
import Modal from '@/components/ui/Modal.vue'
import AccountTable from '@/components/accounts/AccountTable.vue'
import AccountPoolSummary from '@/components/accounts/AccountPoolSummary.vue'
import CookieImportModal from '@/components/modals/CookieImportModal.vue'
import EditAccountModal from '@/components/modals/EditAccountModal.vue'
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
const { confirm } = useConfirm()

const importModalOpen = ref(false)
const editModalOpen = ref(false)
const editingAccount = ref<AccountWithStats | null>(null)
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
const ALL_GROUPS_KEY = 'all'
const NAMED_GROUP_PREFIX = 'group:'
const selectedGroupKey = ref(ALL_GROUPS_KEY)

// 轮询降频拆分（P8）：账号列表/活跃账号/调度统计是离频变化数据，8s 轮询；
// 预设方案与分组只在用户操作后变化（各 mutation 已自行刷新），降到 60s
// 即可，把周期请求数从 5 个/8s 降到 3 个/8s + 2 个/60s。
const readPool = () => accountsStore.fetchAll('join')
async function readDirectory() {
  const results = await Promise.all([accountsStore.fetchPresets(), accountsStore.fetchGroups()])
  return results.includes(undefined) ? refreshSuperseded : results.every(Boolean)
}
const poolPollInterval = 8000
usePolling(readPool, poolPollInterval, { initialDelayMs: accountsStore.initialPoolDelay('full', poolPollInterval) })
usePolling(readDirectory, 60000)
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
    count: accountsStore.accounts.length,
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
  const name = selectedGroupKey.value.slice(NAMED_GROUP_PREFIX.length)
  return accountsStore.accountRows.filter((a) => (a.group || 'default') === name)
})

const enabledCount = computed(() => {
  return accountsStore.accountRows.filter((a) => a.enabled !== false).length
})

function handleEditName(acc: AccountWithStats) {
  editingAccount.value = acc
  editModalOpen.value = true
}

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

async function handleApplyPreset(presetId: string) {
  await accountsStore.applyPreset(presetId)
}

async function handleSaveSnapshot() {
  if (!snapshotModalOpen.value || !snapshotName.value.trim() || snapshotSaving.value) return
  const isCurrent = snapshotOwner.begin()
  snapshotSaving.value = true
  try {
    const created = await accountsStore.createSnapshotPreset(snapshotName.value.trim(), snapshotDesc.value.trim())
    if (created && isCurrent()) {
      snapshotName.value = ''
      snapshotDesc.value = ''
      snapshotModalOpen.value = false
    }
  } finally {
    snapshotSaving.value = false
  }
}

async function handleDeletePreset(presetId: string, name: string) {
  const ok = await confirm({
    title: '删除预设方案',
    message: `确定删除自定义账号方案「${name}」吗？`,
    confirmText: '确认删除',
    variant: 'danger',
  })
  if (ok) {
    await accountsStore.deletePreset(presetId)
  }
}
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
            查看整个凭据池的启用和就绪状态，管理调度节点。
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
          :total="accountsStore.poolHealth.all"
          :enabled="enabledCount"
          :ready="accountsStore.poolHealth.ready"
        />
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
              class="text-sm font-semibold text-slate-900"
            >
              预设池方案
            </h2>
            <p class="mt-0.5 text-xs leading-relaxed text-slate-600">
              应用预设可切换启用组合，也可以保存当前组合。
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
          :key="p.id"
          class="inline-flex max-w-full items-center rounded-lg border text-xs font-medium"
          :class="accountsStore.applyingPresetId === p.id
            ? 'border-brand-200 bg-brand-50 text-brand-800'
            : 'border-slate-200 bg-slate-50/80 text-slate-700'"
        >
          <button
            type="button"
            class="min-h-8 min-w-0 break-words rounded-lg px-2.5 text-left hover:text-brand-700 disabled:cursor-wait"
            :title="p.description || p.name"
            :disabled="accountsStore.applyingPresetId !== null"
            @click="handleApplyPreset(p.id)"
          >
            {{ p.name }}
          </button>
          <button
            v-if="!p.is_system"
            type="button"
            class="mr-1 flex size-7 shrink-0 items-center justify-center rounded-md text-slate-500 hover:bg-rose-50 hover:text-rose-700"
            :aria-label="`删除方案 ${p.name}`"
            title="删除此方案"
            @click.stop="handleDeletePreset(p.id, p.name)"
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
      @edit-name="handleEditName"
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

    <!-- Snapshot Save Modal (Unified Modal Component) -->
    <Modal
      v-model="snapshotModalOpen"
      max-width="sm"
      title="保存账号启用快照"
      subtitle="将当前已启用的账号组合保存为快捷切换预设"
    >
      <div class="space-y-3.5 text-xs">
        <div class="p-2.5 bg-brand-50/60 border border-brand-200/70 rounded-lg text-slate-700 tabular-nums">
          当前快照将记录 <strong class="text-brand-700 font-mono">{{ enabledCount }}</strong> 个已启用账号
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
          :disabled="!snapshotName.trim()"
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

    <!-- Edit Account Name Modal -->
    <EditAccountModal
      v-model="editModalOpen"
      :account="editingAccount"
    />
  </div>
</template>
