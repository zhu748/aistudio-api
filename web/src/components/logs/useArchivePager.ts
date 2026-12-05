import { ref } from 'vue'
import type { Page } from '@/api/operations.ts'
import type { LogEntry } from '@/types'
import { refreshSuperseded } from '@/composables/usePageRefresh.ts'
import { useLatest } from '@/composables/useLatest.ts'
import { errorMessage } from '@/utils/errors.ts'

const emptyPage = () => ({ page: 1, total: 0, items: [] as LogEntry[] })

export function useArchivePager<Filters>(
  initial: Filters, readPage: (page: number, filters: Filters) => Promise<Page<LogEntry>>,
) {
  const displayed = ref(emptyPage())
  const loading = ref(false)
  const error = ref('')
  const latest = useLatest()
  // 刷新属于最近提交的完整目标；前后翻页属于实际显示的结果，即使新查询失败。
  let submitted = { page: 1, filters: initial }
  let displayedFilters = initial

  async function read(page: number, filters: Filters) {
    const isLatest = latest.begin()
    submitted = { page, filters }
    loading.value = true
    try {
      let result = await readPage(page, filters)
      if (!isLatest()) return refreshSuperseded
      if (result.page > 1 && (result.page - 1) * result.page_size >= result.total) {
        // 轮转后末页可能再次消失。只补读首页；确认零条时无需再读。
        result = result.total === 0 ? { ...result, page: 1 } : await readPage(1, filters)
        if (!isLatest()) return refreshSuperseded
        submitted.page = 1
      }
      displayedFilters = filters
      displayed.value = result
      error.value = ''
      return true
    } catch (err) {
      if (!isLatest()) return refreshSuperseded
      error.value = errorMessage(err, '历史日志加载失败')
      return false
    } finally {
      if (isLatest()) loading.value = false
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
    latest.invalidate()
    submitted = { page: 1, filters }
    displayedFilters = filters
    displayed.value = emptyPage()
    loading.value = false
    error.value = ''
  }

  return { displayed, loading, error, load, refresh, turn, clear, invalidate: latest.invalidate }
}
