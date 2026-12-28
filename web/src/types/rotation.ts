type RotationOutcomeCounts = Record<'requests' | 'success' | 'rate_limited' | 'errors', number>

export interface ModelDailyDetail extends RotationOutcomeCounts {
  prompt_tokens: number
  completion_tokens: number
  reasoning_tokens: number
  cached_tokens: number
  total_tokens: number
  configured_quota: number
  daily_token_limit?: number
  quota_used_percent: number
  cooldown_remaining: number
  shared_cooldown_from?: string
  drip_mode: boolean
  is_available: boolean
  limit_badge?: string
  last_limit_reason?: string
}

export interface AccountRotationStats extends RotationOutcomeCounts {
  availability?: 'ready' | 'partial' | 'expired' | 'disabled'
  name?: string
  email?: string | null
  auth_user?: string
  tier?: string
  enabled?: boolean
  verification_required?: boolean
  group?: string
  notes?: string
  today_total_requests?: number
  today_total_tokens?: number
  last_used?: string | null
  last_rate_limited?: string | null
  is_available?: boolean
  session_expired?: boolean
  session_expired_until?: number
  network_avoid_until?: number
  auth_errors?: number
  cooldown_remaining?: number
  // 整表替换，账号行只跟踪到字段级；不要在表内写入。
  model_cooldowns?: Readonly<Record<string, number>>
  today_models?: Readonly<Record<string, Readonly<ModelDailyDetail>>>
  model_requests?: Readonly<Record<string, number>>
  model_rate_limited?: Readonly<Record<string, number>>
  model_drip_mode?: Readonly<Record<string, boolean>>
  unsupported_models?: Readonly<Record<string, { until: number; reason?: string; recorded_at?: string }>>
}

export interface UpstreamKeepaliveStatus {
  enabled: boolean
  installed: boolean
  interval_seconds: number
  pings_sent: number
  acks_received: number
  last_error: string | null
}

export interface RotationStatusResponse {
  enabled: boolean
  mode: string
  accounts: Record<string, AccountRotationStats>
  upstream_keepalive?: UpstreamKeepaliveStatus
  message?: string
}

export type RotationSummaryResponse = Omit<RotationStatusResponse, 'accounts'> & {
  accounts: Record<string, Pick<AccountRotationStats,
    'enabled' | 'verification_required' | 'availability' | 'is_available' | 'session_expired'
  >>
}

export interface ClearCooldownRequest {
  account_id?: string
  model?: string
}
