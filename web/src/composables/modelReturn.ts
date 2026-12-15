import { inject, onBeforeUnmount, shallowRef, watch, type InjectionKey } from 'vue'
import { useRoute } from 'vue-router'
import { emptyModelTable, type useSystemStore } from '@/stores/system.ts'
import { keyboardActivation, visibleLink } from './accountLink.ts'
import { createHistoryReturns, historyEntry, type HistoryEntry } from './historyEntry.ts'
import { restoreScroll, type ScrollTarget } from './scrollReturn.ts'

type Origin = { model: string; link: string }
type Visit = { controls: ReturnType<typeof emptyModelTable>; generation: number; origin?: Origin }

export function createModelReturn() {
  return createHistoryReturns<Visit>(({ controls, origin }) =>
    controls.search.length + controls.sort.length + controls.expanded.length +
    (origin ? origin.model.length + origin.link.length : 0))
}

export const modelReturnKey: InjectionKey<ReturnType<typeof createModelReturn>> = Symbol()

// The total and the expanded detail share a URL. A polling update can also
// change the order, counts and URL bounds. Match the original control, not
// the first link with that URL, label or screen position.
function findLink(table: HTMLTableElement, { model, link }: Origin) {
  if (model.includes('\0') || link.includes('\0')) return
  const selector = `tr[data-model="${CSS.escape(model)}"] a[data-model-link="${CSS.escape(link)}"]`
  const matches = table.querySelectorAll<HTMLAnchorElement>(selector)
  if (matches.length === 1) return matches[0]
}

export function useModelReturn(system: ReturnType<typeof useSystemStore>) {
  const table = shallowRef<HTMLTableElement>()
  const slot = inject(modelReturnKey, null)
  let intent: 'open' | 'restored' | undefined
  function clear() { intent = undefined }
  function activate(event: MouseEvent) {
    intent = event.target instanceof HTMLAnchorElement && keyboardActivation(event, event.target) ? 'open' : undefined
  }
  const bindings = { table, activate, clear }
  if (!slot) return bindings
  const route = useRoute()
  const generation = () => system.historyGeneration
  let source: HistoryEntry | undefined
  let pending: { target: ScrollTarget; origin: Origin; cancel: () => void } | undefined

  function leaving(to: HistoryEntry | undefined, traversal: boolean) {
    if (traversal && pending?.target.focus) return pending.origin
    const el = document.activeElement
    if (!intent || !(el instanceof HTMLAnchorElement) || !table.value?.contains(el)) return
    const opened = traversal ? intent === 'restored'
      : intent === 'open' && to && source && to.position === source.position + 1 && to.path === el.getAttribute('href')
    if (!opened) return
    const model = el.closest<HTMLElement>('tr[data-model]')?.dataset.model
    const link = el.dataset.modelLink
    if (model === undefined || !link || !visibleLink(el)) return
    const origin = { model, link }
    if (findLink(table.value, origin) === el) return origin
  }

  const leave = () => {
    slot.leave(source, () => {
      const to = historyEntry(route.fullPath)
      const origin = leaving(to, !!to && slot.traversing(to))
      return { controls: { ...system.modelTable }, generation: generation(), origin }
    })
    pending?.cancel()
    pending = undefined
    // The table can be reused between two visits with an identical URL.
    const active = document.activeElement
    if (intent === 'restored' && active instanceof HTMLAnchorElement && table.value?.contains(active)) active.blur()
    clear()
  }
  onBeforeUnmount(leave)
  watch(() => route.query, () => {
    if (route.name !== 'dashboard') return
    const next = historyEntry(route.fullPath)
    const visit = next && source?.position !== next.position ? slot.take(next) : undefined
    leave()
    source = next
    // Keep the last selection on ordinary sidebar visits, not on a lost
    // return. A successful history clear invalidates the old controls.
    if (!next || visit === undefined) return
    const saved = visit?.generation === generation() ? visit : undefined
    Object.assign(system.modelTable, saved?.controls ?? emptyModelTable())
    const origin = saved?.origin
    if (!origin) return

    const focus = () => {
      const el = table.value && findLink(table.value, origin)
      if (el && document.activeElement === document.body && visibleLink(el)) {
        el.focus({ preventScroll: true })
        if (document.activeElement === el) intent = 'restored'
      }
    }
    const target = { ...next, afterRouter: true, focus }
    const ready = () => system.loading ? undefined : system.statsError === null
    pending = { target, origin, cancel: restoreScroll(target, [ready], generation) }
  }, { immediate: true })
  return bindings
}
