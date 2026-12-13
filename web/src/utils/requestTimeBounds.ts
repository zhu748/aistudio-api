function localMinute(date: Date) {
  const local = new Date(date.getTime() - date.getTimezoneOffset() * 60000)
  return Number.isFinite(local.getTime()) ? local.toISOString().slice(0, 16) : ''
}

// A datetime-local field shows a local minute, not necessarily the exact route instant.
export function localHistoryMinute(timestamp: string) {
  return localMinute(new Date(Number(timestamp) * 1000))
}

export function invalidLocalTime(isStart: boolean) {
  return `${isStart ? '开始' : '结束'}时间在本地时区不存在，请重新选择`
}

export function historyTimeBound(draft: string, routeValue?: unknown): string | null {
  // Retain the original seconds (and the DST occurrence) only for this route's unchanged field.
  if (
    typeof routeValue === 'string' &&
    /^[+-]?(?:\d+(?:\.\d*)?|\.\d+)(?:e[+-]?\d+)?$/i.test(routeValue.trim()) &&
    Number(routeValue) >= 0 &&
    localHistoryMinute(routeValue) === draft
  ) return routeValue
  if (!draft) return ''
  // Date silently advances through a clock jump. Never submit the shifted minute
  // or treat an invalid input (null) as a cleared optional bound ('').
  const date = new Date(draft)
  return localMinute(date) === draft ? String(date.getTime() / 1000) : null
}
