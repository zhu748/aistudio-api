import { shallowRef, watch } from 'vue'
import { getTokenGeneration } from '@/api/client.ts'

// A JSON preview has a single <pre> root; plain-text previews use it directly.
function pane() {
  return shallowRef<HTMLElement | { $el: HTMLElement }>()
}
function element(target: ReturnType<typeof pane>) {
  const node = target.value
  return node && '$el' in node ? node.$el : node
}

export function useRequestPreviewPosition(
  requestId: () => string | undefined,
  active: () => boolean,
  visit: () => unknown,
) {
  const client = shallowRef<HTMLDetailsElement>()
  const snapshot = shallowRef<HTMLDetailsElement>()
  const usage = shallowRef<HTMLDetailsElement>()
  const body = pane(), legacy = pane(), response = pane()
  const clientHeaders = pane(), headers = pane(), wire = pane(), sample = pane()
  const groups = [
    { disclosure: client, panes: [clientHeaders] },
    { disclosure: snapshot, panes: [headers, wire, sample] },
    { disclosure: usage, panes: [] },
    { panes: [body, legacy, response] },
  ]
  const session = getTokenGeneration()
  let saved: { open: boolean; tops: number[] }[] | undefined

  // Read native state before Vue removes the tab, never on scroll or toggle.
  // Don't lay out hidden (potentially large) JSON just to read a zero offset.
  watch([requestId, active, visit], ([id, visible, entry], [previous, wasVisible, previousEntry]) => {
    if (!id || id !== previous || entry !== previousEntry || session !== getTokenGeneration()) {
      saved = undefined
      // A history jump can reuse the same dialog, even at an identical URL.
      if (visible && wasVisible && id === previous) restore()
    } else if (!visible && wasVisible) {
      saved = groups.map(({ disclosure, panes }) => {
        const open = !disclosure || !!disclosure.value?.open
        return { open, tops: open ? panes.map(target => element(target)?.scrollTop ?? 0) : [] }
      })
    }
  })

  // Restore only what was remounted with the tab. A later response (including
  // a retry or a final sample replacing a running one) must never pull the reader
  // back or reopen a disclosure that they've since closed.
  watch(active, visible => {
    if (!visible || !saved) return
    if (session === getTokenGeneration()) restore()
    saved = undefined
  }, { flush: 'post' })

  function restore() {
    groups.forEach(({ disclosure }, index) => {
      if (disclosure?.value) disclosure.value.open = saved?.[index].open ?? false
    })
    groups.forEach(({ panes }, index) => {
      panes.forEach((target, i) => {
        const node = element(target)
        const top = saved?.[index].tops[i] ?? 0
        // Fresh nodes already start at zero; a reused visit needs a real reset.
        if (node && (top || !saved)) node.scrollTop = top
      })
    })
  }

  return { client, snapshot, usage, clientHeaders, body, legacy, headers, wire, sample, response }
}
