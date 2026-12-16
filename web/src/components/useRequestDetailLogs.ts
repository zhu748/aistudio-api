import { computed, ref, shallowRef, watch } from 'vue'
import { getTokenGeneration } from '@/api/client.ts'
import type { LogPage } from '@/api/operations.ts'
import type { LogPosition } from '@/composables/requestReturn.ts'
import { alignLog, archiveReading, archiveRow } from '@/components/logs/logViewport.ts'
import { validLogPage } from '@/components/logs/validLogPage.ts'
import { useReadOwner } from '@/composables/useReadOwner.ts'
import { errorMessage } from '@/utils/errors.ts'

// The dialog can still be scaling in. DOM rectangles include its
// transform, while scrollTop (and the saved offset) use layout pixels.
function scale(pane: HTMLElement) {
  return pane.getBoundingClientRect().height / pane.offsetHeight || 1
}

const pageSize = 100
const lastPage = (total: number) => Math.max(1, Math.ceil(total / pageSize))

export function useRequestDetailLogs(
  requestId: () => string,
  isActive: () => boolean,
  readLogs: (params: URLSearchParams, signal: AbortSignal) => Promise<LogPage>,
  finished: () => boolean = () => false,
) {
  // Pages are replaced as a whole. Keep the individual rows immutable.
  const placeholder: LogPage = { items: [], total: 0, page: 1, page_size: pageSize }
  const displayed = shallowRef(placeholder)
  const ready = computed(() => displayed.value !== placeholder)
  const region = ref<HTMLElement>()
  const pages = computed(() => lastPage(displayed.value.total))
  const error = ref('')
  const loading = ref(false)
  const reads = useReadOwner()
  const session = getTokenGeneration()
  const provisional = ref(false)
  let submittedPage = 1
  let pending: LogPosition | undefined

  // Save the visible page, not a failed or unfinished turn. A rapid Forward
  // can leave before either the detail or its log page has arrived.
  function position(): LogPosition | undefined {
    if (!requestId() || session !== getTokenGeneration()) return
    if (pending) return pending
    const page = displayed.value.page
    const pane = region.value
    const top = pane?.scrollTop ?? 0
    if (top > 0 && pane) {
      const hit = archiveReading(pane, pane.children, displayed.value)
      if (hit) return { page, top, reading: { mark: hit.mark, offset: hit.offset / scale(pane) } }
    }
    if (page > 1 || top > 0) return { page, top }
  }

  function cancel() {
    reads.cancel()
    provisional.value = false
    loading.value = false
  }

  function enter(saved?: LogPosition) {
    cancel()
    pending = saved && (saved.page > 1 || saved.top > 0) ? saved : undefined
    submittedPage = saved?.page ?? 1
    displayed.value = placeholder
    error.value = ''
  }

  watch([requestId, isActive], ([id, active], [previousId]) => {
    if (id !== previousId) return enter()
    cancel()
    if (!active) {
      pending = position()
      submittedPage = pending?.page ?? 1
    }
  }, { flush: 'sync' })

  // Either the element or its rows can arrive first. Apply once, even when
  // the retained tab page is still refreshing; never scroll on that late read.
  watch([region, displayed], ([node, page], [, before]) => {
    if (!node || !isActive() || session !== getTokenGeneration()) return
    if (pending && page.total) {
      const saved = pending
      pending = undefined
      const reading = saved.page === page.page && saved.reading
      if (reading) {
        const row = archiveRow(node.children, page, reading.mark)
        if (row) return alignLog(node, row, reading.offset, scale(node))
      }
      node.scrollTop = saved.page === page.page ? saved.top : 0
    } else if (page.page !== before.page) node.scrollTop = 0
  }, { flush: 'post' })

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
          request_id: id, with_running: 'true', with_positions: '1', category: 'model', level: 'DEBUG', order: 'asc',
          page: String(page), page_size: String(pageSize),
        }), signal)
        if (!current()) return
        if (result?.page_size !== pageSize ||
          !validLogPage(result, page, row => row.request_id === id && row.category === 'model')) {
          error.value = '关联日志数据不完整，请刷新重试'
          return
        }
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
        if (!result.total) pending = undefined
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

  function canTurn(delta: -1 | 1) {
    const next = displayed.value.page + delta
    return next >= 1 && next <= pages.value
  }

  function turn(delta: -1 | 1) {
    // 翻页以可见行所属的页为准；刷新则重试最后一次提交的目标。
    if (!loading.value && canTurn(delta)) return load(displayed.value.page + delta)
  }

  return { displayed, ready, pages, loading, error, load, canTurn, turn, region, position, enter }
}
