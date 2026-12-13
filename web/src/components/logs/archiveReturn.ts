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

interface ArchiveReturn extends ArchivePosition {
  category: string
  request: string
  model: string
  account: string
}

// Keep one query, not the rows. Never put manual filters or drafts in a URL,
// history.state or browser storage. The slot belongs to the signed-in layout.
export function createArchiveReturn() {
  const session = getTokenGeneration()
  let saved: { position: number; path: string; query: ArchiveReturn } | undefined
  return {
    remember(path: string, query: ArchiveReturn) {
      const state = window.history.state
      saved = undefined
      if (getTokenGeneration() !== session || state?.current !== path || !Number.isSafeInteger(state.position)) return
      let size = path.length
      for (const value of Object.values(query)) {
        if (typeof value === 'string') size += value.length
      }
      if (size <= 8192) saved = { position: state.position, path, query }
    },
    take(path: string) {
      const entry = saved
      saved = undefined
      const state = window.history.state
      // A new visit (including a new branch at the same position) has no forward entry.
      if (entry && getTokenGeneration() === session && state?.forward
        && entry.position === state.position && entry.path === path) return entry.query
    },
  }
}

export const archiveReturnKey: InjectionKey<ReturnType<typeof createArchiveReturn>> = Symbol()
