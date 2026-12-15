import { ref, watch, watchPostEffect, type WatchSource } from 'vue'
import { getTokenGeneration } from '@/api/client.ts'
import { historyEntry, type HistoryEntry } from './historyEntry.ts'

// undefined = still loading; false = failed (a later retry is a new action).
export type Ready = () => boolean | undefined
export type ScrollTarget = HistoryEntry & { top?: number; guardPageFocus?: boolean; afterRouter?: boolean; focus?: () => void }

// A closed detail reveals its opener without an offset. A returning page
// can also check a link for visibility after restoring the saved offset.
export function restoreScroll(target: ScrollTarget, checks: Ready[], invalidate?: WatchSource) {
  const session = getTokenGeneration()
  // A snapshot view already has its content. Leave its scroll entirely to
  // the router and check focus from the first frame at the restored offset.
  let start = 0
  const settled = target.afterRouter && ref(false)
  const frame = settled && requestAnimationFrame(() => {
    start = window.scrollY
    settled.value = true
  })
  const moved = () => (!settled || settled.value) && window.scrollY !== start
  const cancel = () => {
    if (input.signal.aborted) return
    target.top = undefined
    target.focus = undefined
    checks.length = 0
    stop()
    stopInvalidation?.()
    if (settled && !settled.value && typeof frame === 'number') cancelAnimationFrame(frame)
    clearTimeout(timer)
    input.abort()
  }

  const timeout = 3000
  const deadline = performance.now() + timeout
  const timer = setTimeout(cancel, timeout)
  const input = new AbortController()
  const stopInvalidation = invalidate && watch(invalidate, cancel, { flush: 'sync' })
  const stop = watchPostEffect(() => {
    if (settled && !settled.value) return
    const states = checks.map(check => check())
    if (!states.includes(false) && states.includes(undefined)) return
    if (states.every(Boolean) && performance.now() < deadline &&
      session === getTokenGeneration() && historyEntry(target.path)?.position === target.position &&
      !moved()) {
      if (target.top) window.scrollTo({ top: target.top })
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
  // Ignore the router's own reset to the top.
  window.addEventListener('scroll', () => { if (moved()) cancel() }, { signal: input.signal })
  return cancel
}
