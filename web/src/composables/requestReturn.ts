import { inject, onBeforeUnmount, type InjectionKey } from 'vue'
import { useRoute } from 'vue-router'
import { restoreScroll, type Ready, type ScrollTarget } from './scrollReturn.ts'
import { createHistoryReturns, historyEntry, type HistoryEntry } from './historyEntry.ts'

export const emptyFilters = {
  search: '',
  model: '',
  account_id: '',
  key_id: '',
  result: '',
  protocol: '',
  since: '',
  until: '',
  retried: undefined as string | undefined,
  min_elapsed_ms: undefined as string | undefined,
}

export type RequestOpener = { id: string; active: boolean }

export type LogPosition = { page: number; top: number; reading?: { mark: string; offset: number } }

type Reading = { id: string; started: number; fraction: number }
type Position = { top: number; left: number; needsActive: boolean; historyTop?: number; reading?: Reading }

type Controls = {
  filters: typeof emptyFilters
  shownMinutes: { since: string; until: string }
  advanced: boolean
  autoRefresh: boolean
  opener?: RequestOpener
  logs?: LogPosition
  needsReview: boolean
}

export function createRequestReturn() {
  return createHistoryReturns<Controls & { position: Position; generation: number }>(controls => {
    let size = (controls.opener?.id.length ?? 0) + controls.shownMinutes.since.length + controls.shownMinutes.until.length
    for (const value of Object.values(controls.filters)) size += value?.length ?? 0
    return size + (controls.position.reading?.id.length ?? 0) + (controls.logs?.reading?.mark.length ?? 0)
  })
}

export const requestReturnKey: InjectionKey<ReturnType<typeof createRequestReturn>> = Symbol()

export function useRequestReturn(
  read: () => Controls,
  generation: () => number,
  layout: {
    hasActive: () => boolean
    activeReady: Ready
    historyTop: () => number | undefined
    readingRows: (live: boolean) => {
      count: number
      idAt: (index: number) => string | undefined
      rows: readonly { request_id: string; started_at: number }[]
      edge: number
      box: (id: string) => DOMRect | undefined
    } | undefined
    table: () => HTMLElement | undefined
  },
) {
  const slot = inject(requestReturnKey, null)
  if (!slot) return
  const route = useRoute()
  let source: HistoryEntry | undefined
  let displayed: Ready | undefined
  let pending: { target: ScrollTarget; position: Position; cancel: () => void } | undefined

  // Measure only on departure. A table and a stack of cards can have
  // very different heights, even when the same snapshot is still warm.
  function reading(live: boolean) {
    const list = layout.readingRows(live)
    if (!list) return
    const { rows, edge, box } = list
    let low = 0, high = list.count
    while (low < high) {
      const mid = (low + high) >>> 1
      const id = list.idAt(mid)
      if (!id) return
      const rect = box(id)
      if (!rect || !rect.height) return
      if (rect.bottom <= edge) low = mid + 1
      else if (rect.top > edge) high = mid
      else {
        const row = rows.find(item => item.request_id === id)
        if (row) return { id, started: row.started_at, fraction: (edge - rect.top) / rect.height }
        return
      }
    }
  }

  function readingTop(mark: Reading, live: boolean) {
    const list = layout.readingRows(live)
    // Only validated lists with distinct IDs can be displayed. A missing
    // row (including one pushed onto another page) keeps the section offset.
    if (!list?.rows.some(row => row.request_id === mark.id && row.started_at === mark.started)) return
    const rect = list.box(mark.id)
    if (!rect || rect.height < 1) return
    // At either edge a subpixel can round onto the neighbouring row.
    // Clamp to scroll positions inside this row, not to its bottom border.
    const start = window.scrollY + rect.top - list.edge
    const last = Math.ceil(start + rect.height) - 1
    return Math.max(Math.ceil(start), Math.min(last, start + rect.height * mark.fraction))
  }

  // A failed or unfinished page turn still shows the previous page. Never
  // attach its offset to the new URL, or lose a pending target on quick Forward.
  function position(opener?: RequestOpener): Position {
    if (pending?.target.top !== undefined) return pending.position
    if (!displayed?.()) return { top: 0, left: 0, needsActive: false }
    const top = window.scrollY
    const left = layout.table()?.scrollLeft ?? 0
    if (!top) return { top, left, needsActive: false }
    // Use the outgoing DOM, not the destination filters. A deep history
    // visit is independent of the live panel, even if there was none on
    // this visit and another entry now shows one above the same rows.
    const historyTop = layout.historyTop()
    if (historyTop !== undefined && historyTop <= 0)
      return { top, left, needsActive: false, historyTop, reading: opener ? undefined : reading(false) }
    const needsActive = layout.hasActive()
    return { top, left, needsActive, reading: needsActive && !opener ? reading(true) : undefined }
  }
  const capture = () => {
    const controls = read()
    const saved = { ...controls, generation: generation(), position: position(controls.opener) }
    // Never evict a recoverable draft just to remember a row.
    if (source && saved.logs?.reading && !slot.fits(source.path, saved))
      saved.logs = { page: saved.logs.page, top: saved.logs.top }
    if (source && saved.position.reading && !slot.fits(source.path, saved))
      saved.position = { ...saved.position, reading: undefined }
    return saved
  }
  onBeforeUnmount(() => {
    slot.leave(source, capture)
    pending?.cancel()
  })

  // Called before applying URL filters. Vue can reuse this view across
  // history.go(-2), even for two entries with byte-identical URLs.
  return (ready: Ready) => {
    if (route.name !== 'requests') return
    const next = historyEntry(route.fullPath)
    const changed = next && source?.position !== next.position
    const controls = changed ? slot.take(next) : undefined
    if (changed && source) slot.save(source, capture())
    pending?.cancel()
    pending = undefined
    source = next
    displayed = ready
    if (!changed) return

    if (slot.traversing(next)) {
      if (window.scrollY) window.scrollTo({ top: 0 })
      // Two visits can share the same table. Never inherit the outgoing
      // offset while waiting for a different page or a lost entry.
      const table = layout.table()
      if (table?.scrollLeft) table.scrollLeft = 0
      if (controls && (controls.position.top > 0 || controls.position.left) && controls.generation === generation()) {
        const { top, left, needsActive, historyTop, reading } = controls.position
        const target: ScrollTarget = { ...next, top, guardPageFocus: needsActive || historyTop !== undefined || !!left }
        if (left) target.horizontal = { box: layout.table, left }
        // Rebase once, against the actual rendered section. A later live
        // response can then use native anchoring without a second scroll.
        if (reading || historyTop !== undefined) target.resolveTop = () => {
          const row = reading && readingTop(reading, needsActive)
          if (row !== undefined) return row
          if (historyTop === undefined) return top
          const current = layout.historyTop()
          return current === undefined ? top : window.scrollY + current - historyTop
        }
        const checks = needsActive ? [ready, layout.activeReady] : [ready]
        pending = { target, position: controls.position, cancel: restoreScroll(target, checks, generation) }
      }
    }
    return { position: next.position, controls }
  }
}
