import { ref, watch } from 'vue'
import { ApiError } from '@/api/client.ts'
import type { RequestRecord } from '@/api/operations.ts'
import { useLatest } from '@/composables/useLatest.ts'
import { errorMessage } from '@/utils/errors.ts'

export function useRequestDetailRecord(
  requestId: () => string,
  readDetail: (id: string) => Promise<RequestRecord>,
) {
  const record = ref<RequestRecord | null>(null)
  const loading = ref(false)
  const error = ref('')
  const latest = useLatest()

  async function load() {
    const id = requestId()
    if (!id) return
    const isLatest = latest.begin()
    loading.value = true
    try {
      const next = await readDetail(id)
      if (!isLatest()) return
      record.value = next
      error.value = ''
    } catch (err) {
      if (!isLatest()) return
      // 只有详情接口的 404 表示当前快照已不存在；临时错误保留上次读到的记录。
      if (err instanceof ApiError && err.status === 404) record.value = null
      error.value = errorMessage(err, '详情加载失败')
    } finally {
      if (isLatest()) loading.value = false
    }
  }

  watch(requestId, (id, _, onCleanup) => {
    onCleanup(latest.invalidate)
    record.value = null
    error.value = ''
    if (id) void load()
    else loading.value = false
  }, { immediate: true, flush: 'sync' })

  return { record, loading, error, load }
}
