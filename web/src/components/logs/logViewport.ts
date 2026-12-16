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

export function alignLog(pane: HTMLElement, row: Element, savedOffset: number) {
  const rect = row.getBoundingClientRect()
  // Wrapping can make the old offset taller than the entire row. Aim
  // just inside its top edge: rounding scrollTop to a device pixel must
  // not leave a sliver of the previous row as our next bookmark.
  const offset = rect.height + savedOffset > 0 ? savedOffset : -0.5 / (window.devicePixelRatio || 1)
  const shift = rect.top - pane.getBoundingClientRect().top - offset
  if (shift) pane.scrollTop += shift
}

// The router scrolls after mount. A wider layout can put the saved
// outer offset beyond the page bottom. Never move the outer page here.
export function restoredTop(top: number) {
  const page = document.scrollingElement
  if (!page || window.scrollY === top) return top
  return Math.min(top, page.scrollHeight - page.clientHeight)
}
