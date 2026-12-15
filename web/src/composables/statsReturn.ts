import { inject, onBeforeUnmount, shallowRef, watch, type InjectionKey } from 'vue'
import { useRoute } from 'vue-router'
import { emptyModelTable, type useSystemStore } from '@/stores/system.ts'
import { keyboardActivation, visibleLink } from './accountLink.ts'
import { createHistoryReturns, historyEntry, type HistoryEntry } from './historyEntry.ts'
import { restoreScroll, type ScrollTarget } from './scrollReturn.ts'

type Origin = { row: string; link: string }
type Visit = { controls: ReturnType<typeof emptyModelTable>; generation: number; origin?: Origin }

export function createStatsReturn() {
  return createHistoryReturns<Visit>(({ controls, origin }) =>
    controls.search.length + controls.sort.length + controls.expanded.length +
    (origin ? origin.row.length + origin.link.length : 0))
}

export const statsReturnKey: InjectionKey<ReturnType<typeof createStatsReturn>> = Symbol()

// Match the raw row ID and control together. Model totals and details
// share a URL; the account and key tables can share names or even IDs.
// Neither the display order nor the URL bounds survive a refresh.
function findLink(table: HTMLDivElement, { row, link }: Origin) {
  if (row.includes('\0') || link.includes('\0')) return
  const selector = `tr[data-stats-row="${CSS.escape(row)}"] a[data-stats-link="${CSS.escape(link)}"]`
  const matches = table.querySelectorAll<HTMLAnchorElement>(selector)
  if (matches.length === 1) return matches[0]
}

function originOf(el: HTMLAnchorElement): Origin | undefined {
  const row = el.closest<HTMLElement>('tr[data-stats-row]')?.dataset.statsRow
  const link = el.dataset.statsLink
  if (row !== undefined && link) return { row, link }
}

export function useStatsReturn(system: ReturnType<typeof useSystemStore>) {
  const tables = shallowRef<HTMLDivElement>()
  const slot = inject(statsReturnKey, null)
  let intent: (Origin & { href: string }) | 'restored' | undefined
  function clear() { intent = undefined }
  function activate(event: MouseEvent) {
    clear()
    const el = event.target
    if (!(el instanceof HTMLAnchorElement) || !keyboardActivation(event, el)) return
    // The first requests chunk can still be loading when a poll updates
    // the URL. Check the push against the URL activated, not the new one.
    const origin = originOf(el)
    const href = el.getAttribute('href')
    if (origin && href) intent = { ...origin, href }
  }
  const bindings = { tables, activate, clear }
  if (!slot) return bindings
  const route = useRoute()
  const generation = () => system.historyGeneration
  let source: HistoryEntry | undefined
  let pending: { target: ScrollTarget; origin: Origin; cancel: () => void } | undefined

  function leaving(to: HistoryEntry | undefined, traversal: boolean) {
    if (traversal && pending?.target.focus) return pending.origin
    const el = document.activeElement
    if (!intent || !(el instanceof HTMLAnchorElement) || !tables.value?.contains(el)) return
    const origin = originOf(el)
    if (!origin) return
    const opened = traversal ? intent === 'restored'
      : intent !== 'restored' && to && source && to.position === source.position + 1 &&
        to.path === intent.href && origin.row === intent.row && origin.link === intent.link
    if (opened && visibleLink(el) && findLink(tables.value, origin) === el) return origin
  }

  const leave = () => {
    slot.leave(source, () => {
      const to = historyEntry(route.fullPath)
      const origin = leaving(to, !!to && slot.traversing(to))
      return { controls: { ...system.modelTable }, generation: generation(), origin }
    })
    pending?.cancel()
    pending = undefined
    // The tables can be reused between two visits with an identical URL.
    const active = document.activeElement
    if (intent === 'restored' && active instanceof HTMLAnchorElement && tables.value?.contains(active)) active.blur()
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
      const el = tables.value && findLink(tables.value, origin)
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
