import { provide, ref, watch, type InjectionKey } from 'vue'
import { useRoute } from 'vue-router'
import { historyEntry, type HistoryEntry } from '@/composables/historyEntry.ts'
import { getTokenGeneration } from '@/api/client.ts'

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

// Keep one query, not the rows. Never put manual filters or drafts in a URL,
// history.state or browser storage. The slot belongs to the signed-in layout.
export function createLogReturn() {
  const session = getTokenGeneration()
  const limit = 8192
  type Entry = HistoryEntry & { query: LogReturn | null }
  let mounted: HistoryEntry | undefined
  let saved: Entry | undefined
  // Only populated between the committed jump and the replacement view's setup.
  let arriving: Entry | undefined

  function capture(position: number, path: string, query: LogReturn): Entry | undefined {
    if (session !== getTokenGeneration() || path.length > limit) return
    let size = path.length
    if ('live' in query && query.anchor) size += query.anchor.ring.length
    for (const value of Object.values(query)) {
      if (typeof value === 'string') size += value.length
    }
    // Neither oversized archive drafts nor live filters should open a broader stream.
    return { position, path, query: size <= limit ? query : null }
  }

  return {
    remember(path: string, query: LogReturn) {
      const state = window.history.state
      if (!Number.isSafeInteger(state?.position)) return
      // Going Back from a later log page to the detail must not discard
      // the original log page still behind it. Forward already moved state.
      if (state.current === path) saved = capture(state.position, path, query)
      else if (mounted?.path === path && state.back === path && state.position === mounted.position + 1)
        saved = capture(mounted.position, path, query)
    },
    // A direct multi-step traversal can bypass the detail and reuse LogsView.
    // Replace its stream only when we can restore the exact other entry.
    jump(path?: string) {
      const next = path === undefined ? undefined : historyEntry(path)
      arriving = undefined
      if (next && mounted && saved && Math.abs(next.position - mounted.position) > 1
        && (next.position > mounted.position || window.history.state.forward)
        && saved.position === next.position && saved.path === next.path && session === getTokenGeneration()) {
        arriving = saved
        saved = undefined
        return true
      }
      mounted = next
      return false
    },
    displace(read: () => LogReturn | undefined) {
      if (!arriving || !mounted) return
      const query = read()
      if (query) saved = capture(mounted.position, mounted.path, query)
    },
    take(path: string) {
      const entry = arriving ?? saved
      mounted = historyEntry(path)
      if (!entry) return
      if (!arriving && mounted && mounted.position > entry.position) return
      const returning = arriving !== undefined || window.history.state?.forward
      if (!arriving) saved = undefined
      arriving = undefined
      if (returning && session === getTokenGeneration()
        && entry.position === mounted?.position && entry.path === path) return entry.query
    },
  }
}

export const logReturnKey: InjectionKey<ReturnType<typeof createLogReturn>> = Symbol()

export function provideLogReturn() {
  const route = useRoute()
  const slot = createLogReturn()
  provide(logReturnKey, slot)
  const key = ref(0)
  watch(() => route.query, () => {
    if (slot.jump(route.name === 'logs' ? route.fullPath : undefined)) key.value++
  })
  return key
}
