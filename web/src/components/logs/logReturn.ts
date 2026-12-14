import { provide, ref, watch, type InjectionKey } from 'vue'
import { useRoute } from 'vue-router'
import { createHistoryReturns, historyEntry, type HistoryEntry } from '@/composables/historyEntry.ts'

export interface ArchivePosition {
  page: number
  top: number
  height: number
  search: string
  level: string
  draftSearch: string
  draftLevel: string
}

export interface LivePosition {
  live: boolean
  order: 'asc' | 'desc'
  autoScroll: boolean
  search: string
  level: string
  height: number
  anchor?: { ring: string; seq: number; offset: number }
}

type LogReturn = (ArchivePosition | LivePosition) & {
  category: string
  request: string
  model: string
  account: string
}

export function createLogReturn() {
  const history = createHistoryReturns<LogReturn>(query => {
    let size = 'live' in query && query.anchor ? query.anchor.ring.length : 0
    for (const value of Object.values(query)) {
      if (typeof value === 'string') size += value.length
    }
    return size
  })
  let mounted: HistoryEntry | undefined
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
        if (query !== undefined) {
          arriving = { ...next, query }
          return true
        }
      }
      mounted = next
      return false
    },
    displace(read: () => LogReturn | undefined) {
      history.leave(mounted, read)
      mounted = undefined
    },
    take(path: string) {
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
