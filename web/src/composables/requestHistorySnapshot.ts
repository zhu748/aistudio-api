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
  readAt: number
  page: HistoryPage
}

const maxAgeMs = 120_000
const maxRows = 50
const maxTextLength = 64 * 1024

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
    remember(page: HistoryPage, session: number, generation: number, readAt: number, account?: string) {
      clear()
      const { items, scope, total, page: number, page_size } = page
      // An empty account-only first page can answer the recent-calls
      // preview too. Never present it as a saved list in the requests view.
      if (scope.length > maxTextLength || items.length > maxRows) return
      if (!items.length && (!account || number !== 1 || total !== 0 || scope !== JSON.stringify({ account_id: account }))) return
      const rows = items.map(displayRow)
      let textLength = scope.length
      for (const row of rows) {
        for (const field of Object.values(row)) {
          if (typeof field === 'string') textLength += field.length
          else if (field != null && typeof field !== 'number' && typeof field !== 'boolean') return
        }
        if (textLength > maxTextLength) return
      }
      current = { session, generation, readAt, page: { scope, total, page: number, page_size, items: rows } }
      expiration = setTimeout(clear, maxAgeMs)
    },
    restore(position: Position, session: number, generation: number, now = Date.now()) {
      if (!current) return
      if (current.session !== session || current.generation !== generation || now - current.readAt >= maxAgeMs) {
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
      const saved = snapshot?.restore(position, session, generation)
      if (saved?.page.items.length) return saved
    },
    recent(id: string, generation: number, leftAt: number) {
      if (!owns(generation)) return
      const position = { scope: JSON.stringify({ account_id: id }), page: 1 }
      const saved = snapshot?.restore(position, session, generation)
      if (!saved || saved.readAt < leftAt) return
      const { items, total } = saved.page
      const rows = items.slice(0, 5)
      if (rows.length === Math.min(total, 5) && rows.every(row => row.account_id === id)) return rows
    },
    remember(page: HistoryPage, generation: number, readAt: number, account?: string) {
      if (owns(generation)) snapshot?.remember(page, session, generation, readAt, account)
    },
  }
}
