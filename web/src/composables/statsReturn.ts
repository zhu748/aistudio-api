import { inject, nextTick, onBeforeUnmount, onBeforeUpdate, onMounted, onUpdated, shallowRef, watch, type InjectionKey } from 'vue'
import { useRoute, useRouter, type RouteLocationNormalized } from 'vue-router'
import { emptyModelTable, type useSystemStore } from '@/stores/system.ts'
import { topModal } from './modalScroll.ts'
import { createHistoryReturns, historyEntry, type HistoryEntry } from './historyEntry.ts'
import { restoreScroll, type ScrollTarget } from './scrollReturn.ts'

type Link = { row: string; link: string }
type Control = HTMLAnchorElement | HTMLButtonElement
type Locator = Link | { row: string; link: null }
type Position = { top: number; left: number }
type Origin = Link & Position & { keyboard: boolean; range: string }
type Reading = { id: string; width: number; scroll: number } &
  ({ kind: 'account'; top: number } | { kind: 'model'; ratio: number })
type Grid = { left: number; end: boolean; range: string; reading?: Reading }
type Visit = { controls: ReturnType<typeof emptyModelTable>; generation: number; origin?: Origin; grid?: Grid }

export function createStatsReturn() {
  return createHistoryReturns<Visit>(({ controls, origin, grid }) => {
    const size = controls.search.length + controls.sort.length + controls.expanded.length
    if (origin) return size + origin.row.length + origin.link.length + origin.range.length
    return size + (grid?.range.length ?? 0) + (grid?.reading?.id.length ?? 0)
  })
}

export const statsReturnKey: InjectionKey<ReturnType<typeof createStatsReturn>> = Symbol()

// Resolve during the router's own scroll, not a second scroll after paint.
// The resolved route is unique even for two history entries at the same URL.
const readings = new WeakMap<RouteLocationNormalized, (top: number) => number | false | undefined>()
export function statsScroll(to: RouteLocationNormalized, saved: { top: number; left: number }) {
  const resolve = readings.get(to)
  if (!resolve) return saved
  readings.delete(to)
  const top = resolve(saved.top)
  return top === false ? false : top === undefined ? saved : { ...saved, top }
}

// Match the raw row ID and control together. Model totals and details
// share a URL; the account and key tables can share names or even IDs.
// Neither the display order nor the URL bounds survive a refresh.
function findControl(table: HTMLDivElement, { row, link }: Locator) {
  if (row.includes('\0') || link?.includes('\0')) return
  const control = link === null ? 'button[data-stats-toggle]' : `a[data-stats-link="${CSS.escape(link)}"]`
  const matches = table.querySelectorAll<Control>(`tr[data-stats-row="${CSS.escape(row)}"] ${control}`)
  if (matches.length === 1) return matches[0]
}

function originOf(el: Control): Locator | undefined {
  const row = el.closest<HTMLElement>('tr[data-stats-row]')?.dataset.statsRow
  if (row === undefined) return
  if (el instanceof HTMLButtonElement) return { row, link: null }
  const link = el.dataset.statsLink
  if (link) return { row, link }
}

const headerBottom = () => document.querySelector('header.sticky')?.getBoundingClientRect().bottom ?? 0

// The mobile drawer can make the table inert. Locate the row at the
// reading line by geometry, not hit testing or walking every account.
function centerRow(body: HTMLTableSectionElement | null, y: number) {
  if (!body) return
  const bounds = body.getBoundingClientRect()
  if (y < bounds.top || y >= bounds.bottom) return
  let lo = 0, hi = body.rows.length
  while (lo < hi) {
    const index = (lo + hi) >>> 1
    const row = body.rows[index]
    const r = row.getBoundingClientRect()
    if (y < r.top) hi = index
    else if (y >= r.bottom) lo = index + 1
    else return { row, r }
  }
}

function readingAtCenter(table: HTMLDivElement, link?: HTMLAnchorElement): Reading | undefined {
  const modal = topModal()
  if (document.hidden || (modal && modal.panel()?.id !== 'console-navigation')) return
  const scroll = window.scrollY
  if (!link && !scroll) return
  const y = (headerBottom() + window.innerHeight) / 2
  const account = link && centerRow(link.closest('tbody'), y)
  if (account) {
    const id = account.row.querySelector<HTMLAnchorElement>('a[data-stats-link]')?.dataset.statsLink
    if (id) return { kind: 'account', id, top: account.r.top, width: window.innerWidth, scroll }
    return
  }
  if (!scroll) return
  const model = centerRow(table.querySelector('.model-table > tbody'), y)
  if (!model || !model.row.querySelector('button[data-stats-toggle]')) return
  const id = model.row.dataset.statsRow
  // The same model can be a compact row or a much taller card. Keep
  // the reading line inside the row, even across repeated layout changes.
  if (id) return { kind: 'model', id, ratio: (y - model.r.top) / model.r.height, width: window.innerWidth, scroll }
}

function readingTop(table: HTMLDivElement, row: string, reading: Reading) {
  const control = findControl(table, reading.kind === 'model'
    ? { row: reading.id, link: null } : { row, link: reading.id })
  const r = control?.closest('tr')?.getBoundingClientRect()
  if (!r?.height) return
  const header = headerBottom()
  const last = window.innerHeight - r.height
  if (last < header) return
  if (reading.kind === 'model') {
    const offset = Math.max(1, Math.min(r.height - 1, reading.ratio * r.height))
    const y = (header + window.innerHeight) / 2 - offset
    return window.scrollY + r.top - Math.max(header, Math.min(last, y))
  }
  const y = reading.top >= header && reading.top <= last ? reading.top : (header + last) / 2
  return window.scrollY + r.top - y
}

// At narrow widths the detail grid scrolls; in table layout a long name
// expands its parent and the outer model table scrolls instead. Keep only
// the signed offset, never a DOM node or an index into the old rows.
function scrollBox(el: Control) {
  let table = el.closest('table')
  while (table?.parentElement) {
    const box = table.parentElement
    if (box.clientWidth && box.scrollWidth > box.clientWidth) return box
    table = box.closest('table')
  }
}

function tableViewport(el: Control) {
  const box = scrollBox(el)
  if (!box) return
  // Client and scroll offsets are unscaled even under CSS zoom.
  const rect = box.getBoundingClientRect()
  const scale = rect.width / box.offsetWidth
  const left = rect.left + box.clientLeft * scale
  return { box, scale, left, right: left + box.clientWidth * scale }
}

// A wide link can fill the grid with its centre outside it. Hit-test
// the visible slice, retaining the vertical centre and overlay checks.
function visiblePosition(el: Control, bounds = tableViewport(el)) {
  if (document.hidden || topModal()) return
  const r = el.getBoundingClientRect()
  const left = Math.max(r.left, bounds?.left ?? 0, 0)
  const right = Math.min(r.left + r.width, bounds?.right ?? window.innerWidth, window.innerWidth)
  if (right > left && el.contains(document.elementFromPoint((left + right) / 2, r.top + r.height / 2))) {
    return { top: r.top, left: bounds?.box.scrollLeft ?? 0 }
  }
}

// Preserve the viewport position of the control, not the absolute document
// offset of the row it used to occupy. Respect the actual sticky header
// and a shorter viewport if the layout changed while away.
function align(el: Control, { top, left }: Position, mode: 'live' | 'mount' | 'reuse') {
  const live = mode === 'live'
  const active = document.activeElement
  if (active !== document.body && !(live && active === el)) return false
  if (document.hidden || topModal()) return false
  const r = el.getBoundingClientRect()
  if (!r.width || !r.height || getComputedStyle(el).visibility !== 'visible') return false
  const bounds = tableViewport(el)
  if (bounds) {
    const { box, scale } = bounds
    // A fresh grid starts at zero. A scrollbar move may have happened
    // before its scroll event; a reused grid can have another visit's offset.
    if (mode === 'mount' && box.scrollLeft) return false
    // A shorter name may have left the saved slice. Project the new
    // position first so only one horizontal write is needed.
    const shift = (left - box.scrollLeft) * scale
    if (r.right - shift < bounds.left + 1 || r.left - shift > bounds.right - 1) {
      left = box.scrollLeft + (r.left + r.width / 2 - (bounds.left + bounds.right) / 2) / scale
    }
    if (box.scrollLeft !== left) box.scrollLeft = left
  }
  // A reader may have left a sliver under the header. No change in
  // position needs no correction; on a move, use the nearest clear edge.
  if (live && Math.abs(r.top - top) <= 0.5) return !!visiblePosition(el, bounds)
  const header = headerBottom()
  const last = window.innerHeight - r.height
  if (last < header) return false
  const y = live ? Math.max(header, Math.min(top, last))
    : top < header || top > last ? (header + last) / 2 : top
  if (Math.abs(r.top - y) > 0.5) window.scrollBy({ top: r.top - y })
  return !!visiblePosition(el, bounds)
}

export function useStatsReturn(system: ReturnType<typeof useSystemStore>) {
  const tables = shallowRef<HTMLDivElement>()
  const slot = inject(statsReturnKey, null)
  const range = () => JSON.stringify(system.appliedStatsRange)
  // Keep a node only in the mounted table. Missing href means this was
  // restored and can only be carried over a history traversal, not a push.
  let intent: (Link & { el: HTMLAnchorElement; keyboard: boolean; range: string; href?: string }) | undefined
  function clear() { intent = undefined }
  function activate(event: MouseEvent) {
    clear()
    if (!event.isTrusted || event.defaultPrevented || event.button !== 0 ||
      event.ctrlKey || event.metaKey || event.shiftKey || event.altKey) return
    const target = event.target
    const el = target instanceof HTMLAnchorElement ? target : target instanceof Element && target.closest('a')
    const keyboard = event.detail === 0
    if (!el || (keyboard && el !== document.activeElement)) return
    // The first requests chunk can still be loading when a poll updates
    // the URL. Check the push against the URL activated, not the new one.
    const origin = originOf(el)
    const href = el.getAttribute('href')
    if (origin?.link && href) intent = { ...origin, href, el, keyboard, range: range() }
  }
  const bindings = { tables, activate, clear }
  if (!slot) return bindings
  const route = useRoute()
  const router = useRouter()
  const generation = () => system.historyGeneration
  let source: HistoryEntry | undefined
  let pending: { target: ScrollTarget; origin: Origin; cancel: () => void } | undefined
  // Reading innerWidth in setup can force a layout of the half-built
  // narrow page. Mount still precedes the router's scroll and any input.
  let afterMount: (() => void) | undefined
  onMounted(() => { afterMount?.(); afterMount = undefined })

  // Vue can move a keyed row by detaching it, blurring even the exact
  // same link or toggle. Sample focus at render, not at request start:
  // a reader can move or scroll away while the GET runs. Toggles only
  // participate here, never as navigation or history origins.
  let live: (Locator & Position & { el: Control; activation: typeof intent }) | undefined
  onBeforeUpdate(() => {
    live = undefined
    const el = document.activeElement
    if (!(el instanceof HTMLAnchorElement || el instanceof HTMLButtonElement) || !tables.value?.contains(el) ||
      !document.hasFocus()) return
    const position = visiblePosition(el)
    if (!position) return
    const origin = originOf(el)
    if (origin && findControl(tables.value, origin) === el) {
      live = { ...origin, el, ...position, activation: intent?.el === el ? intent : undefined }
    }
  })
  onUpdated(() => {
    const saved = live
    live = undefined
    if (!saved || !source || !slot.owns() || historyEntry(source.path)?.position !== source.position ||
      !document.hasFocus() || !tables.value || findControl(tables.value, saved) !== saved.el) return
    const { el, activation } = saved
    if (!align(el, saved, 'live')) return
    if (document.activeElement === document.body) el.focus({ preventScroll: true })
    // A transient blur must not drop an already activated URL while
    // loading the requests chunk. Focus alone never creates an intent.
    if (activation && document.activeElement === el) intent = activation
  })

  function leaving(to: HistoryEntry | undefined, traversal: boolean) {
    if (traversal && pending?.target.focus) return pending.origin
    if (!intent || intent.range !== range()) return
    const { el, href, keyboard } = intent
    if (!tables.value?.contains(el) ||
      (document.activeElement !== el && (keyboard || document.activeElement !== document.body))) return
    const origin = originOf(el)
    if (!origin || origin.row !== intent.row || origin.link !== intent.link) return
    const opened = traversal ? !href : href && to && source &&
      to.position === source.position + 1 && to.path === href
    const position = opened && visiblePosition(el)
    if (position && findControl(tables.value, origin) === el) {
      return { ...origin, keyboard, ...position, range: intent.range }
    }
  }

  // A sidebar trip has no activated stats link. Sample the model grid
  // before the drawer removes inert; never listen during scroll.
  function detailLink() {
    if (!system.modelTable.expanded) return
    const link = tables.value?.querySelector<HTMLAnchorElement>('a[data-stats-link^="account:"]')
    if (link && originOf(link)?.row === system.modelTable.expanded) return link
  }
  let outgoing: Grid | undefined
  watch(() => route.query, () => {
    outgoing = undefined
    if (!source || !tables.value || intent?.href === route.fullPath || pending?.target.focus) return
    const link = detailLink()
    const box = link && scrollBox(link)
    const left = box?.scrollLeft ?? 0
    const reading = readingAtCenter(tables.value, link)
    // At the last column, follow the edge if the viewport changes width.
    const end = !!box && Math.abs(left) >= box.scrollWidth - box.clientWidth - 0.5
    if (left || reading) outgoing = { left, end, range: range(), reading }
  }, { flush: 'sync' })

  const leave = () => {
    live = undefined
    slot.leave(source, () => {
      const to = historyEntry(route.fullPath)
      const origin = leaving(to, !!to && slot.traversing(to))
      const saved: Visit = { controls: { ...system.modelTable }, generation: generation(), origin }
      // A long row ID must not evict the column or the controls.
      if (!origin && outgoing && source) {
        if (outgoing.reading && !slot.fits(source.path, { ...saved, grid: outgoing })) outgoing.reading = undefined
        if (slot.fits(source.path, { ...saved, grid: outgoing })) saved.grid = outgoing
      }
      return saved
    })
    pending?.cancel()
    pending = undefined
    // The tables can be reused between two visits with an identical URL.
    const active = document.activeElement
    if (intent && !intent.href && active === intent.el) intent.el.blur()
    clear()
  }
  onBeforeUnmount(leave)
  watch(() => route.query, () => {
    if (route.name !== 'dashboard') return
    const next = historyEntry(route.fullPath)
    const visit = next && source?.position !== next.position ? slot.take(next) : undefined
    const mode = source ? 'reuse' : 'mount'
    leave()
    source = next
    // Keep the last selection on ordinary sidebar visits, not on a lost
    // return. A successful history clear invalidates the old controls.
    if (!next || visit === undefined) return
    const saved = visit?.generation === generation() ? visit : undefined
    Object.assign(system.modelTable, saved?.controls ?? emptyModelTable())
    const origin = saved?.origin
    if (!origin && saved && (saved.controls.expanded || saved.grid?.reading)) {
      const { grid, controls } = saved
      const previous = controls.expanded ? outgoing?.left ?? 0 : 0
      const valid = () => {
        const current = system.modelTable
        return slot.owns() && source === next && historyEntry(next.path)?.position === next.position &&
          saved.generation === generation() && (!grid || grid.range === range()) &&
          controls.expanded === current.expanded && controls.sort === current.sort && controls.search === current.search &&
          !document.hidden && !topModal() && !tables.value?.contains(document.activeElement)
      }
      const reading = grid?.reading
      const offerReading = () => {
        if (!reading || reading.width === window.innerWidth) return
        const to = router.currentRoute.value
        const start = window.scrollY
        readings.set(to, top => {
          // A scrollbar or focus move can precede delivery of its event.
          if (window.scrollY !== start || tables.value?.contains(document.activeElement)) return false
          if (!valid() || !tables.value || top !== reading.scroll || system.statsError !== null) return
          return readingTop(tables.value, controls.expanded, reading)
        })
        // No router position (e.g. the view appeared only after a
        // network read): discard the proposal, never retry it later.
        void nextTick(() => readings.delete(to))
      }
      if (mode === 'mount') afterMount = offerReading
      else offerReading()
      if (!grid?.left && !previous) return
      // Align the displayed snapshot once, before paint. Recheck identity,
      // focus and an already moved scrollbar. Never pan again on refresh.
      void nextTick(() => {
        if (!valid()) return
        const link = detailLink()
        const box = link && scrollBox(link)
        if (!box || (box.scrollLeft && box.scrollLeft !== previous)) return
        const left = grid?.end ? Math.sign(grid.left) * (box.scrollWidth - box.clientWidth) : grid?.left ?? 0
        if (box.scrollLeft !== left) box.scrollLeft = left
      })
      return
    }
    if (!origin || origin.range !== range()) return

    const focus = () => {
      const el = tables.value && findControl(tables.value, origin)
      if (!(el instanceof HTMLAnchorElement) || !align(el, origin, mode)) return
      if (origin.keyboard) el.focus({ preventScroll: true })
      if (!origin.keyboard || document.activeElement === el) intent = { ...origin, el }
    }
    const target = { ...next, afterRouter: true, focus }
    const ready = () => system.loading ? undefined : system.statsError === null
    const controls = () => [generation(), range(), ...Object.values(system.modelTable)]
    const layout = { loading: () => system.loading, anchor: () => tables.value }
    pending = { target, origin, cancel: restoreScroll(target, [ready], controls, layout) }
  }, { immediate: true })
  return bindings
}
