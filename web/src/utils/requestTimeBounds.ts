const two = (value: number) => String(value).padStart(2, '0')

function localMinute(date: Date) {
  if (!Number.isFinite(date.getTime())) return ''
  const day = [String(date.getFullYear()).padStart(4, '0'), two(date.getMonth() + 1), two(date.getDate())].join('-')
  return `${day}T${two(date.getHours())}:${two(date.getMinutes())}`
}

// Go's TrimSpace includes NEL but not the BOM. Neither can occur inside a number.
function numericToken(raw: string) {
  return raw.includes('\uFEFF') ? '' : raw.replace(/\u0085/g, ' ').trim()
}

// Only for comparing a response or snapshot to the URL. Send the original
// spelling to intRange, including invalid strings and integers beyond 2^53.
export function historyPage(raw: string) {
  const page = numericToken(raw)
  return /^\+?\d(?:_?\d)*(?:\.0+)?$/.test(page) ? Number(page.replace(/_/g, '')) : NaN
}

// Match the gateway's decimalNumber, including separators *between* digits only.
export function historyNumber(raw = '') {
  const decimal = numericToken(raw).replace(/(\d)_(?=\d)/g, '$1')
  if (!/^[+-]?(?:\d+(?:\.\d*)?|\.\d+)(?:e[+-]?\d+)?$/i.test(decimal)) return NaN
  const value = Number(decimal)
  // Only a literal zero may disable a bound; a nonzero decimal can round to ±0.
  if (value === 0 && !/^[+-]?[0.]+(?:e|$)/i.test(decimal)) return NaN
  return Number.isFinite(value) ? value : NaN
}

// The history query only adds a predicate for positive bounds. Zero means unbounded.
export function historyWindow({ since, until }: { since?: string; until?: string }) {
  const end = historyNumber(until ?? '0')
  return { since: historyNumber(since ?? '0'), until: end === 0 ? Infinity : end }
}

// A datetime-local field shows a local minute, not necessarily the exact route instant.
export function localHistoryMinute(timestamp: string) {
  return localMinute(new Date(historyNumber(timestamp) * 1000))
}

export function invalidLocalTime(isStart: boolean) {
  return `${isStart ? '开始' : '结束'}时间在本地时区不存在，请重新选择`
}

export function historyTimeBound(draft: string, routeValue?: unknown, shownMinute?: string): string | null {
  // Compare with the minute shown to the user, which may be from a different zone.
  if (typeof routeValue === 'string') {
    // An untouched field must keep even an invalid URL parameter: removing
    // it would turn a rejected request into a less restrictive one.
    const shown = shownMinute ?? (historyNumber(routeValue) >= 0 ? localHistoryMinute(routeValue) : undefined)
    if (shown === draft) return routeValue
  }
  if (!draft) return ''
  // Date silently advances through a clock jump. Never submit the shifted minute
  // or treat an invalid input (null) as a cleared optional bound ('').
  // HTML uses an unsigned year; Date requires a signed six-digit year above 9999.
  const date = new Date(draft.replace(/^\d{5,6}(?=-)/, year => '+' + year.padStart(6, '0')))
  return localMinute(date) === draft ? String(date.getTime() / 1000) : null
}
