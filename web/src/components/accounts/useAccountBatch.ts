import { computed, ref, shallowReactive, shallowRef, watch, type Ref } from 'vue'
import { useRouter } from 'vue-router'
import { getTokenGeneration } from '@/api/client.ts'
import { sameAccountInstance, useAccountsStore, type AccountInstance, type BatchAction } from '@/stores/accounts.ts'
import { useToastStore } from '@/stores/toast.ts'
import type { AccountWithStats } from '@/types/accounts.ts'
import type { CookieGroup } from './useCookieGroups.ts'

function member({ id, name, email, auth_user, cookie_id, created_at, group, enabled, verification_required, delete_revision }: AccountWithStats) {
  return { id, name, email, auth_user, cookie_id, created_at, group, enabled, verification_required, delete_revision }
}
type Member = ReturnType<typeof member>

function sameScope(rows: Map<string, AccountWithStats>, previous: Map<string, AccountWithStats>) {
  if (rows.size !== previous.size) return false
  for (const [id, row] of rows) {
    const before = previous.get(id)
    if (!before || (before !== row && !sameAccountInstance(before, row))) return false
  }
  return true
}

export function useAccountBatch(groups: Ref<CookieGroup[]>, collapsed: Ref<Set<string>>) {
  const store = useAccountsStore()
  const toast = useToastStore()
  const batchMode = ref(false)
  // 只记勾选时的实例标识，不保留旧资料和模型统计，也不因同一实例改名而丢掉勾选。
  const selectedIds = shallowReactive(new Map<string, AccountInstance>())
  const batchPreview = shallowRef<{ action: BatchAction; members: Member[]; session: number }>()

  // 历史菜单可直接跳到另一个同 URL 的目录，复用整张表。路由提交后仅清空
  // 本地选择和预览，不中断已确认的批次；原位置 replace 则保留这次操作。
  const router = useRouter()
  function position() {
    const value = router.options.history.state?.position
    return typeof value === 'number' && Number.isSafeInteger(value) ? value : undefined
  }
  let visit = { position: position() }
  watch(router.currentRoute, () => {
    const next = position()
    if (next !== undefined && next === visit.position) return
    visit = { position: next }
    batchPreview.value = undefined
    batchMode.value = false
    selectedIds.clear()
  }, { flush: 'sync' })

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
  // 全选范围变化时让按到一半的点击失效，避免松手时「取消全选」已经变成「全选」。
  const selectAllKey = ref(0)
  watch(visible, (rows, previous) => {
    let replaced = 0
    for (const [id, before] of selectedIds) {
      const row = rows.get(id)
      if (row && sameAccountInstance(before, row)) continue
      selectedIds.delete(id)
      if (row) replaced++
    }
    if (replaced || !sameScope(rows, previous)) selectAllKey.value++
    if (replaced) toast.warning(`${replaced} 个账号的实例已变化，已取消勾选。请重新核对。`)
  })

  function select({ id, edit_instance, created_at }: AccountInstance) {
    selectedIds.set(id, { id, edit_instance, created_at })
  }

  // 列表已经更新、上面的清理还没运行时，也不能用新行代替旧勾选。
  function selectedRow(id: string) {
    const before = selectedIds.get(id)
    const row = visible.value.get(id)
    return before && row && sameAccountInstance(before, row) ? row : undefined
  }

  function toggleBatchMode() {
    if (store.batchAction || batchPreview.value) return
    batchMode.value = !batchMode.value
    selectedIds.clear()
  }

  function toggleSelected(id: string) {
    if (store.batchAction || batchPreview.value) return
    const row = visible.value.get(id)
    if (row && !selectedIds.delete(id)) select(row)
  }

  function selectVisible() {
    if (store.batchAction || batchPreview.value) return
    if (selectedIds.size === visibleCount.value) {
      selectedIds.clear()
    } else {
      for (const row of visible.value.values()) if (!selectedIds.has(row.id)) select(row)
    }
  }

  function previewBatch(action: BatchAction) {
    if (store.batchAction || batchPreview.value || !selectedIds.size) return
    const members: Member[] = []
    for (const id of selectedIds.keys()) {
      const row = selectedRow(id)
      if (!row) return
      members.push(member(row))
    }
    batchPreview.value = { action, members, session: getTokenGeneration() }
  }

  // 轮询更新用量不影响确认；选中对象、分组、启停或待验证状态变化必须重新核对。
  const batchChanged = computed(() => {
    const preview = batchPreview.value
    return !preview || preview.members.length !== selectedIds.size || preview.members.some(before => {
      const row = selectedRow(before.id)
      return !row
        || (Object.keys(before) as (keyof Member)[]).some(k => row[k] !== before[k])
    })
  })

  async function confirmBatch() {
    const preview = batchPreview.value
    if (!preview || batchChanged.value || store.batchAction || preview.session !== getTokenGeneration()) return
    // popstate 先移动历史位置，后完成异步路由守卫。等待期间不能确认旧名单。
    const origin = visit
    if (origin.position === undefined) {
      toast.warning('无法核对当前页面位置，未执行批量操作。请刷新后重试。')
      return
    }
    if (origin.position !== position()) return
    batchPreview.value = undefined
    const completed = await store.runAccountBatch(preview.action, preview.members)
    if (origin !== visit) return // 离开又返回同一位置，也不能清除新勾选。
    // 只保留还在显示的失败项；不要因重试而重复执行已完成的操作。
    for (const id of completed ?? []) selectedIds.delete(id)
  }

  return {
    batchMode, selectedIds, visibleCount, toggleBatchMode, toggleSelected, selectAllKey, selectVisible,
    batchPreview, batchChanged, previewBatch, confirmBatch,
  }
}
