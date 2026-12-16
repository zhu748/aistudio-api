import { onScopeDispose, watch } from 'vue'
import { useRouter, type Router } from 'vue-router'
import { getTokenGeneration } from '@/api/client.ts'

export type HistoryEntry = { position: number; path: string }

// At popstate the browser has already moved. Accept only the router's
// matching position; never write application data into browser history.
export function historyEntry(path: string): HistoryEntry | undefined {
  const state = window.history.state
  if (state?.current === path && Number.isSafeInteger(state.position)) return { path, position: state.position }
}

// A direct Back/Forward jump can reuse a page even at identical URLs.
// Reset only after a different entry commits, not on replace or cancelled
// travel. The returned getter also sees the browser move before async guards.
export function onVisitChange(reset: (position: number | undefined) => void) {
  const router = useRouter()
  function position() {
    const value = router.options.history.state?.position
    return typeof value === 'number' && Number.isSafeInteger(value) ? value : undefined
  }
  let current = position()
  watch(router.currentRoute, () => {
    const next = position()
    if (next !== undefined && next === current) return
    current = next
    reset(next)
  }, { flush: 'sync' })
  return position
}

const capacity = 4
const limit = 8192

// A separate, small set of controls per view in the signed-in layout.
// undefined = fresh visit; null = controls lost, require explicit review.
export function createHistoryReturns<T>(length: (controls: T) => number) {
  const session = getTokenGeneration()
  const saved = new Map<number, { path?: string; controls: T | null }>()
  // Keep no paths or drafts for evicted entries. Conservatively pause an
  // unknown return within the range rather than silently broaden its scope.
  let lost: { first: number; last: number } | undefined
  let traversal: number | undefined
  const owns = () => session === getTokenGeneration()

  function commit(position: number | undefined, before: number | undefined) {
    traversal = position === before ? position : undefined
    if (traversal !== undefined) return
    // A new push cuts off the entire Forward branch, even when neither
    // the source nor the destination uses this store.
    const start = position ?? -Infinity
    for (const index of saved.keys()) if (index >= start) saved.delete(index)
    if (lost && start <= lost.first) lost = undefined
    if (lost) lost.last = Math.min(lost.last, start - 1)
  }

  function fits(path: string, controls: T) {
    return path.length + length(controls) <= limit
  }

  function save({ position, path }: HistoryEntry, controls: T) {
    if (!owns()) return
    saved.delete(position)
    if (saved.size === capacity) {
      const oldest = saved.keys().next().value!
      saved.delete(oldest)
      lost = lost
        ? { first: Math.min(lost.first, oldest), last: Math.max(lost.last, oldest) }
        : { first: oldest, last: oldest }
    }
    saved.set(position, {
      path: path.length <= limit ? path : undefined,
      controls: fits(path, controls) ? controls : null,
    })
  }

  function traversing({ position }: HistoryEntry) {
    return position === traversal
  }

  function take(target: HistoryEntry) {
    if (!owns() || !traversing(target)) return
    const { position, path } = target
    const entry = saved.get(position)
    saved.delete(position)
    if (entry) {
      if (entry.path === undefined ? path.length > limit : entry.path === path) return entry.controls
    } else if (lost && lost.first <= position && position <= lost.last) return null
  }

  // Unmount follows the committed navigation. A replace at the same
  // position (including logout) does not create a return destination.
  function leave(source: HistoryEntry | undefined, read: () => T | undefined) {
    const position = window.history.state?.position
    if (!source || !owns() || !Number.isSafeInteger(position) || position === source.position) return
    const controls = read()
    if (controls !== undefined) save(source, controls)
  }

  return { commit, save, take, leave, owns, traversing, fits }
}

// Popstate (including Forward to the last entry) is already at the new
// position before resolution; a push moves only after all guards succeed.
export function trackHistoryBranches(router: Router, ...views: Pick<ReturnType<typeof createHistoryReturns>, 'commit'>[]) {
  let before: number | undefined
  onScopeDispose(router.beforeResolve(() => { before = window.history.state?.position }))
  onScopeDispose(router.afterEach((to, _, failure) => {
    if (failure) return
    const position = historyEntry(to.fullPath)?.position
    for (const view of views) view.commit(position, before)
  }))
}
