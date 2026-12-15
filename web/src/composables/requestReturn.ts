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

export type LogPosition = { page: number; top: number }

type Position = { top: number; left: number; needsActive: boolean; historyTop?: number }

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
    return size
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
    table: () => HTMLElement | undefined
  },
) {
  const slot = inject(requestReturnKey, null)
  if (!slot) return
  const route = useRoute()
  let source: HistoryEntry | undefined
  let displayed: Ready | undefined
  let pending: { target: ScrollTarget; position: Position; cancel: () => void } | undefined

  // A failed or unfinished page turn still shows the previous page. Never
  // attach its offset to the new URL, or lose a pending target on quick Forward.
  function position(): Position {
    if (pending?.target.top !== undefined) return pending.position
    if (!displayed?.()) return { top: 0, left: 0, needsActive: false }
    const top = window.scrollY
    const left = layout.table()?.scrollLeft ?? 0
    if (!top) return { top, left, needsActive: false }
    // Use the outgoing DOM, not the destination filters. A deep history
    // visit is independent of the live panel, even if there was none on
    // this visit and another entry now shows one above the same rows.
    const historyTop = layout.historyTop()
    return historyTop !== undefined && historyTop <= 0
      ? { top, left, needsActive: false, historyTop }
      : { top, left, needsActive: layout.hasActive() }
  }
  const capture = () => ({ ...read(), generation: generation(), position: position() })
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
        const { top, left, needsActive, historyTop } = controls.position
        const target: ScrollTarget = { ...next, top, guardPageFocus: needsActive || historyTop !== undefined || !!left }
        if (left) target.horizontal = { box: layout.table, left }
        // Rebase once, against the actual rendered section. A later live
        // response can then use native anchoring without a second scroll.
        if (historyTop !== undefined) target.resolveTop = () => {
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
