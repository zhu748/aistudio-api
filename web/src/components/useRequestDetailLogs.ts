import { computed, onScopeDispose, ref, watch } from 'vue'
import type { Page } from '@/api/operations.ts'
import type { LogEntry } from '@/types'
import { errorMessage } from '@/utils/errors.ts'

const pageSize = 100
const lastPage = (total: number) => Math.max(1, Math.ceil(total / pageSize))
const emptyPage = (): Page<LogEntry> => ({ items: [], total: 0, page: 1, page_size: pageSize })

export function useRequestDetailLogs(
  requestId: () => string,
  isActive: () => boolean,
  readLogs: (params: URLSearchParams, signal: AbortSignal) => Promise<Page<LogEntry>>,
) {
  const displayed = ref(emptyPage())
  const pages = computed(() => lastPage(displayed.value.total))
  const error = ref('')
  const loading = ref(false)
  let pending: AbortController | undefined
  let attached = true
  let submittedPage = 1

  function abortPending() {
    pending?.abort()
    pending = undefined
  }

  watch([requestId, isActive], ([id], [previousId]) => {
    abortPending()
    loading.value = false
    if (id !== previousId) {
      displayed.value = emptyPage()
      submittedPage = 1
      error.value = ''
    }
  }, { flush: 'sync' })
  onScopeDispose(() => {
    attached = false
    abortPending()
  })

  async function load(page = submittedPage) {
    const id = requestId()
    if (!attached || !id || !isActive()) return
    abortPending()
    const controller = new AbortController()
    pending = controller
    const isLatest = () => pending === controller
    loading.value = true
    try {
      for (;;) {
        submittedPage = page
        const result = await readLogs(new URLSearchParams({
          request_id: id, category: 'model', level: 'DEBUG', order: 'asc',
          page: String(page), page_size: String(pageSize),
        }), controller.signal)
        if (!isLatest()) return
        // 归档可能已轮转。重读有效的末页，不把空的越界响应标作该页的内容。
        const last = lastPage(result.total)
        if (result.total && page > last) {
          page = last
          continue
        }
        displayed.value = result.total ? result : emptyPage()
        submittedPage = displayed.value.page
        error.value = ''
        return
      }
    } catch (err) {
      if (isLatest()) error.value = errorMessage(err, '关联日志加载失败')
    } finally {
      if (isLatest()) {
        pending = undefined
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
