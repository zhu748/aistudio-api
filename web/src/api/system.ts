import { request } from './client.ts'
import type {
  RotationStatusResponse,
  RotationSummaryResponse,
  ClearCooldownRequest,
  SystemConfig,
  ApiKeyItem,
  CreateApiKeyRequest,
  UpdateApiKeyRequest,
  UpdateLoggingConfigRequest,
  UpdateLoggingConfigResponse,
  AntiTruncationConfig,
  UpdateAntiTruncationConfigRequest,
  MeowWrapConfig,
  UpdateMeowWrapConfigRequest,
  EnhancementsConfig,
  UpdateEnhancementsConfigRequest,
  ThinkingLevelsConfig,
  UpdateThinkingLevelsConfigRequest,
  KeepaliveConfig,
  CookieKeepaliveConfig,
  CookieKeepaliveSnapshot,
  CookieKeepaliveBatchResult,
  ReconnectConfig,
  UpdateKeepaliveConfigRequest,
  RotatorConfigResponse,
  UpdateRotatorConfigRequest,
  SyncRotatorDefaultsRequest,
} from '@/types'


export const systemApi = {
  getRotation(signal?: AbortSignal): Promise<RotationStatusResponse> {
    return request<RotationStatusResponse>('/rotation', { signal, expectedStatus: 200 })
  },

  getRotationSummary(signal?: AbortSignal): Promise<RotationSummaryResponse> {
    return request<RotationSummaryResponse>('/rotation/summary', { signal, expectedStatus: 200 })
  },

  clearCooldown(req: ClearCooldownRequest = {}): Promise<{ ok: boolean; accounts: Record<string, unknown> }> {
    return request('/rotation/clear-cooldown', {
      method: 'POST',
      body: JSON.stringify(req),
    })
  },
  clearUnsupported(req: ClearCooldownRequest): Promise<{ ok: boolean; cleared: boolean; accounts: Record<string, unknown> }> {
    return request('/rotation/clear-unsupported', {
      method: 'POST',
      body: JSON.stringify(req),
    })
  },
  cleanupGhosts(): Promise<{ ok: boolean; cleaned_count: number; cleaned_ids: string[]; accounts: Record<string, unknown> }> {
    return request('/rotation/cleanup-ghosts', {
      method: 'POST',
    })
  },


  forceNextAccount(): Promise<{ ok: boolean; account: { id: string; name: string; email: string | null } }> {
    return request('/rotation/next', {
      method: 'POST',
    })
  },

  getConfig(signal?: AbortSignal): Promise<SystemConfig> {
    return request<SystemConfig>('/config', { signal, expectedStatus: 200 })
  },

  updateConfigYaml(yamlContent: string, baseRevision: string): Promise<{ ok: boolean; message: string; yaml_revision: string }> {
    return request('/config/yaml', {
      method: 'PUT',
      body: JSON.stringify({ yaml_content: yamlContent, base_revision: baseRevision }),
    })
  },

  updateLoggingConfig(req: UpdateLoggingConfigRequest): Promise<UpdateLoggingConfigResponse> {
    return request<UpdateLoggingConfigResponse>('/config/logging', {
      method: 'PUT',
      body: JSON.stringify(req),
    })
  },

  getAntiTruncationConfig(): Promise<AntiTruncationConfig> {
    return request<AntiTruncationConfig>('/config/anti-truncation')
  },

  updateAntiTruncationConfig(req: UpdateAntiTruncationConfigRequest): Promise<AntiTruncationConfig & { ok: boolean }> {
    return request('/config/anti-truncation', {
      method: 'PUT',
      body: JSON.stringify(req),
    })
  },

  getMeowWrapConfig(): Promise<MeowWrapConfig> {
    return request<MeowWrapConfig>('/config/meow-wrap')
  },

  updateMeowWrapConfig(req: UpdateMeowWrapConfigRequest): Promise<MeowWrapConfig & { ok: boolean }> {
    return request('/config/meow-wrap', {
      method: 'PUT',
      body: JSON.stringify(req),
    })
  },

  getEnhancementsConfig(): Promise<EnhancementsConfig> {
    return request<EnhancementsConfig>('/config/enhancements')
  },

  updateEnhancementsConfig(req: UpdateEnhancementsConfigRequest): Promise<EnhancementsConfig & { ok: boolean }> {
    return request('/config/enhancements', {
      method: 'PUT',
      body: JSON.stringify(req),
    })
  },

  getRotatorConfig(signal?: AbortSignal): Promise<RotatorConfigResponse> {
    return request<RotatorConfigResponse>('/config/rotator', { signal })
  },

  updateRotatorConfig(req: UpdateRotatorConfigRequest): Promise<RotatorConfigResponse & { ok: boolean }> {
    return request('/config/rotator', {
      method: 'PUT',
      body: JSON.stringify(req),
    })
  },

  syncRotatorDefaults(req: SyncRotatorDefaultsRequest): Promise<RotatorConfigResponse & { ok: boolean }> {
    return request('/config/rotator/sync-defaults', {
      method: 'POST',
      body: JSON.stringify(req),
    })
  },

  /** `refresh=true` 跳过目录缓存立即向上游重拉（面板「刷新」按钮）。 */
  getThinkingLevelsConfig(refresh = false, signal?: AbortSignal): Promise<ThinkingLevelsConfig> {
    return request<ThinkingLevelsConfig>(
      `/config/thinking-levels${refresh ? '?refresh=true' : ''}`, { signal },
    )
  },

  updateThinkingLevelsConfig(
    req: UpdateThinkingLevelsConfigRequest,
  ): Promise<ThinkingLevelsConfig & { ok: boolean }> {
    return request('/config/thinking-levels', {
      method: 'PUT',
      body: JSON.stringify(req),
    })
  },

  getKeepaliveConfig(signal?: AbortSignal): Promise<KeepaliveConfig> {
    return request<KeepaliveConfig>('/config/keepalive', { signal })
  },

  getReconnectConfig(signal?: AbortSignal): Promise<ReconnectConfig> {
    return request('/config/reconnect', { signal })
  },

  updateReconnectConfig(seconds: number, revision: string): Promise<ReconnectConfig> {
    return request('/config/reconnect', {
      method: 'PUT',
      body: JSON.stringify({ disconnect_grace_seconds: seconds, base_revision: revision }),
    })
  },

  updateKeepaliveConfig(req: UpdateKeepaliveConfigRequest): Promise<KeepaliveConfig> {
    return request<KeepaliveConfig>('/config/keepalive', {
      method: 'PUT',
      body: JSON.stringify(req),
    })
  },

  getCookieKeepaliveConfig(signal?: AbortSignal): Promise<CookieKeepaliveConfig> {
    return request<CookieKeepaliveConfig>('/config/cookie-keepalive', { signal })
  },

  updateCookieKeepaliveConfig(
    req: Partial<Pick<CookieKeepaliveConfig, 'enabled' | 'interval_minutes' | 'allow_direct_rotate'>> & {
      base_revision?: string
    },
  ): Promise<CookieKeepaliveConfig & { ok?: boolean }> {
    return request('/config/cookie-keepalive', {
      method: 'PUT',
      body: JSON.stringify(req),
    })
  },

  getCookieKeepaliveStatus(signal?: AbortSignal): Promise<CookieKeepaliveSnapshot> {
    return request<CookieKeepaliveSnapshot>('/api/accounts/keepalive', { signal })
  },

  runCookieKeepalive(req: { account_id?: string; force?: boolean } = {}): Promise<CookieKeepaliveBatchResult> {
    return request<CookieKeepaliveBatchResult>('/api/accounts/keepalive/run', {
      method: 'POST',
      body: JSON.stringify(req),
    })
  },

  listApiKeys(signal?: AbortSignal): Promise<ApiKeyItem[]> {
    return request<ApiKeyItem[]>('/api-keys', { signal })
  },

  createApiKey(req: CreateApiKeyRequest): Promise<ApiKeyItem> {
    return request<ApiKeyItem>('/api-keys', {
      method: 'POST',
      body: JSON.stringify(req),
    })
  },

  deleteApiKey(keyValue: string): Promise<{ ok: boolean }> {
    return request<{ ok: boolean }>(`/api-keys/${encodeURIComponent(keyValue)}`, {
      method: 'DELETE',
    })
  },

  updateApiKeyName(keyValue: string, req: UpdateApiKeyRequest): Promise<ApiKeyItem> {
    return request<ApiKeyItem>(`/api-keys/${encodeURIComponent(keyValue)}`, {
      method: 'PUT',
      body: JSON.stringify(req),
    })
  },

  clearLogs(): Promise<{
    ok: boolean; removed: number; total: number; capacity: number
    ring_id?: string; cleared_through?: number; ring_seq?: number
  }> {
    return request('/api/logs?with_cursor=1', { method: 'DELETE' })
  },

  /**
   * 换取一次性 SSE 票据（POST，携带 Authorization 头）。
   * EventSource 无法带请求头，且不应把管理密码放进 URL，
   * 因此先用正常鉴权换取短时一次性票据，再附加到 SSE 的 URL 上。
   */
  createLogStreamTicket(signal?: AbortSignal): Promise<{ ok: boolean; ticket: string }> {
    return request('/api/logs/stream-ticket', { method: 'POST', signal })
  },
}
