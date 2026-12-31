// The same severity drives filtering and presentation, including legacy aliases.
const info = { rank: 20, badge: 'bg-sky-500/15 text-sky-300 border-sky-500/30', accent: 'border-l-transparent' }
const warning = { rank: 30, badge: 'bg-amber-500/15 text-amber-300 border-amber-500/30', accent: 'border-l-amber-400 bg-amber-950/15' }
const critical = { rank: 50, badge: 'bg-rose-500/25 text-rose-300 border-rose-500/40', accent: 'border-l-rose-500 bg-rose-950/30' }
const levels = new Map([
  ['DEBUG', { rank: 10, badge: 'bg-slate-800 text-slate-400 border-slate-700', accent: 'border-l-transparent' }],
  ['WARNING', warning], ['WARN', warning],
  ['ERROR', { rank: 40, badge: 'bg-rose-500/15 text-rose-400 border-rose-500/30', accent: 'border-l-rose-500 bg-rose-950/20' }],
  ['CRITICAL', critical], ['FATAL', critical],
])

export function logLevel(level?: string) {
  return levels.get(level?.trim().toUpperCase() ?? '') ?? info
}
