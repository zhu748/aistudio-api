import { ref } from 'vue'
import type { Page } from '@/api/operations.ts'
import type { LogEntry } from '@/types'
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

  async function load(page = submitted.page, filters = submitted.filters) {
    const isLatest = latest.begin()
    submitted = { page, filters }
    loading.value = true
    try {
      const result = await readPage(page, filters)
      if (!isLatest()) return false
      displayedFilters = filters
      displayed.value = result
      error.value = ''
      return true
    } catch (err) {
      if (isLatest()) error.value = errorMessage(err, '历史日志加载失败')
      return false
    } finally {
      if (isLatest()) loading.value = false
    }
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

  return { displayed, loading, error, load, turn, clear, invalidate: latest.invalidate }
}
