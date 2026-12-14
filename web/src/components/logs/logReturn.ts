import type { InjectionKey } from 'vue'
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
  let mountedPosition: number | undefined
  // null keeps an oversized live filter paused rather than opening a broader stream.
  let saved: { position: number; path: string; query: LogReturn | null } | undefined
  return {
    remember(path: string, query: LogReturn) {
      const state = window.history.state
      saved = undefined
      if (getTokenGeneration() !== session || !Number.isSafeInteger(state?.position)) return
      // Forward moves history.state to the destination before the leave guard.
      // Only trust a single step away from this exact mounted history entry.
      const position = state.current === path ? state.position : mountedPosition
      if (position === undefined || (state.current !== path && (state.back !== path || state.position !== position + 1))) return
      let size = path.length
      if ('live' in query && query.anchor) size += query.anchor.ring.length
      for (const value of Object.values(query)) {
        if (typeof value === 'string') size += value.length
      }
      if (size <= limit) saved = { position, path, query }
      else if ('live' in query && path.length <= limit) saved = { position, path, query: null }
    },
    take(path: string) {
      const entry = saved
      saved = undefined
      const state = window.history.state
      mountedPosition = state?.current === path && Number.isSafeInteger(state.position) ? state.position : undefined
      // A new visit (including a new branch at the same position) has no forward entry.
      if (entry && getTokenGeneration() === session && state?.forward
        && entry.position === mountedPosition && entry.path === path) return entry.query
    },
  }
}

export const logReturnKey: InjectionKey<ReturnType<typeof createLogReturn>> = Symbol()
