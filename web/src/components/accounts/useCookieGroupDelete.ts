import { onScopeDispose, shallowRef } from 'vue'
import { accountsApi, type CookieGroupPreview } from '@/api/accounts.ts'
import { useAccountsStore } from '@/stores/accounts.ts'
import { useToastStore } from '@/stores/toast.ts'
import { errorMessage } from '@/utils/errors.ts'

function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === 'object' && value !== null && !Array.isArray(value)
}

function isCookieGroupPreview(value: unknown): value is CookieGroupPreview {
  if (!isRecord(value)) return false
  const { revision, members } = value
  if (typeof revision !== 'string' || !/^[a-f0-9]{64}$/.test(revision)
    || !Array.isArray(members) || !members.length) return false

  const ids = new Set<string>()
  for (const member of members) {
    if (!isRecord(member)) return false
    const { id, name } = member
    if (typeof id !== 'string' || !id.trim() || typeof name !== 'string' || ids.has(id)) return false
    ids.add(id)
  }
  return true
}

export function useCookieGroupDelete() {
  const accountsStore = useAccountsStore()
  const toast = useToastStore()
  // Keep the read and confirmation tied to one opening, not to the filtered table
  // or a response from a dismissed dialog (even if it was for this same group).
  const groupDelete = shallowRef<{ id: string; preview?: CookieGroupPreview } | null>(null)
  let deletingGroup = false
  function cancelGroupDelete() {
    groupDelete.value = null
  }
  onScopeDispose(cancelGroupDelete)

  async function previewGroupDelete(id: string) {
    if (groupDelete.value || deletingGroup) return
    const target = { id }
    groupDelete.value = target
    try {
      const preview = await accountsApi.previewCookieGroup(id)
      if (groupDelete.value !== target) return
      if (!isCookieGroupPreview(preview)) {
        throw new Error('无法核对凭据组成员，未执行删除')
      }
      groupDelete.value = { id, preview }
    } catch (err) {
      if (groupDelete.value !== target) return
      groupDelete.value = null
      toast.error(errorMessage(err, '无法核对凭据组成员，未执行删除'))
    }
  }

  async function confirmGroupDelete() {
    const target = groupDelete.value
    if (!target?.preview || deletingGroup) return
    groupDelete.value = null
    deletingGroup = true
    try {
      await accountsStore.deleteCookieGroup(target.id, target.preview.revision)
    } finally {
      deletingGroup = false
    }
  }

  return { groupDelete, previewGroupDelete, confirmGroupDelete, cancelGroupDelete }
}
