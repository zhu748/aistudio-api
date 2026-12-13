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
    remember(page: HistoryPage, session: number, generation: number, readAt: number) {
      clear()
      const { items, scope, total, page: number, page_size } = page
      if (items.length === 0 || items.length > maxRows) return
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
      if (owns(generation)) return snapshot?.restore(position, session, generation)
    },
    remember(page: HistoryPage, generation: number, readAt: number) {
      if (owns(generation)) snapshot?.remember(page, session, generation, readAt)
    },
  }
}
