import { ref, shallowRef } from 'vue'
import type { Page } from '@/api/operations.ts'
import type { LogEntry } from '@/types'
import { refreshSuperseded } from '@/composables/usePageRefresh.ts'
import { errorMessage } from '@/utils/errors.ts'

const emptyPage = () => ({ page: 1, total: 0, items: [] as LogEntry[] })

export function useArchivePager<Filters>(
  initial: Filters, readPage: (page: number, filters: Filters, signal: AbortSignal) => Promise<Page<LogEntry>>,
) {
  const displayed = shallowRef(emptyPage())
  const loading = ref(false)
  const error = ref('')
  let pending: AbortController | undefined

  function invalidate() {
    const superseded = pending
    pending = undefined
    superseded?.abort()
  }
  // 刷新属于最近提交的完整目标；前后翻页属于实际显示的结果，即使新查询失败。
  let submitted = { page: 1, filters: initial }
  let displayedFilters = initial

  async function read(page: number, filters: Filters) {
    invalidate()
    const controller = new AbortController()
    const { signal } = controller
    pending = controller
    submitted = { page, filters }
    loading.value = true
    try {
      let result = await readPage(page, filters, signal)
      if (signal.aborted) return refreshSuperseded
      if (result.page > 1 && (result.page - 1) * result.page_size >= result.total) {
        // 轮转后末页可能再次消失。只补读首页；确认零条时无需再读。
        result = result.total === 0 ? { ...result, page: 1 } : await readPage(1, filters, signal)
        if (signal.aborted) return refreshSuperseded
        submitted.page = 1
      }
      displayedFilters = filters
      displayed.value = result
      error.value = ''
      return true
    } catch (err) {
      if (signal.aborted) return refreshSuperseded
      error.value = errorMessage(err, '历史日志加载失败')
      return false
    } finally {
      if (!signal.aborted) {
        pending = undefined
        loading.value = false
      }
    }
  }

  async function load(page = submitted.page, filters = submitted.filters) {
    return await read(page, filters) === true
  }

  function refresh() {
    return read(submitted.page, submitted.filters)
  }

  function turn(delta: -1 | 1) {
    return load(displayed.value.page + delta, displayedFilters)
  }

  function clear(filters: Filters) {
    invalidate()
    submitted = { page: 1, filters }
    displayedFilters = filters
    displayed.value = emptyPage()
    loading.value = false
    error.value = ''
  }

  return { displayed, loading, error, load, refresh, turn, clear, invalidate }
}
