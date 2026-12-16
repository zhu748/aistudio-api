import { provide, ref, watch, type InjectionKey } from 'vue'
import type { ArchiveFocus } from './archiveFocus.ts'
import { useRoute } from 'vue-router'
import { createHistoryReturns, historyEntry, type HistoryEntry } from '@/composables/historyEntry.ts'

export type ArchiveReading = { mark: string; offset: number; pageSize: number }

export interface ArchivePosition {
  page: number
  top: number
  height: number
  search: string
  level: string
  draftSearch: string
  draftLevel: string
  needsQuery?: boolean
  focus?: ArchiveFocus
  reading?: ArchiveReading & { top: number }
}

// Missing history must not turn a tab switch into a broader query. Retain
// this state like any other bookmark until the user submits the form.
export function unconfirmedArchive(search: string, level = 'INFO'): ArchivePosition {
  return { page: 1, top: 0, height: 0, search, level, draftSearch: search, draftLevel: level, needsQuery: true }
}

interface LiveControls {
  live: boolean
  order: 'asc' | 'desc'
  autoScroll: boolean
  search: string
  level: string
}

export type LogAnchor = { ring: string; seq: number; offset: number }

export interface LivePosition extends LiveControls {
  height: number
  // Only a request link can reclaim focus. The reading position never does.
  anchor?: LogAnchor & { top: number; viewport?: true }
  archive?: ArchivePosition
}

// Keep the other tab’s controls, never its rows or a nested history entry.
type ArchiveReturn = ArchivePosition & { standby?: LiveControls; viewport?: LogAnchor }
export type LogReturn = (ArchiveReturn | LivePosition) & {
  category: string
  request: string
  model: string
  account: string
}

// Return the outgoing controls only if this view can handle the incoming
// visit in place. Otherwise the normal unmount captures the outgoing state.
type Reuse = (destination: LogReturn | null | undefined) => LogReturn | undefined

function stringLength(fields: object) {
  let size = 0
  for (const value of Object.values(fields)) if (typeof value === 'string') size += value.length
  return size
}

export function createLogReturn() {
  const history = createHistoryReturns<LogReturn>(query => {
    const anchor = 'live' in query ? query.anchor : query.viewport
    const controls = 'page' in query ? query.standby : query.archive
    const reading = 'page' in query ? query.reading : undefined
    return stringLength(query) + (controls ? stringLength(controls) : 0)
      + (anchor?.ring.length ?? 0) + (reading?.mark.length ?? 0)
  })
  let mounted: HistoryEntry | undefined
  let reuse: Reuse | undefined

  // An optional reading cursor must not turn previously restorable filters
  // into a paused visit. The remaining controls still face the same limit.
  function bookmark(query: LogReturn) {
    if (mounted && 'page' in query && query.reading && !history.fits(mounted.path, query))
      return { ...query, reading: undefined }
    if (mounted && 'live' in query && query.anchor?.viewport && !history.fits(mounted.path, query))
      return { ...query, anchor: undefined }
    return query
  }

  // Only populated between the committed jump and the replacement view's setup.
  let arriving: (HistoryEntry & { query: LogReturn | null }) | undefined

  return {
    commit: history.commit,
    // Direct traversals can reuse LogsView. Take the destination before
    // saving the outgoing controls, so a full buffer cannot evict it.
    jump(path?: string) {
      arriving = undefined
      if (path === undefined) return false
      const next = historyEntry(path)
      if (next && mounted && next.position !== mounted.position) {
        const query = history.take(next)
        // Runs in the layout, before the reused view applies linked fields.
        const previous = history.owns() ? reuse?.(query) : undefined
        if (previous) history.save(mounted, bookmark(previous))
        else if (query !== undefined) {
          arriving = { ...next, query }
          return true
        }
      }
      mounted = next
      return false
    },
    displace(read: () => LogReturn | undefined) {
      history.leave(mounted, () => {
        const query = read()
        return query && bookmark(query)
      })
      mounted = undefined
      reuse = undefined
    },
    take(path: string, onReuse?: Reuse) {
      reuse = onReuse
      mounted = historyEntry(path)
      const entry = arriving
      arriving = undefined
      if (!mounted) return
      if (!entry) return history.take(mounted)
      if (history.owns() && entry.position === mounted.position && entry.path === path) return entry.query
    },
  }
}

export const logReturnKey: InjectionKey<ReturnType<typeof createLogReturn>> = Symbol()

export function provideLogReturn(slot: ReturnType<typeof createLogReturn>) {
  const route = useRoute()
  provide(logReturnKey, slot)
  const key = ref(0)
  watch(() => route.query, () => {
    if (slot.jump(route.name === 'logs' ? route.fullPath : undefined)) key.value++
  })
  return key
}
