export interface ConfigYamlSource {
  yaml_content: string
  yaml_revision: string | null
}
export interface ReconnectConfig {
  disconnect_grace_seconds: number
  source: 'default' | 'yaml' | 'env' | 'invalid'
  base_revision: string | null
}
interface LoggingWriteFields {
  dump_requests: boolean
  dump_to_file: boolean
  dump_dir: string
  upstream_snapshot_keep: number
}
interface LoggingConfig extends LoggingWriteFields {
  log_level: string
  debug_env_active: boolean
}
export interface SystemConfig extends ConfigYamlSource, Partial<LoggingConfig> {
  port: number
  proof_server_url?: string
  proxy_configured: boolean
  auth_enabled: boolean
  web_password_set?: boolean
  rotator_drift_count?: number
}
export interface UpdateLoggingConfigRequest extends Partial<LoggingWriteFields> {
  level?: string
}
export interface UpdateLoggingConfigResponse extends LoggingConfig {
  ok: boolean
}

export interface HealthCheckResponse {
  status: string
}
export interface ApiKeyItem {
  /** 稳定短标识（SHA-256 前 12 位）：编辑/删除用它而非明文密钥。 */
  id?: string
  name: string
  key: string
  created_at?: string | null
  /** 创建该密钥时的客户端来源 IP（仅面板创建时记录）。 */
  created_by_ip?: string | null
  /** config = 面板创建（可改可删）；env = 环境变量注入（只读）。 */
  source?: 'config' | 'env'
  /** true 表示 key 字段是脱敏串（未配置管理密码的回退会话）。 */
  masked?: boolean
}

export interface CreateApiKeyRequest {
  name?: string
  key?: string
}

export interface UpdateApiKeyRequest {
  name: string
}

export interface AvailableModelItem {
  id: string
  displayName: string
}

export interface ThoughtSignatureLogMeta {
  direction: 'outbound' | 'inbound'
  protocol: string
  status: 'ok' | 'fallback' | 'warn' | 'partial' | 'dropped'
  attempt?: number
  // Outbound fields
  client_model_turns?: number
  client_fc_total?: number
  client_fc_signed?: number
  client_fc_missing?: number
  client_fc_unsigned_lead?: number
  client_thought_signed?: number
  client_tail_signed?: number
  client_dropped?: number
  client_sources?: string[]
  warm_hits?: number
  cold_hits?: number
  skip_fills?: number
  conflicts?: number
  misses?: number
  continuation_reused?: boolean
  continuation_sent?: boolean
  upstream_real?: number
  upstream_skip?: number
  upstream_fc_unsigned?: number
  /** Model turns whose first functionCall went upstream bare (the real 400 risk). */
  upstream_fc_unsigned_lead?: number
  // Inbound fields
  upstream_total?: number
  by_carrier?: Record<string, number>
  cached_warm?: boolean
  cached_cold?: boolean
  cache_status?: string
  cache_note?: string
  client_total?: number
  client_carriers?: string[]
  drop_reasons?: string[]
  fingerprints?: string[]
}

export interface LogEntry {
  category?: 'model' | 'system'
  model?: string
  account_id?: string
  stage?: string
  request_id?: string
  sig_meta?: ThoughtSignatureLogMeta
  ts: string
  ts_ms: number
  level: string
  name: string
  message: string
}

export interface TagStopConfig {
  enabled: boolean
  tag: string
  count: number
  exempt_tag: string
}

export interface AntiTruncationConfig {
  yaml_revision: string | null
  enabled: boolean
  tool_name: string
  preset_tool_name?: string
  meow_compat?: boolean
  tag_stop?: TagStopConfig
  variants: {
    enabled: boolean
    models: string[]
  }
  available_models: AvailableModelItem[]
}

export interface UpdateAntiTruncationConfigRequest {
  base_revision: string
  enabled?: boolean
  tool_name?: string
  preset_tool_name?: string
  meow_compat?: boolean
  tag_stop?: Partial<TagStopConfig>
  variants_enabled?: boolean
  models?: string[]
}

export interface MeowWrapConfig {
  yaml_revision: string | null
  enabled: boolean
  deep_think: boolean
  custom_persona: string
  env_override?: string
}

export interface UpdateMeowWrapConfigRequest {
  base_revision: string
  enabled?: boolean
  deep_think?: boolean
  custom_persona?: string
}

export interface CacheReplayStats {
  stream_active: number
  stream_ready: number
  complete_active: number
  complete_ready: number
}

export interface EnhancementsConfig {
  yaml_revision: string | null
  hide_native_thinking: {
    enabled: boolean
  }
  cache_replay: {
    enabled: boolean
    ttl_seconds: number
    max_entries: number
    stats?: CacheReplayStats
  }
}

export interface UpdateEnhancementsConfigRequest {
  base_revision: string
  hide_native_thinking?: {
    enabled?: boolean
  }
  cache_replay?: {
    enabled?: boolean
    ttl_seconds?: number
    max_entries?: number
  }
}

/** 思考强度面板：设置值的来源（模型级显式 / 模型档案 / 模型默认）。 */
export type ThinkingLevelSource = 'model' | 'profile' | 'default'

/** 思考强度面板中的单个模型条目（目录元数据 × 当前设置）。 */
export interface ThinkingLevelModel {
  id: string
  displayName: string
  /** 上游 ListModels 报告的可用档位（线上枚举值，升序）。 */
  supportedLevels: number[]
  /** 上游浏览器默认档位；null 表示无思考能力或未报告。 */
  defaultLevel: number | null
  /** 模型级显式档位；null 表示未设置（沿用档案 / 默认）。 */
  level: string | null
  /** 模型级显式锁定；null 表示未设置（沿用档案锁定）。 */
  locked: boolean | null
  /** 档案 + 模型级合并后的生效档位与锁定。 */
  effectiveLevel: string | null
  effectiveLocked: boolean
  source: ThinkingLevelSource
  isImageModel: boolean
  isVideoModel: boolean
  isAudioModel: boolean
}

export interface ThinkingLevelsConfig {
  models: ThinkingLevelModel[]
  /** 已在 config.yaml 中设置、但不在当前目录中的模型（供面板提示）。 */
  unlisted: string[]
}

/** 批量保存请求：未出现的键表示不改动；`level: null` 表示清除档位覆盖。 */
export interface UpdateThinkingLevelsConfigRequest {
  models: {
    model: string
    level?: string | number | null
    locked?: boolean
  }[]
}

export interface RotatorDriftItem {
  path: string
  kind: 'missing' | 'outdated' | 'diff'
  current?: unknown
  recommended?: unknown
  message: string
}

export interface QuotaResetInfo {
  timezone: string
  next_reset_at: string
  seconds_until_reset: number
}

export interface RotatorSettings {
  max_retries: number
  strategy: 'sticky' | 'round_robin' | 'least_used' | string
  stickiness_bonus: number
  stickiness_threshold: number
  drip_penalty: number
  tier_weights: Record<string, number>
  cooldowns: {
    rate_limited_short: number
    rate_limited_drip: number
    rate_limited_drip_extended: number
    [key: string]: number
  }
}

export interface TierQuotaMatch {
  exact?: string[]
  prefixes?: string[]
  contains?: string[]
}

export interface TierQuotaRule {
  match: string | TierQuotaMatch
  daily_limit: number
  daily_token_limit?: number
}

export interface TierQuotaTierConfig {
  default_limit?: number
  default_token_limit?: number
  [ruleKey: string]: TierQuotaRule | number | undefined
}

export type TierQuotaOverrideValue =
  | number
  | Record<string, number | { daily_limit?: number; daily_token_limit?: number }>

export type TierQuotaConfig = Record<string, TierQuotaTierConfig | Record<string, TierQuotaOverrideValue>> & {
  overrides?: Record<string, TierQuotaOverrideValue>
}

export interface RotatorConfigResponse {
  yaml_revision: string | null
  rotator: RotatorSettings
  tier_quotas: TierQuotaConfig
  defaults: {
    rotator: RotatorSettings
    tier_quotas: TierQuotaConfig
  }
  drift: RotatorDriftItem[]
  reset_info: QuotaResetInfo
}

export interface UpdateRotatorConfigRequest {
  base_revision: string
  rotator?: RotatorSettings
  tier_quotas?: TierQuotaConfig
}

export interface SyncRotatorDefaultsRequest {
  base_revision: string
  sync_rotator?: boolean
  sync_quotas?: boolean
  preserve_overrides?: boolean
}
