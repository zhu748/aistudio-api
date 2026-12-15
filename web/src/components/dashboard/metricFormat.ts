// Same defaults as Number.toLocaleString(), shared by all model rows.
const count = new Intl.NumberFormat().format

export function formatCount(value?: number | null) {
  return value == null ? '—' : count(value)
}

export function formatMsAsSeconds(ms?: number | null) {
  return ms == null ? '—' : `${(ms / 1000).toFixed(2)}s`
}

export function formatPercent(percent?: number | null) {
  return percent == null ? '—' : `${percent.toFixed(1)}%`
}

// The offset identifies each local hour even when the clock repeats.
export function dashboardTimeFormat() {
  return new Intl.DateTimeFormat('zh-CN', {
    year: 'numeric', month: '2-digit', day: '2-digit', hour: '2-digit', minute: '2-digit',
    hourCycle: 'h23', timeZoneName: 'shortOffset',
  })
}
