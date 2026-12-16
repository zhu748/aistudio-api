import { inject, onBeforeUnmount, provide, watch, type InjectionKey, type Ref } from 'vue'
import { useRouter } from 'vue-router'
import { validProfileRevision } from '@/api/accounts.ts'
import { createHistoryReturns, historyEntry } from '@/composables/historyEntry.ts'
import { topModal } from '@/composables/modalScroll.ts'
import { restoreScroll } from '@/composables/scrollReturn.ts'
import type { AccountInstance } from '@/stores/accounts.ts'
import type { createDirectoryFilters } from './directoryFilters.ts'

type Reading = {
  id: string; instance: string; created: string; fraction: number; filter: number; top: number; width?: number
}

// A separate budget: ordinary visits must not evict quota or detail origins.
const directoryReadingKey: InjectionKey<ReturnType<typeof provideDirectoryReading>> = Symbol()
export function provideDirectoryReading(filters: ReturnType<typeof createDirectoryFilters>) {
  let filter = 0
  watch([filters.selectedGroupKey, filters.searchKeyword, filters.statusFilter], () => filter++, { flush: 'sync' })
  const slot = {
    ...createHistoryReturns<Reading>(o => o.id.length + o.instance.length + o.created.length),
    filter: () => filter,
  }
  provide(directoryReadingKey, slot)
  return slot
}

function headerEdge() {
  return document.querySelector('header.sticky')?.getBoundingClientRect().bottom ?? 0
}

// The drawer can cover the entire column. Find the group, then the card,
// without hit testing or walking every account and expanded model grid.
function underEdge(items: HTMLCollection, edge: number) {
  let lo = 0, hi = items.length
  while (lo < hi) {
    const mid = (lo + hi) >>> 1
    const box = items[mid].getBoundingClientRect()
    if (box.bottom <= edge) lo = mid + 1
    else if (box.top > edge) hi = mid
    else return items[mid]
  }
}

export function useDirectoryReading(
  directory: Ref<HTMLElement | undefined>, account: (id: string) => AccountInstance | undefined,
  ordinary: () => boolean, usedQuota: () => boolean,
) {
  const slot = inject(directoryReadingKey, null)
  if (!slot) return
  const router = useRouter()

  function capture(root: HTMLElement, filter: number, top: number) {
    const edge = headerEdge()
    if (edge >= window.innerHeight) return
    const panel = underEdge(root.children, edge)?.lastElementChild
    if (!panel?.hasAttribute('data-account-rows')) return
    const summary = underEdge(panel.children, edge)?.firstElementChild
    if (!summary?.classList.contains('account-summary')) return
    const box = summary.getBoundingClientRect()
    if (box.top > edge || box.bottom <= edge) return // padding or expanded quota grid
    const id = summary.querySelector('[id^="account-detail-"]')?.id.slice('account-detail-'.length)
    const row = id && account(id)
    if (!row || !validProfileRevision(row.edit_instance) || typeof row.created_at !== 'string') return
    return { id: row.id, instance: row.edit_instance, created: row.created_at,
      fraction: (edge - box.top) / box.height, filter, top, width: usedQuota() ? undefined : window.innerWidth }
  }

  let source = historyEntry(router.currentRoute.value.fullPath)
  let outgoing: Reading | undefined
  // Read the old layout before Vue removes inert from a departing list.
  watch(router.currentRoute, route => {
    if (route.name === 'accounts') {
      source = historyEntry(route.fullPath)
      outgoing = undefined
    } else if (source && directory.value && ordinary() && window.scrollY > 0) {
      outgoing = capture(directory.value, slot.filter(), window.scrollY)
    }
  }, { flush: 'sync' })
  onBeforeUnmount(() => slot.leave(source, () => outgoing))

  // A direct history jump reuses the table. Leave it to the router and
  // consume any older mark so a subsequent departure cannot revive it.
  watch(router.currentRoute, route => {
    if (route.name === 'accounts' && source) slot.take(source)
  })

  const saved = source && slot.take(source)
  // No width change and no potentially folded grid: leave the ordinary
  // return entirely to the router, including native scroll anchoring.
  if (!source || !saved || saved.width === window.innerWidth || saved.filter !== slot.filter()) return
  // Adjust once against the displayed list. No waiting for polling or
  // second jump on refresh. Native anchoring takes over after this frame.
  const target = { ...source, afterRouter: true, guardPageFocus: true, top: saved.top }
  onBeforeUnmount(restoreScroll(target, [() => {
    if (!ordinary() || document.hidden || topModal() || document.activeElement?.closest('main') ||
      saved.filter !== slot.filter()) return false
    const row = account(saved.id)
    if (row?.edit_instance !== saved.instance || row.created_at !== saved.created) return false
    const card = document.getElementById('account-detail-' + saved.id)?.closest('.account-summary')
    if (!card || !directory.value?.contains(card)) return false
    const y = window.scrollY
    const limit = document.documentElement.scrollHeight - window.innerHeight
    if (Math.abs(y - Math.min(saved.top, limit)) > 1) return false // reader moved before first frame
    const edge = headerEdge()
    const rect = card.getBoundingClientRect()
    if (edge >= window.innerHeight || rect.height < 1) return false
    const start = y + rect.top - edge
    const last = Math.ceil(start + rect.height) - 1
    target.top = Math.max(Math.ceil(start), Math.min(last, start + saved.fraction * rect.height))
    return Math.abs(target.top - y) >= 0.5
  }], router.currentRoute))
}
