import type { LogPage } from '@/api/operations.ts'
import type { LogEntry } from '@/types'

// Archive and memory both count the matches in the snapshot they can read.
// A partial archive omits unavailable files *before* counting. A short last
// page, an empty page past the end and repeated identical rows are valid.
export function validLogPage(result: LogPage, page: number, accepts: (row: LogEntry) => boolean) {
  if (result?.page !== page) return false
  const pageSize = result.page_size
  if (!Number.isInteger(pageSize) || pageSize < 1 || pageSize > 500) return false
  const { items, total, source, partial, dropped, sampled_running } = result
  if (!Number.isSafeInteger(total) || total < 0 || !Array.isArray(items)) return false
  const expected = Math.min(pageSize, Math.max(0, total - (page - 1) * pageSize))
  return items.length === expected
    && (!('count' in result) || result.count === expected)
    && (!('ok' in result) || result.ok === true)
    && (!('total_truncated' in result) || result.total_truncated === false)
    && (source === undefined || source === 'archive' || source === 'memory')
    && (partial === undefined || typeof partial === 'boolean')
    && (dropped === undefined || (Number.isSafeInteger(dropped) && dropped >= 0))
    && (source !== 'memory' || (!partial && !dropped))
    && (sampled_running === undefined || typeof sampled_running === 'boolean')
    && items.every(row => typeof row?.ts === 'string' && typeof row.level === 'string'
      && typeof row.message === 'string' && accepts(row))
}
