import { ref } from 'vue'
import type { Page } from '@/api/operations.ts'
import type { LogEntry } from '@/types'
import { useLatest } from '@/composables/useLatest.ts'
import { errorMessage } from '@/utils/errors.ts'

const emptyPage = () => ({ page: 1, total: 0, items: [] as LogEntry[] })

export function useArchivePager(readPage: (page: number) => Promise<Page<LogEntry>>) {
  const displayed = ref(emptyPage())
  const loading = ref(false)
  const error = ref('')
  const latest = useLatest()
  // 刷新重试最近一次提交的页；前后翻页以实际显示的结果为准。
  let submittedPage = 1

  async function load(page = submittedPage) {
    const isLatest = latest.begin()
    submittedPage = page
    loading.value = true
    try {
      const result = await readPage(page)
      if (!isLatest()) return false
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
    return load(displayed.value.page + delta)
  }

  function clear() {
    latest.invalidate()
    displayed.value = emptyPage()
    loading.value = false
    error.value = ''
    submittedPage = 1
  }

  return { displayed, loading, error, load, turn, clear, invalidate: latest.invalidate }
}
