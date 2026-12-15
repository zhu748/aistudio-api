import { computed, ref, shallowRef } from 'vue'
import type { LogPage } from '@/api/operations.ts'
import type { LogEntry } from '@/types'
import { validLogPage } from './validLogPage.ts'
import { refreshSuperseded } from '@/composables/usePageRefresh.ts'
import { errorMessage } from '@/utils/errors.ts'

type ReadResult = boolean | typeof refreshSuperseded

// The archive can mix system and model logs. A request link is optional,
// and Go encodes an empty fingerprint list as null on some signature rows.
function archiveRow(row: LogEntry) {
  const meta = row.sig_meta
  const fingerprints = meta?.fingerprints
  return (row.request_id == null || typeof row.request_id === 'string')
    && (row.model == null || typeof row.model === 'string')
    && (row.account_id == null || typeof row.account_id === 'string')
    && (meta == null || (typeof meta === 'object' && !Array.isArray(meta)))
    && (fingerprints == null || (Array.isArray(fingerprints) && fingerprints.every(fp => typeof fp === 'string')))
}

// Rows have no stable ID. Reuse a complete unchanged page only after a
// shallow comparison of every JSON field. Nested metadata is read afresh.
function sameRows(previous: LogPage['items'], next: LogPage['items']) {
  return previous.length === next.length && previous.every((row, index) => {
    const other = next[index]
    const keys = Object.keys(row) as (keyof typeof row)[]
    return keys.length === Object.keys(other).length && keys.every(key => row[key] === other[key])
  })
}

export function useArchivePager<Filters>(
  initial: Filters, readPage: (page: number, filters: Filters, signal: AbortSignal) => Promise<LogPage>,
) {
  const placeholder: LogPage = { page: 1, total: 0, page_size: 100, items: [] }
  const displayed = shallowRef(placeholder)
  const ready = computed(() => displayed.value !== placeholder)
  const loading = ref(false)
  const error = ref('')
  let pending: { controller: AbortController; result: Promise<ReadResult> } | undefined

  function invalidate() {
    const superseded = pending
    pending = undefined
    superseded?.controller.abort()
  }
  // 刷新属于最近提交的完整目标；前后翻页属于实际显示的结果，即使新查询失败。
  let submitted = { page: 1, filters: initial }
  const displayedFilters = shallowRef<Filters>(initial)

  function read(page: number, filters: Filters) {
    invalidate()
    const controller = new AbortController()
    submitted = { page, filters }
    loading.value = true
    const result = readPageResult(page, filters, controller.signal).finally(() => {
      if (pending?.controller === controller) {
        pending = undefined
        loading.value = false
      }
    })
    pending = { controller, result }
    return result
  }

  async function readPageResult(page: number, filters: Filters, signal: AbortSignal): Promise<ReadResult> {
    try {
      for (;;) {
        const result = await readPage(page, filters, signal)
        if (signal.aborted) return refreshSuperseded
        if (!validLogPage(result, page, archiveRow)) {
          error.value = '历史日志数据不完整，请刷新重试'
          return false
        }
        // 轮转后只补读首页。补读也要通过同样的检查，失败时仍可重试原目标。
        if (page > 1 && result.total && !result.items.length) {
          page = 1
          continue
        }
        const { items } = displayed.value
        const rows = sameRows(items, result.items) ? items : result.items
        submitted.page = result.total ? page : 1
        displayedFilters.value = filters
        displayed.value = { ...result, page: submitted.page, items: rows }
        error.value = ''
        return true
      }
    } catch (err) {
      if (signal.aborted) return refreshSuperseded
      error.value = err instanceof SyntaxError ? '历史日志数据不完整，请刷新重试' : errorMessage(err, '历史日志加载失败')
      return false
    }
  }

  async function load(page = submitted.page, filters = submitted.filters) {
    return await read(page, filters) === true
  }

  function refresh() {
    // A refresh joins the submitted read, including any rollover correction.
    return pending?.result ?? read(submitted.page, submitted.filters)
  }

  function turn(delta: -1 | 1) {
    return load(displayed.value.page + delta, displayedFilters.value)
  }

  function clear(filters: Filters) {
    invalidate()
    submitted = { page: 1, filters }
    displayedFilters.value = filters
    displayed.value = placeholder
    loading.value = false
    error.value = ''
  }

  // With no rows there is no displayed page to revisit. Keep the last
  // submitted target (including an unfinished read), not a later draft.
  function returnTarget() {
    return displayed.value.items.length ? { page: displayed.value.page, filters: displayedFilters.value } : submitted
  }

  return { displayed, displayedFilters, ready, loading, error, load, refresh, turn, clear, invalidate, returnTarget }
}
