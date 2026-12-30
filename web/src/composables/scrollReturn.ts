import { ref, watch, watchPostEffect, type WatchSource } from 'vue'
import { getTokenGeneration } from '@/api/client.ts'
import { historyEntry, type HistoryEntry } from './historyEntry.ts'

// undefined = still loading; false = failed (a later retry is a new action).
export type Ready = () => boolean | undefined
type Layout = { loading: WatchSource<boolean>; anchor: () => HTMLElement | undefined }
export type ScrollTarget = HistoryEntry & {
  top?: number
  resolveTop?: () => number
  horizontal?: { box: () => HTMLElement | undefined; left: number }
  guardPageFocus?: boolean
  afterRouter?: boolean
  focus?: () => void
}

// A closed detail reveals its opener without an offset. A returning page
// can also check a link for visibility after restoring the saved offset.
export function restoreScroll(target: ScrollTarget, checks: Ready[], invalidate?: WatchSource, layout?: Layout) {
  const session = getTokenGeneration()
  // A snapshot view already has its content. Leave its scroll entirely to
  // the router and check focus from the first frame at the restored offset.
  // Focus-only handoffs can start anywhere; offset restoration starts at the router reset.
  let start = target.focus && target.top === undefined && !target.horizontal ? window.scrollY : 0
  let anchor: number | undefined
  const anchorTop = () => layout?.anchor()?.getBoundingClientRect().top
  const settled = target.afterRouter && ref(false)
  const frame = settled && requestAnimationFrame(() => {
    start = window.scrollY
    anchor = anchorTop()
    settled.value = true
  })
  function moved() {
    if ((settled && !settled.value) || window.scrollY === start) return false
    // Another panel above the table can grow while waiting. If the table
    // itself stayed fixed in the viewport, the browser adjusted the offset.
    if (anchor === undefined || anchorTop() !== anchor) return true
    start = window.scrollY
    return false
  }
  const cancel = () => {
    if (input.signal.aborted) return
    target.top = undefined
    target.resolveTop = undefined
    target.horizontal = undefined
    target.focus = undefined
    checks.length = 0
    stop()
    stopInvalidation?.()
    stopLayout?.()
    if (settled && !settled.value && typeof frame === 'number') cancelAnimationFrame(frame)
    clearTimeout(timer)
    input.abort()
  }

  const timeout = 3000
  const deadline = performance.now() + timeout
  const timer = setTimeout(cancel, timeout)
  const input = new AbortController()
  const stopInvalidation = invalidate && watch(invalidate, cancel, { flush: 'sync' })
  // Re-sorting a table can move scrollY by a row (browser anchoring),
  // or clamp it when rows disappear. For that commit only, compare with
  // the old DOM, including scrollbar moves whose event hasn't fired yet.
  let checked = false
  const stopLayout = layout && watch(layout.loading, loading => {
    if (moved()) cancel()
    else checked = !loading && !!settled && settled.value
  }, { flush: 'sync' })
  // A reused table may still dispatch its reset to zero. Only listen
  // inside the table while waiting, never during normal scrolling.
  const movedTable = (event: Event) => {
    if ((event.target as HTMLElement).scrollLeft) cancel()
  }
  const stop = watchPostEffect(() => {
    if (settled && !settled.value) return
    const states = checks.map(check => check())
    if (!states.includes(false) && states.includes(undefined)) {
      target.horizontal?.box()?.addEventListener('scroll', movedTable, { signal: input.signal })
      checked = false
      return
    }
    if (states.every(Boolean) && performance.now() < deadline &&
      session === getTokenGeneration() && historyEntry(target.path)?.position === target.position &&
      (checked || !moved())) {
      const table = target.horizontal?.box()
      // The reader may have moved before the scroll event was delivered.
      if (table?.scrollLeft) return cancel()
      if (table && target.horizontal) table.scrollLeft = target.horizontal.left
      if (target.top) window.scrollTo({ top: target.resolveTop?.() ?? target.top })
      target.focus?.()
    }
    cancel()
  })

  // While a second section is still loading, a reader can already focus a
  // filter or a result without typing or scrolling. Keep it in view.
  if (target.focus || target.guardPageFocus) {
    window.addEventListener('focusin', () => {
      // Closing the drawer automatically focuses the menu outside main.
      if (target.focus || document.activeElement?.closest('main')) cancel()
    }, { capture: true, signal: input.signal })
    window.addEventListener('blur', cancel, { signal: input.signal })
  }
  for (const event of ['wheel', 'pointerdown', 'touchstart', 'keydown', 'click', 'input']) {
    window.addEventListener(event, cancel, { capture: true, passive: true, signal: input.signal })
  }
  // A scroll inside the table doesn't bubble or change scrollY. Observe
  // it during capture, even if the reader later returns to the same offset.
  window.addEventListener('scroll', event => {
    if (moved() || (event.target !== window && layout?.anchor()?.contains(event.target as Node))) cancel()
  }, { capture: !!layout, signal: input.signal })
  return cancel
}
