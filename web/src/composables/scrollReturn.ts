import { watch, watchPostEffect, type WatchSource } from 'vue'
import { getTokenGeneration } from '@/api/client.ts'
import { historyEntry, type HistoryEntry } from './historyEntry.ts'

// undefined = still loading; false = failed (a later retry is a new action).
export type Ready = () => boolean | undefined
export type ScrollTarget = HistoryEntry & { top?: number }

// A closed, restored detail reveals its opener instead of replaying a pixel
// offset. Only a pending offset can be saved on quick Forward, never a row.
type RowTarget = HistoryEntry & { focusRow: () => void }
export function restoreScroll(target: ScrollTarget | RowTarget, checks: Ready[], invalidate?: WatchSource) {
  const session = getTokenGeneration()
  const cancel = () => {
    if (input.signal.aborted) return
    if (!('focusRow' in target)) target.top = undefined
    checks.length = 0
    stop()
    stopInvalidation?.()
    clearTimeout(timer)
    input.abort()
  }

  const timeout = 3000
  const deadline = performance.now() + timeout
  const timer = setTimeout(cancel, timeout)
  const input = new AbortController()
  const stopInvalidation = invalidate && watch(invalidate, cancel, { flush: 'sync' })
  const stop = watchPostEffect(() => {
    const states = checks.map(check => check())
    if (!states.includes(false) && states.includes(undefined)) return
    if (states.every(Boolean) && performance.now() < deadline &&
      session === getTokenGeneration() && historyEntry(target.path)?.position === target.position &&
      window.scrollY === 0) {
      if ('focusRow' in target) target.focusRow()
      else if (target.top) window.scrollTo({ top: target.top })
    }
    cancel()
  })

  // Closing the mobile drawer focuses the menu button without user input.
  // Only a delayed focus handoff must yield to any new focus owner.
  if ('focusRow' in target) {
    window.addEventListener('focusin', cancel, { capture: true, signal: input.signal })
    window.addEventListener('blur', cancel, { signal: input.signal })
  }
  for (const event of ['wheel', 'pointerdown', 'touchstart', 'keydown', 'click', 'input']) {
    window.addEventListener(event, cancel, { capture: true, passive: true, signal: input.signal })
  }
  // Ignore the router's own reset to the top.
  window.addEventListener('scroll', () => { if (window.scrollY) cancel() }, { signal: input.signal })
  return cancel
}
