import { computed, ref, watch } from 'vue'
import { getTokenGeneration } from '@/api/client.ts'
import type { LogPage } from '@/api/operations.ts'
import { useReadOwner } from '@/composables/useReadOwner.ts'
import { errorMessage } from '@/utils/errors.ts'

const pageSize = 100
const lastPage = (total: number) => Math.max(1, Math.ceil(total / pageSize))
const emptyPage = (): LogPage => ({ items: [], total: 0, page: 1, page_size: pageSize })

export function useRequestDetailLogs(
  requestId: () => string,
  isActive: () => boolean,
  readLogs: (params: URLSearchParams, signal: AbortSignal) => Promise<LogPage>,
  finished: () => boolean = () => false,
) {
  const displayed = ref(emptyPage())
  const pages = computed(() => lastPage(displayed.value.total))
  const error = ref('')
  const loading = ref(false)
  const reads = useReadOwner()
  const session = getTokenGeneration()
  const provisional = ref(false)
  let submittedPage = 1

  watch([requestId, isActive], ([id], [previousId]) => {
    reads.cancel()
    provisional.value = false
    loading.value = false
    if (id !== previousId) {
      displayed.value = emptyPage()
      submittedPage = 1
      error.value = ''
    }
  }, { flush: 'sync' })

  // The log page and detail can arrive in either order. Only the latest
  // successful read may trigger a check, never a retained page after failure.
  watch(() => provisional.value && finished(), ready => {
    if (ready) void load()
  })

  async function load(page = submittedPage) {
    const id = requestId()
    if (!id || !isActive() || session !== getTokenGeneration()) return
    const signal = reads.begin()
    if (!signal) return
    const current = () => reads.owns(signal) && session === getTokenGeneration()
    provisional.value = false
    loading.value = true
    try {
      for (;;) {
        submittedPage = page
        const afterFinish = finished()
        const result = await readLogs(new URLSearchParams({
          request_id: id, with_running: 'true', category: 'model', level: 'DEBUG', order: 'asc',
          page: String(page), page_size: String(pageSize),
        }), signal)
        if (!current()) return
        if (afterFinish && result.sampled_running === true) {
          error.value = '关联日志仍是执行中快照，请刷新重试'
          return
        }
        // 归档可能已轮转。重读有效的末页，不把空的越界响应标作该页的内容。
        const last = lastPage(result.total)
        if (result.total && page > last) {
          page = last
          continue
        }
        displayed.value = result.total ? result : { ...result, page: 1 }
        submittedPage = displayed.value.page
        error.value = ''
        provisional.value = result.sampled_running === true
        return
      }
    } catch (err) {
      if (current()) error.value = errorMessage(err, '关联日志加载失败')
    } finally {
      if (reads.owns(signal)) {
        reads.finish(signal)
        loading.value = false
      }
    }
  }

  function turn(delta: -1 | 1) {
    // 翻页以可见行所属的页为准；刷新则重试最后一次提交的目标。
    const next = displayed.value.page + delta
    if (!loading.value && next >= 1 && next <= pages.value) return load(next)
  }

  return { displayed, pages, loading, error, load, turn }
}
