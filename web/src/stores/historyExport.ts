import { defineStore } from 'pinia'
import { ref, watch } from 'vue'
import { getTokenGeneration } from '@/api/client.ts'
import { operationsApi } from '@/api/operations.ts'
import { useReadOwner } from '@/composables/useReadOwner.ts'
import { errorMessage } from '@/utils/errors.ts'
import { downloadBlob } from '@/utils/requests.ts'
import { useAuthStore } from './auth.ts'
import { useToastStore } from './toast.ts'

// The gateway allows one export at a time. Ordinary navigation leaves the
// requested download running, but an old session must never deliver a file.
export const useHistoryExport = defineStore('historyExport', () => {
  const auth = useAuthStore()
  const toast = useToastStore()
  const reads = useReadOwner()
  const pending = ref(false)
  watch([() => auth.token, () => auth.canAccess], () => {
    reads.cancel()
    pending.value = false
  }, { flush: 'sync' })

  async function start(params: URLSearchParams) {
    if (!auth.canAccess || pending.value) return
    const session = getTokenGeneration()
    const signal = reads.begin()
    if (!signal) return
    const current = () => reads.owns(signal) && getTokenGeneration() === session
    pending.value = true
    try {
      const response = await operationsApi.exportRequests(params, signal)
      if (!current()) return
      downloadBlob(response.blob, `requests-${new Date().toISOString().slice(0, 10)}.json`)
      if (response.truncated) {
        toast.warning(`导出不完整，已下载 ${response.count} / ${response.total} 条记录`)
      } else {
        toast.success(`已导出 ${response.count} / ${response.total} 条记录`)
      }
    } catch (err) {
      if (current()) toast.error(errorMessage(err, '导出失败'))
    } finally {
      if (reads.owns(signal)) {
        reads.finish(signal)
        pending.value = false
      }
    }
  }

  return { pending, start }
})
