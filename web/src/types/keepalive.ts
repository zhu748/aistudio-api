export interface KeepaliveConfig {
  /** 表单值：运行时覆盖生效中为覆盖值，否则 env 注入字段预填 env 值、其余为 yaml 值 */
  url: string
  interval: number
  allow_private: boolean
  /** 保活任务当前是否在运行（运行态） */
  running: boolean
  /** 环境变量注入标注（key → env 名；面板保存可覆盖，重启后回退） */
  env_overrides?: Record<string, string>
  /** 面板保存的运行时覆盖是否生效中 */
  runtime_override_active?: boolean
  /** config.yaml 落盘值（供前端展示「保存后将被面板值覆盖」） */
  yaml_revision: string
  yaml_url?: string
  yaml_interval?: number
  yaml_allow_private?: boolean
}

export interface UpdateKeepaliveConfigRequest {
  base_revision?: string
  url: string
  interval: number
  allow_private: boolean
}

export interface CookieKeepaliveConfig {
  enabled: boolean
  interval_minutes: number
  allow_direct_rotate: boolean
  yaml_revision?: string
  env_overrides?: Record<string, string>
}

export interface CookieKeepaliveError {
  account_id: string
  time: string
  error: string
}

export interface CookieKeepaliveRow {
  id: string
  email?: string | null
  auth_user: string
  enabled: boolean
  needs_verification: boolean
  rotated_at?: number | null
  age_minutes?: number | null
  ok: boolean
  skipped?: boolean
  changed: boolean
  status?: number
  error?: string
  note?: string
  checked_at_text?: string
  last_ok_text?: string
  error_at_text?: string
}

export interface CookieKeepaliveSnapshot {
  running: boolean
  last_run?: number | null
  last_run_text?: string
  last_duration_ms?: number | null
  ok: number
  skipped: number
  failed: number
  changed: number
  errors: CookieKeepaliveError[]
  rows: CookieKeepaliveRow[]
  config: CookieKeepaliveConfig
}

export interface CookieKeepaliveBatchResult {
  ok: boolean
  ok_count: number
  skipped_count: number
  failed_count: number
  changed_count: number
  summary?: string
  error?: string
}

