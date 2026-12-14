import { ref, watch } from 'vue'
import { ApiError } from '@/api/client.ts'
import type { RequestRecord } from '@/api/operations.ts'
import { useReadOwner } from '@/composables/useReadOwner.ts'
import { errorMessage } from '@/utils/errors.ts'

export function useRequestDetailRecord(
  requestId: () => string,
  readDetail: (id: string, signal: AbortSignal) => Promise<RequestRecord>,
) {
  const record = ref<RequestRecord | null>(null)
  const loading = ref(false)
  const error = ref('')
  const reads = useReadOwner()

  let pending: Promise<void> | undefined
  function load() {
    pending = readRecord()
    return pending
  }

  async function readRecord() {
    const id = requestId()
    if (!id) return
    const signal = reads.begin()
    if (!signal) return
    loading.value = true
    try {
      const next = await readDetail(id, signal)
      if (!reads.owns(signal)) return
      record.value = next
      error.value = ''
    } catch (err) {
      if (!reads.owns(signal)) return
      // 只有详情接口的 404 表示当前快照已不存在；临时错误保留上次读到的记录。
      if (err instanceof ApiError && err.status === 404) record.value = null
      error.value = errorMessage(err, '详情加载失败')
    } finally {
      if (reads.owns(signal)) {
        reads.finish(signal)
        loading.value = false
      }
    }
  }

  function resetAndLoad() {
    reads.cancel()
    record.value = null
    error.value = ''
    if (requestId()) void load()
    else loading.value = false
  }

  watch(requestId, resetAndLoad, { immediate: true, flush: 'sync' })

  const initialRead = () => !record.value && loading.value ? pending : undefined
  return { record, loading, error, load, resetAndLoad, initialRead }
}
