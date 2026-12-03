export function formatMsAsSeconds(ms?: number | null) {
  return ms == null ? '—' : `${(ms / 1000).toFixed(2)}s`
}

export function formatPercent(percent?: number | null) {
  return percent == null ? '—' : `${percent.toFixed(1)}%`
}
