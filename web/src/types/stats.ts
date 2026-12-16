export interface ModelStatItem {
  requests: number
  success: number
  rate_limited: number
  errors: number
  prompt_tokens: number
  completion_tokens: number
  reasoning_tokens?: number
  cached_tokens?: number
  total_tokens: number
  accounts?: (ModelStatItem & { account_id: string; name: string })[]
  finish_reasons?: Record<string, number>
  last_used?: string | null
  attempts?: number
  retried?: number
  success_rate?: number | null
  retry_rate?: number | null
  latency_p50_ms?: number | null
  latency_p95_ms?: number | null
  first_byte_p50_ms?: number | null
  first_byte_p95_ms?: number | null
  results?: Record<string, number>
}

export interface RequestMetricsResponse {
  models: Record<string, ModelStatItem>
  totals: ModelStatItem
  accounts: Record<string, ModelStatItem & { name: string }>
  keys: Record<string, ModelStatItem>
  series: (ModelStatItem & { timestamp: number })[]
  since: number
  until: number
  interval_seconds: number
  history_days: number
  history_enabled: boolean
  active: number
}
