import { computed, reactive, ref, shallowRef, watch, type Ref } from 'vue'
import { getTokenGeneration } from '@/api/client.ts'
import { useAccountsStore, type BatchAction } from '@/stores/accounts.ts'
import type { AccountWithStats } from '@/types/accounts.ts'
import type { CookieGroup } from './useCookieGroups.ts'

function member({ id, name, email, auth_user, cookie_id, created_at, group, enabled, verification_required, delete_revision }: AccountWithStats) {
  return { id, name, email, auth_user, cookie_id, created_at, group, enabled, verification_required, delete_revision }
}
type Member = ReturnType<typeof member>

export function useAccountBatch(groups: Ref<CookieGroup[]>, collapsed: Ref<Set<string>>) {
  const store = useAccountsStore()
  const batchMode = ref(false)
  const selectedIds = reactive(new Set<string>())
  const batchPreview = shallowRef<{ action: BatchAction; members: Member[]; session: number }>()

  // 与实际渲染的账号行保持一致。非批量模式不跟踪目录，也无需在轮询后复制选中集合。
  const visible = computed(() => {
    const rows = new Map<string, AccountWithStats>()
    if (batchMode.value) {
      for (const group of groups.value) {
        if (collapsed.value.has(group.id)) continue
        for (const row of group.accounts) rows.set(row.id, row)
      }
    }
    return rows
  })
  const visibleCount = computed(() => visible.value.size)
  watch(visible, rows => {
    for (const id of selectedIds) if (!rows.has(id)) selectedIds.delete(id)
  })

  function toggleBatchMode() {
    if (store.batchAction || batchPreview.value) return
    batchMode.value = !batchMode.value
    selectedIds.clear()
  }

  function toggleSelected(id: string) {
    if (store.batchAction || batchPreview.value || !visible.value.has(id)) return
    if (!selectedIds.delete(id)) selectedIds.add(id)
  }

  function selectVisible() {
    if (store.batchAction || batchPreview.value) return
    if (selectedIds.size === visibleCount.value) {
      selectedIds.clear()
    } else {
      for (const id of visible.value.keys()) selectedIds.add(id)
    }
  }

  function previewBatch(action: BatchAction) {
    if (store.batchAction || batchPreview.value || !selectedIds.size) return
    const members: Member[] = []
    for (const id of selectedIds) {
      const row = visible.value.get(id)
      if (!row) return
      members.push(member(row))
    }
    batchPreview.value = { action, members, session: getTokenGeneration() }
  }

  // 轮询更新用量不影响确认；选中对象、分组、启停或待验证状态变化必须重新核对。
  const batchChanged = computed(() => {
    const preview = batchPreview.value
    return !preview || preview.members.length !== selectedIds.size || preview.members.some(before => {
      const row = visible.value.get(before.id)
      return !row || !selectedIds.has(before.id)
        || (Object.keys(before) as (keyof Member)[]).some(k => row[k] !== before[k])
    })
  })

  async function confirmBatch() {
    const preview = batchPreview.value
    if (!preview || batchChanged.value || store.batchAction || preview.session !== getTokenGeneration()) return
    batchPreview.value = undefined
    const completed = await store.runAccountBatch(preview.action, preview.members)
    // 只保留还在显示的失败项；不要因重试而重复执行已完成的操作。
    for (const id of completed ?? []) selectedIds.delete(id)
  }

  return {
    batchMode, selectedIds, visibleCount, toggleBatchMode, toggleSelected, selectVisible,
    batchPreview, batchChanged, previewBatch, confirmBatch,
  }
}
