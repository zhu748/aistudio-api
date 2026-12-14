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

type Controls = {
  filters: typeof emptyFilters
  shownMinutes: { since: string; until: string }
  advanced: boolean
  autoRefresh: boolean
  opener: string
  needsReview: boolean
}

export function createRequestReturn() {
  return createHistoryReturns<Controls & { top: number; generation: number }>(controls => {
    let size = controls.opener.length + controls.shownMinutes.since.length + controls.shownMinutes.until.length
    for (const value of Object.values(controls.filters)) size += value?.length ?? 0
    return size
  })
}

export const requestReturnKey: InjectionKey<ReturnType<typeof createRequestReturn>> = Symbol()

export function useRequestReturn(read: () => Controls, generation: () => number) {
  const slot = inject(requestReturnKey, null)
  if (!slot) return
  const route = useRoute()
  let source: HistoryEntry | undefined
  let displayed: Ready | undefined
  let pending: { target: ScrollTarget; cancel: () => void } | undefined

  // A failed or unfinished page turn still shows the previous page. Never
  // attach its offset to the new URL, or lose a pending target on quick Forward.
  const capture = () => ({
    ...read(), generation: generation(),
    top: pending?.target.top ?? (displayed?.() ? window.scrollY : 0),
  })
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
      if (controls && controls.top > 0 && controls.generation === generation()) {
        const target = { ...next, top: controls.top }
        pending = { target, cancel: restoreScroll(target, [ready], generation) }
      }
    }
    return { position: next.position, controls }
  }
}
