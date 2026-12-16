import type { LogPage } from '@/api/operations.ts'

// Shared geometry for the live and archive panes. Sample only on departure.
export function firstVisibleLog(pane: HTMLElement, rows: HTMLCollection) {
  const top = pane.getBoundingClientRect().top
  let low = 0, high = rows.length
  while (low < high) {
    const mid = (low + high) >>> 1
    if (rows[mid]!.getBoundingClientRect().bottom <= top) low = mid + 1
    else high = mid
  }
  if (rows[low]) return { index: low, offset: rows[low].getBoundingClientRect().top - top }
}

export function alignLog(pane: HTMLElement, row: Element, savedOffset: number, scale = 1) {
  const rect = row.getBoundingClientRect()
  // Wrapping can make the old offset taller than the entire row. Aim
  // just inside its top edge: rounding scrollTop to a device pixel must
  // not leave a sliver of the previous row as our next bookmark.
  const offset = rect.height / scale + savedOffset > 0 ? savedOffset : -0.5 / (globalThis.devicePixelRatio || 1)
  const shift = (rect.top - pane.getBoundingClientRect().top) / scale - offset
  if (shift) pane.scrollTop += shift
}

// Blank slots are backups. Neither a malformed marker nor a repeated one
// identifies a row. Ignore the optional extension, not the page, on failure.
function archivePositions(page: LogPage) {
  const marks = page.positions
  if (page.source !== 'archive' || page.partial || page.dropped || !Array.isArray(marks)
    || marks.length !== page.items.length || !marks.every(mark => typeof mark === 'string'
      && (!mark || (mark.length === 22 && /^[A-Za-z0-9_-]+$/.test(mark))))) return
  return marks
}

export function archiveReading(pane: HTMLElement, rows: HTMLCollection, page: LogPage) {
  const marks = archivePositions(page)
  if (!marks || marks.length !== rows.length) return
  const hit = firstVisibleLog(pane, rows)
  const mark = hit && marks[hit.index]
  if (mark && marks.indexOf(mark) === marks.lastIndexOf(mark))
    return { mark, ...hit, pageSize: page.page_size }
}

export function archiveRow(rows: HTMLCollection, page: LogPage, mark: string) {
  const marks = archivePositions(page)
  if (!marks || !mark || marks.length !== rows.length) return
  const index = marks.indexOf(mark)
  if (index >= 0 && index === marks.lastIndexOf(mark)) return rows[index]
}

// The router scrolls after mount. A wider layout can put the saved
// outer offset beyond the page bottom. Never move the outer page here.
export function restoredTop(top: number) {
  const page = document.scrollingElement
  if (!page || window.scrollY === top) return top
  return Math.min(top, page.scrollHeight - page.clientHeight)
}
