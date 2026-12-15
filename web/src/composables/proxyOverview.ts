import { onBeforeUnmount, ref, shallowRef, watch, type InjectionKey, type Ref } from 'vue'
import { useRoute } from 'vue-router'
import { historyEntry, type createHistoryReturns, type HistoryEntry } from './historyEntry.ts'
import { topModal } from './modalScroll.ts'
import { restoreScroll, type Ready, type ScrollTarget } from './scrollReturn.ts'

// Only primitive display facts in the signed-in layout. Never keep addresses,
// accounts, form drafts, or actionable rows after leaving the page.
type Overview = {
  session: number
  readAt: number
  configured: boolean
  bridge?: boolean
  accounts: number
  exits: number
}
type Phase = 'idle' | 'writing' | 'verify'
export type ProxyPosition = { top: number; editor: boolean }
export type ProxyOverviewSlot = {
  last?: Overview
  scroll?: ReturnType<typeof createHistoryReturns<ProxyPosition>>
  write?: { session: number; phase: Ref<Phase> }
}
export const proxyOverviewKey: InjectionKey<ProxyOverviewSlot> = Symbol()

// A returning form only needs to know when it may read and submit again.
// No pending promise, component callback or submitted value in the layout.
export function proxyWritePhase(slot: ProxyOverviewSlot | null, session: number) {
  if (slot?.write?.session === session) return slot.write.phase
  const phase = ref<Phase>('idle')
  if (slot) slot.write = { session, phase }
  return phase
}

function visible(link: HTMLAnchorElement) {
  if (document.hidden || topModal()) return false
  const { left, top, width, height } = link.getBoundingClientRect()
  return link.contains(document.elementFromPoint(left + width / 2, top + height / 2))
}

export function useProxyScroll(slot: ProxyOverviewSlot['scroll'], ready: Ready) {
  const editor = shallowRef<{ $el: HTMLAnchorElement }>()
  let intent: 'open' | 'restored' | undefined
  const bindings = {
    editor,
    activateEditor(event: MouseEvent) {
      intent = event.isTrusted && event.detail === 0 && event.button === 0 && !event.defaultPrevented &&
        !event.ctrlKey && !event.metaKey && !event.shiftKey && !event.altKey &&
        event.currentTarget === document.activeElement ? 'open' : undefined
    },
    clearEditor() { intent = undefined },
  }
  if (!slot) return bindings
  const route = useRoute()
  let source: HistoryEntry | undefined
  let pending: { target: ScrollTarget; cancel: () => void } | undefined

  function focusEditor() {
    const link = editor.value?.$el
    if (link && document.activeElement === document.body && visible(link)) {
      link.focus({ preventScroll: true })
      if (document.activeElement === link) intent = 'restored'
    }
  }

  const leave = () => {
    slot.leave(source, () => {
      // A new keyboard activation must have committed the link's own push.
      // A quick traversal can carry an unused or still focused return.
      const link = editor.value?.$el
      const to = historyEntry(route.fullPath)
      const traversal = to && slot.traversing(to)
      const opened = traversal ? intent === 'restored'
        : intent === 'open' && to?.path === '/accounts' && source && to.position === source.position + 1
      const focused = opened && link && link === document.activeElement && visible(link)
      return { top: pending?.target.top ?? window.scrollY, editor: !!(focused || (traversal && pending?.target.focus)) }
    })
    pending?.cancel()
    pending = undefined
  }
  onBeforeUnmount(leave)
  watch(() => route.query, () => {
    if (route.name !== 'proxies') return
    const next = historyEntry(route.fullPath)
    // Take first so saving the outgoing position cannot evict the destination.
    // An unknown return starts at zero. A query push or replace stays put.
    const saved = next && source?.position !== next.position && slot.traversing(next)
      ? slot.take(next) ?? { top: 0, editor: false }
      : undefined
    const reused = !!source
    leave()
    // A direct jump can keep the same anchor node for two unrelated visits.
    if (intent === 'restored') editor.value?.$el.blur()
    intent = undefined
    source = next
    if (!next || !saved) return
    const { top } = saved
    const focus = saved.editor ? focusEditor : undefined

    // A direct jump between identical URLs keeps the existing list and
    // editor. No second read, no remount, and no deferred scroll if ready.
    if (reused) {
      const loaded = ready()
      window.scrollTo({ top: loaded ? top : 0 })
      if (loaded) focus?.()
      if (loaded !== undefined) return
    }
    if (top > 0 || focus) {
      const target = { ...next, top, focus }
      pending = { target, cancel: restoreScroll(target, [ready]) }
    }
  }, { immediate: true })
  return bindings
}
