import { shallowRef } from 'vue'
import { topModal } from './modalScroll.ts'
import type { HistoryEntry } from './historyEntry.ts'

export function keyboardActivation(event: MouseEvent, target = event.currentTarget) {
  return event.isTrusted && event.detail === 0 && event.button === 0 && !event.defaultPrevented &&
    !event.ctrlKey && !event.metaKey && !event.shiftKey && !event.altKey && target === document.activeElement
}

export function visibleLink(link: HTMLAnchorElement | HTMLButtonElement) {
  return !topModal() && linkHit(link)
}

export function linkHit(link: HTMLAnchorElement | HTMLButtonElement) {
  if (document.hidden) return false
  const { left, top, width, height } = link.getBoundingClientRect()
  return link.contains(document.elementFromPoint(left + width / 2, top + height / 2))
}

// Bind one instance per opener, even when several links share the same URL.
// The component owns the node; only a primitive marker can leave the view.
export function accountLink() {
  const link = shallowRef<{ $el: HTMLAnchorElement }>()
  let intent: 'open' | 'restored' | undefined

  function activate(event: MouseEvent) {
    intent = keyboardActivation(event) ? 'open' : undefined
  }

  function leaving(source: HistoryEntry | undefined, to: HistoryEntry | undefined, traversal: boolean) {
    // A new keyboard activation must have committed the link's own push.
    const opened = traversal ? intent === 'restored'
      : intent === 'open' && to?.path === '/accounts' && source && to.position === source.position + 1
    const el = link.value?.$el
    return opened && el && el === document.activeElement && visibleLink(el)
  }

  function focus() {
    const el = link.value?.$el
    if (el && document.activeElement === document.body && visibleLink(el)) {
      el.focus({ preventScroll: true })
      if (document.activeElement === el) intent = 'restored'
    }
  }

  function clear() { intent = undefined }
  function reset() {
    // A direct history jump can keep the same node for two unrelated visits.
    if (intent === 'restored') link.value?.$el.blur()
    clear()
  }
  return { link, activate, clear, leaving, focus, reset }
}
