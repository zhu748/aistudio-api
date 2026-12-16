import { inject, onScopeDispose, provide, watch, type InjectionKey } from 'vue'
import { getTokenGeneration } from '@/api/client.ts'
import type { Page, RequestSummary } from '@/api/operations.ts'

export type RequestHistoryRow = Pick<RequestSummary,
  'request_id' | 'started_at' | 'model' | 'protocol' | 'is_stream' | 'account_name' |
  'account_id' | 'result' | 'status_code' | 'delivery_state' | 'first_byte_ms' |
  'elapsed_ms' | 'attempt_count' | 'total_tokens'
>

type Position = { scope: string; page: number }
type HistoryPage = Page<RequestHistoryRow> & Pick<Position, 'scope'>
type Snapshot = {
  session: number
  generation: number
  startedAt: number
  readAt: number
  page: HistoryPage
  confirmed?: RequestHistoryRow
}

// Limit reuse of a different scope to one normal page polling interval.
export const historyPollMs = 10_000
const globalFirst = { scope: '{}', page: 1 }
const maxAgeMs = 120_000
const maxRows = 50
export const recentLimit = 5
const maxTextLength = 64 * 1024

// A broken resumable run can still expire. Only accept ordinary rows
// or terminal receipts, never a pending result from an older journal.
function settled({ result, delivery_state }: RequestHistoryRow) {
  return result && result !== 'awaiting_delivery' && result !== 'running' &&
    (delivery_state == null || delivery_state === 'delivered' || delivery_state === 'expired')
}

// A missing page or a short read with a positive total is not an empty result.
export function isEmptyHistoryPage({ page, page_size, total, items }: HistoryPage) {
  return page === 1 && Number.isSafeInteger(page_size) && page_size > 0 &&
    total === 0 && Array.isArray(items) && items.length === 0
}

function displayRow({
  request_id, started_at, model, protocol, is_stream, account_name, account_id,
  result, status_code, delivery_state, first_byte_ms, elapsed_ms, attempt_count, total_tokens,
}: RequestHistoryRow): RequestHistoryRow {
  return {
    request_id, started_at, model, protocol, is_stream, account_name, account_id,
    result, status_code, delivery_state, first_byte_ms, elapsed_ms, attempt_count, total_tokens,
  }
}

// One small, immutable display snapshot. Never retain responses, payloads,
// filters' suggestions, credentials, or in-flight/expanded request records.
export function createRequestHistorySnapshot() {
  let current: Snapshot | undefined
  let expiration: ReturnType<typeof setTimeout> | undefined
  function clear() {
    clearTimeout(expiration)
    current = undefined
    expiration = undefined
  }
  return {
    clear,
    remember(page: HistoryPage, session: number, generation: number, readAt: number, startedAt = readAt) {
      clear()
      const { items, scope, total, page: number, page_size } = page
      if (scope.length > maxTextLength || !Array.isArray(items) || items.length > maxRows) return
      if (!items.length && !isEmptyHistoryPage(page)) return
      const rows = items.map(displayRow)
      let textLength = scope.length
      for (const row of rows) {
        for (const field of Object.values(row)) {
          if (typeof field === 'string') textLength += field.length
          else if (field != null && typeof field !== 'number' && typeof field !== 'boolean') return
        }
        if (textLength > maxTextLength) return
      }
      current = { session, generation, startedAt, readAt, page: { scope, total, page: number, page_size, items: rows } }
      expiration = setTimeout(clear, maxAgeMs)
    },
    restore(position: Position, session: number, generation: number, now = Date.now()) {
      if (!current) return
      const age = now - current.readAt
      if (current.session !== session || current.generation !== generation || age < 0 || age >= maxAgeMs) {
        clear()
        return
      }
      if (current.page.scope === position.scope && current.page.page === position.page) return current
    },
  }
}

type ProvidedSnapshot = ReturnType<typeof createRequestHistorySnapshot> & {
  canAccess: () => boolean
  generation: () => number
}
const snapshotKey: InjectionKey<ProvidedSnapshot> = Symbol()

export function provideRequestHistorySnapshot(token: () => string, canAccess: () => boolean, generation: () => number) {
  const snapshot = createRequestHistorySnapshot()
  watch([token, canAccess, generation], snapshot.clear, { flush: 'sync' })
  onScopeDispose(snapshot.clear)
  provide(snapshotKey, { ...snapshot, canAccess, generation })
}

export function useRequestHistorySnapshot() {
  const snapshot = inject(snapshotKey, null)
  const session = getTokenGeneration()
  function owns(generation: number) {
    return snapshot?.canAccess() && getTokenGeneration() === session && snapshot.generation() === generation
  }
  return {
    restore(position: Position, generation: number) {
      if (!owns(generation)) return
      return snapshot?.restore(position, session, generation)
    },
    // Keep only a one-use reference to an existing display row, never the
    // detail, the matcher (which closes over the dialog), or a second list.
    confirmRecent(generation: number, matches?: (row: RequestHistoryRow) => boolean) {
      if (!owns(generation)) return
      const saved = snapshot?.restore(globalFirst, session, generation)
      if (saved) saved.confirmed = matches && saved.page.items.find(matches)
    },
    recent(id: string, generation: number, leftAt: number, requestId?: string | null) {
      if (!owns(generation)) return
      const position = { scope: JSON.stringify({ account_id: id }), page: 1 }
      const saved = snapshot?.restore(position, session, generation)
      if (!saved) {
        const now = Date.now()
        const first = snapshot?.restore(globalFirst, session, generation, now)
        if (!first?.confirmed) return
        const checked = first.confirmed
        first.confirmed = undefined
        if (first.readAt <= leftAt || first.startedAt < leftAt || first.startedAt > first.readAt ||
          now - first.startedAt >= historyPollMs || checked.request_id !== requestId ||
          !id || id === '__unassigned__' || checked.account_id !== id) return
        // QuerySummaryPage orders both scopes by started_at DESC, request_id
        // DESC. Only a full prefix proves the five most recent calls; the
        // global count is never an account count. Recheck unsettled receipts.
        const { items, page_size, total } = first.page
        if (items.length !== Math.min(page_size, total)) return
        const rows = items.filter(row => row.account_id === id).slice(0, recentLimit)
        if (rows.length === recentLimit && rows.includes(checked) && rows.every(settled)) return rows
        return
      }
      if (saved.readAt < leftAt) return
      const { items, total } = saved.page
      const rows = items.slice(0, recentLimit)
      if (rows.length === Math.min(total, recentLimit) && rows.every(row => row.account_id === id)) return rows
    },
    remember(page: HistoryPage, generation: number, readAt: number, startedAt = readAt) {
      if (owns(generation)) snapshot?.remember(page, session, generation, readAt, startedAt)
    },
  }
}
