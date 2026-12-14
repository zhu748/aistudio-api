import { inject, onBeforeUnmount, watch, type InjectionKey } from 'vue'
import { useRoute } from 'vue-router'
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
    take(position: number, path: string) {
      if (!saved || position > saved.position) return
      const entry = saved
      saved = undefined
      if (session !== getTokenGeneration() || position !== entry.position || !window.history.state?.forward) return
      if (entry.path === undefined ? path.length > limit : entry.path === path) return entry.controls ?? null
    },
  }
}

export const requestReturnKey: InjectionKey<ReturnType<typeof createRequestReturn>> = Symbol()

export function useRequestReturn(read: () => Controls) {
  const slot = inject(requestReturnKey, null)
  if (!slot) return
  const route = useRoute()
  let source: { path: string; position: number } | undefined
  // Popstate has already moved history.state at guard time. Track the mounted
  // entry through query replacements, then capture controls only on actual exit.
  watch(() => route.fullPath, path => {
    if (route.name !== 'requests') return
    const state = window.history.state
    source = state?.current === path && Number.isSafeInteger(state.position)
      ? { path, position: state.position } : undefined
  }, { immediate: true })
  onBeforeUnmount(() => {
    const position = window.history.state?.position
    if (source && Number.isSafeInteger(position) && position > source.position)
      slot.save(source.position, source.path, read())
  })
  if (source) return slot.take(source.position, source.path)
}
