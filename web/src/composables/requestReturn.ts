import { inject, onBeforeUnmount, type InjectionKey } from 'vue'
import { useRoute } from 'vue-router'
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
  return createHistoryReturns<Controls>(controls => {
    let size = controls.opener.length + controls.shownMinutes.since.length + controls.shownMinutes.until.length
    for (const value of Object.values(controls.filters)) size += value?.length ?? 0
    return size
  })
}

export const requestReturnKey: InjectionKey<ReturnType<typeof createRequestReturn>> = Symbol()

export function useRequestReturn(read: () => Controls) {
  const slot = inject(requestReturnKey, null)
  if (!slot) return
  const route = useRoute()
  let source: HistoryEntry | undefined
  onBeforeUnmount(() => slot.leave(source, read))

  // Called before applying URL filters. Vue can reuse this view across
  // history.go(-2), even for two entries with byte-identical URLs.
  return () => {
    if (route.name !== 'requests') return
    const previous = source
    source = historyEntry(route.fullPath)
    if (!source || previous?.position === source.position) return
    const controls = slot.take(source)
    if (previous) slot.save(previous, read())
    return { position: source.position, controls }
  }
}
