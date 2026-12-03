// A datetime-local field shows a local minute, not necessarily the exact route instant.
export function localHistoryMinute(timestamp: string) {
  const date = new Date(Number(timestamp) * 1000)
  const local = new Date(date.getTime() - date.getTimezoneOffset() * 60000)
  return Number.isFinite(local.getTime()) ? local.toISOString().slice(0, 16) : ''
}

export function historyTimeBound(draft: string, routeValue: unknown): string {
  // Retain the original seconds (and the DST occurrence) only for this route's unchanged field.
  if (
    typeof routeValue === 'string' &&
    /^[+-]?(?:\d+(?:\.\d*)?|\.\d+)(?:e[+-]?\d+)?$/i.test(routeValue.trim()) &&
    Number(routeValue) >= 0 &&
    localHistoryMinute(routeValue) === draft
  ) return routeValue
  return draft ? String(new Date(draft).getTime() / 1000) : ''
}
