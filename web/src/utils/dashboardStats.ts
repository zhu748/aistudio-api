import type { ModelStatItem, RequestMetricsResponse } from '@/types/stats.ts'

const finite = Number.isFinite
const optional = (n?: number | null) => n == null || finite(n)
// Intl.DateTimeFormat rejects instants outside the JS Date range.
const timestamp = (seconds: number) => finite(seconds) && Math.abs(seconds) <= 8.64e12

function usage(row: ModelStatItem) {
  return finite(row?.requests) && finite(row.total_tokens) && optional(row.success_rate)
}

function summary(row: ModelStatItem) {
  return usage(row) && finite(row.success) && finite(row.prompt_tokens) && finite(row.completion_tokens)
    && optional(row.attempts) && optional(row.reasoning_tokens) && optional(row.cached_tokens)
    && optional(row.retry_rate) && optional(row.latency_p95_ms) && optional(row.first_byte_p50_ms)
}

function model(row: ModelStatItem) {
  return summary(row) && optional(row.latency_p50_ms) && optional(row.first_byte_p95_ms)
    && (row.accounts == null || (Array.isArray(row.accounts) && row.accounts.every(account =>
      usage(account) && typeof account.account_id === 'string' && typeof account.name === 'string'
      && optional(account.latency_p95_ms))))
}

function table<T>(rows: Record<string, T>, valid: (row: T) => boolean) {
  if (!rows || typeof rows !== 'object' || Array.isArray(rows)) return false
  for (const key in rows) if (!valid(rows[key])) return false
  return true
}

// Only the fields rendered by the dashboard. Check once before publishing a
// snapshot, not on each view, sort or chart interaction.
export function hasDashboardStats(stats: RequestMetricsResponse) {
  return timestamp(stats?.since) && timestamp(stats.until) && stats.since <= stats.until
    && finite(stats.active) && finite(stats.interval_seconds) && stats.interval_seconds > 0
    && typeof stats.history_enabled === 'boolean' && finite(stats.history_days)
    && summary(stats.totals) && finite(stats.totals.errors) && finite(stats.totals.rate_limited)
    && Array.isArray(stats.series) && stats.series.every(point =>
      timestamp(point?.timestamp) && finite(point.requests) && finite(point.success) && finite(point.total_tokens))
    && table(stats.models, model) && table(stats.keys, usage)
    && table(stats.accounts, row => usage(row) && typeof row.name === 'string')
}
