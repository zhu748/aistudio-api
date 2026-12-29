import type { LogPage } from '@/api/operations.ts'
import type { LogEntry } from '@/types'

// Both log views can mix system and model logs. A request link is optional,
// and Go encodes an empty fingerprint list as null on some signature rows.
export function validLogFields(row: LogEntry) {
  const meta = row.sig_meta
  const fingerprints = meta?.fingerprints
  return (row.request_id == null || typeof row.request_id === 'string')
    && (row.model == null || typeof row.model === 'string')
    && (row.account_id == null || typeof row.account_id === 'string')
    && (meta == null || (typeof meta === 'object' && !Array.isArray(meta)))
    && (fingerprints == null || (Array.isArray(fingerprints) && fingerprints.every(fp => typeof fp === 'string')))
}

// Both live snapshots and individual events must be safe for the same renderer.
export function validLiveLog(row: LogEntry & { ring_seq?: number }) {
  const pos = row?.ring_seq
  return typeof row?.ts === 'string' && typeof row.message === 'string'
    && (row.level === undefined || typeof row.level === 'string')
    && (row.name == null || typeof row.name === 'string')
    && (row.stage == null || typeof row.stage === 'string')
    && (row.category == null || typeof row.category === 'string')
    && (pos === undefined || (Number.isSafeInteger(pos) && pos > 0))
    && validLogFields(row)
}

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
