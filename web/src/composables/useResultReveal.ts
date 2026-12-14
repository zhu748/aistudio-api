import { onScopeDispose, watch, type WatchSource } from 'vue'
import { getTokenGeneration } from '@/api/client.ts'

type Origin = { pane?: HTMLElement; controls?: HTMLElement; top?: number | (() => number) }

// Keep the read, but give up its one-shot focus/scroll if the reader takes over.
export function useResultReveal(displayed: WatchSource) {
  let pending: { input: AbortController; checkScroll: () => void } | undefined
  function cancel() {
    pending?.input.abort()
    pending = undefined
  }
  onScopeDispose(cancel)

  // A scrollbar move can precede its scroll event. Check against the old DOM:
  // rendering a shorter last page can clamp scrollY even without user input.
  watch(displayed, () => pending?.checkScroll(), { flush: 'sync' })

  // On Back the router may not have applied the saved outer scroll yet.
  return function reserve({ pane, controls, top = window.scrollY }: Origin) {
    cancel()
    const session = getTokenGeneration()
    const input = new AbortController()
    const inner = pane?.scrollTop
    const anchor = controls?.getBoundingClientRect().top
    function checkScroll() {
      // The active requests above the list can disappear mid-turn. Browser
      // anchoring changes scrollY but leaves the pager in exactly the same spot.
      const expected = typeof top === 'function' ? top() : top
      const moved = window.scrollY !== expected && (!controls || controls.getBoundingClientRect().top !== anchor)
      if (moved || pane?.scrollTop !== inner) cancel()
    }
    pending = { input, checkScroll }
    const { signal } = input
    for (const event of ['wheel', 'pointerdown', 'touchmove', 'keydown', 'click', 'input', 'focusin']) {
      window.addEventListener(event, cancel, { capture: true, passive: true, signal })
    }
    window.addEventListener('scroll', checkScroll, { signal })
    window.addEventListener('blur', cancel, { signal })
    return function claim() {
      if (signal.aborted) return false
      cancel()
      return !document.hidden && session === getTokenGeneration()
    }
  }
}
