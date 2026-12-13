const two = (value: number) => String(value).padStart(2, '0')

function localMinute(date: Date) {
  if (!Number.isFinite(date.getTime())) return ''
  const day = [String(date.getFullYear()).padStart(4, '0'), two(date.getMonth() + 1), two(date.getDate())].join('-')
  return `${day}T${two(date.getHours())}:${two(date.getMinutes())}`
}

// Match the gateway's decimalNumber, including separators *between* digits only.
export function historyNumber(raw = '') {
  const decimal = raw.trim().replace(/(\d)_(?=\d)/g, '$1')
  if (!/^[+-]?(?:\d+(?:\.\d*)?|\.\d+)(?:e[+-]?\d+)?$/i.test(decimal)) return NaN
  const value = Number(decimal)
  return Number.isFinite(value) ? value : NaN
}

// The history query only adds a predicate for positive bounds. Zero means unbounded.
export function historyWindow({ since, until }: { since?: string; until?: string }) {
  return { since: historyNumber(since) || 0, until: historyNumber(until) || Infinity }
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
  if (
    typeof routeValue === 'string' &&
    historyNumber(routeValue) >= 0 &&
    (shownMinute ?? localHistoryMinute(routeValue)) === draft
  ) return routeValue
  if (!draft) return ''
  // Date silently advances through a clock jump. Never submit the shifted minute
  // or treat an invalid input (null) as a cleared optional bound ('').
  // HTML uses an unsigned year; Date requires a signed six-digit year above 9999.
  const date = new Date(draft.replace(/^\d{5,6}(?=-)/, year => '+' + year.padStart(6, '0')))
  return localMinute(date) === draft ? String(date.getTime() / 1000) : null
}
