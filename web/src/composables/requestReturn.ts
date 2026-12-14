import { inject, onBeforeUnmount, type InjectionKey } from 'vue'
import { onBeforeRouteUpdate, useRoute } from 'vue-router'
import { historyEntry, type HistoryEntry } from './historyEntry.ts'
import { getTokenGeneration } from '@/api/client.ts'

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
type Entry = { position: number; path?: string; controls?: Controls }
const limit = 8192

// One Back destination per signed-in layout. Never write drafts to browser
// history, a URL or shared storage; the display snapshot has its own lifetime.
export function createRequestReturn() {
  const session = getTokenGeneration()
  let saved: Entry | undefined
  return {
    save(position: number, path: string, controls: Controls) {
      if (getTokenGeneration() !== session) return
      let size = path.length + controls.opener.length + controls.shownMinutes.since.length + controls.shownMinutes.until.length
      for (const value of Object.values(controls.filters)) size += value?.length ?? 0
      // Never truncate a draft or silently enable export when it cannot fit.
      saved = { position, path: path.length <= limit ? path : undefined, controls: size <= limit ? controls : undefined }
    },
    take(position: number, path: string, returningForward = false) {
      if (!saved || position > saved.position) return
      const entry = saved
      saved = undefined
      if (session !== getTokenGeneration() || position !== entry.position || (!returningForward && !window.history.state?.forward)) return
      if (entry.path === undefined ? path.length > limit : entry.path === path) return entry.controls ?? null
    },
  }
}

export const requestReturnKey: InjectionKey<ReturnType<typeof createRequestReturn>> = Symbol()

export function useRequestReturn(read: () => Controls) {
  const slot = inject(requestReturnKey, null)
  if (!slot) return
  const route = useRoute()
  let source: HistoryEntry | undefined
  let traversal: HistoryEntry | undefined
  // For Forward, even a one-step destination is already current here.
  // A fresh push to the very same URL and position is still at the source.
  onBeforeRouteUpdate(to => { traversal = historyEntry(to.fullPath) })
  // Popstate already points at the destination before the leave guard.
  onBeforeUnmount(() => {
    const position = window.history.state?.position
    if (source && Number.isSafeInteger(position) && position > source.position)
      slot.save(source.position, source.path, read())
  })

  // Called before applying URL filters. Vue can reuse this view across
  // history.go(-2), even for two entries with byte-identical URLs.
  return () => {
    if (route.name !== 'requests') return
    const previous = source
    source = historyEntry(route.fullPath)
    const forward = source && previous && source.position > previous.position
    const popped = traversal?.position === source?.position && traversal?.path === source?.path
    traversal = undefined
    if (!source || previous?.position === source.position) return
    const controls = slot.take(source.position, source.path, forward && popped)
    if (previous && (forward || controls !== undefined)) slot.save(previous.position, previous.path, read())
    return { position: source.position, controls }
  }
}
