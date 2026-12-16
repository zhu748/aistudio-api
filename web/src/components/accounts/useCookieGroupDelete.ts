import { onScopeDispose, shallowRef } from 'vue'
import { getTokenGeneration } from '@/api/client.ts'
import { accountsApi, type CookieGroupPreview } from '@/api/accounts.ts'
import { useReadOwner } from '@/composables/useReadOwner.ts'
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
  const groupDelete = shallowRef<{ id: string; session: number; preview?: CookieGroupPreview } | null>(null)
  // An abandoned GET can keep a new preview for the same URL waiting for headers.
  const reads = useReadOwner()
  let deletingGroup = false
  function cancelGroupDelete() {
    reads.cancel()
    groupDelete.value = null
  }
  onScopeDispose(cancelGroupDelete)

  async function previewGroupDelete(id: string) {
    if (groupDelete.value || deletingGroup) return
    const signal = reads.begin()
    if (!signal) return
    const target = { id, session: getTokenGeneration() }
    groupDelete.value = target
    try {
      const preview = await accountsApi.previewCookieGroup(id, signal)
      if (!reads.owns(signal)) return
      if (target.session !== getTokenGeneration()) return cancelGroupDelete()
      if (!isCookieGroupPreview(preview)) {
        throw new Error('无法核对凭据组成员，未执行删除')
      }
      groupDelete.value = { ...target, preview }
    } catch (err) {
      if (!reads.owns(signal)) return
      groupDelete.value = null
      if (target.session === getTokenGeneration()) toast.error(errorMessage(err, '无法核对凭据组成员，未执行删除'))
    } finally {
      reads.finish(signal)
    }
  }

  async function confirmGroupDelete() {
    const target = groupDelete.value
    if (!target?.preview || deletingGroup) return
    groupDelete.value = null
    if (target.session !== getTokenGeneration()) return
    deletingGroup = true
    try {
      await accountsStore.deleteCookieGroup(target.id, target.preview)
    } finally {
      deletingGroup = false
    }
  }

  return { groupDelete, previewGroupDelete, confirmGroupDelete, cancelGroupDelete }
}
