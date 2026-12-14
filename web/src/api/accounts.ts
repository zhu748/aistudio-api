import { ApiError, request } from './client.ts'
import type {
  Account,
  ImportCookiesRequest,
  ImportCookiesResponse,
  ProbeAndImportRequest,
  ProbeAndImportResponse,
  ImportBundleRequest,
  ImportBundleResponse,
  AccountPreset,
  CreatePresetRequest,
  SnapshotPresetRequest,
  ApplyPresetResponse,
} from '@/types'

type TextCondition = string | { revision: string }

export interface CookieGroupPreview {
  revision: string
  members: Pick<Account, 'id' | 'name'>[]
}

const groupMembersPath = (cookieId: string) => `/api/accounts/group/${encodeURIComponent(cookieId)}/members`

export const accountsApi = {
  list(signal?: AbortSignal): Promise<Account[]> {
    return request<Account[]>('/api/accounts', { signal })
  },

  async getActive(signal?: AbortSignal): Promise<Account | null> {
    try {
      return await request<Account>('/api/accounts/active', { signal })
    } catch (err) {
      // An empty/disabled pool is authoritative; a transient or unrelated 404 is not.
      if (err instanceof ApiError && err.status === 404 && err.detail === '没有活跃账号') return null
      throw err
    }
  },

  activate(id: string): Promise<Account> {
    return request<Account>(`/api/accounts/${encodeURIComponent(id)}/activate`, {
      method: 'POST',
    })
  },
  detectEmail(id: string): Promise<Account> {
    return request<Account>(`/api/accounts/${encodeURIComponent(id)}/detect-email`, {
      method: 'POST',
    })
  },
  detectTier(id: string): Promise<Account> {
    return request<Account>(`/api/accounts/${encodeURIComponent(id)}/detect-tier`, {
      method: 'POST',
    })
  },

  delete(id: string): Promise<{ ok: boolean }> {
    return request<{ ok: boolean }>(`/api/accounts/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    })
  },

  update(id: string, name: string, expected: TextCondition): Promise<Account> {
    return request<Account>(`/api/accounts/${encodeURIComponent(id)}`, {
      method: 'PATCH',
      body: JSON.stringify(typeof expected === 'string'
        ? { name, expected_name: expected }
        : { name, expected_name_revision: expected.revision }),
    })
  },

  importCookies(req: ImportCookiesRequest): Promise<ImportCookiesResponse> {
    return request<ImportCookiesResponse>('/api/accounts/import-cookies', {
      method: 'POST',
      body: JSON.stringify(req),
    })
  },

  probeAndImport(req: ProbeAndImportRequest): Promise<ProbeAndImportResponse> {
    return request<ProbeAndImportResponse>('/api/accounts/probe-import', {
      method: 'POST',
      body: JSON.stringify(req),
    })
  },
  previewCookieGroup(cookieId: string): Promise<unknown> {
    return request<unknown>(groupMembersPath(cookieId))
  },
  deleteCookieGroup(cookieId: string, revision: string): Promise<{ deleted: number }> {
    return request<{ deleted: number }>(`${groupMembersPath(cookieId)}?expected_revision=${encodeURIComponent(revision)}`, {
      method: 'DELETE',
    })
  },
  importBundle(req: ImportBundleRequest): Promise<ImportBundleResponse> {
    return request<ImportBundleResponse>('/api/accounts/import-bundle', {
      method: 'POST',
      body: JSON.stringify(req),
    })
  },

  toggle(id: string, enabled?: boolean): Promise<Account> {
    return request<Account>(`/api/accounts/${encodeURIComponent(id)}/toggle`, {
      method: 'POST',
      body: JSON.stringify({ enabled }),
    })
  },

  updateGroup(id: string, group: string, expectedGroup?: string): Promise<Account> {
    return request<Account>(`/api/accounts/${encodeURIComponent(id)}/group`, {
      method: 'PUT',
      body: JSON.stringify({ group, expected_group: expectedGroup }),
    })
  },

  updateNotes(id: string, notes: string, expected: TextCondition): Promise<Account> {
    return request<Account>(`/api/accounts/${encodeURIComponent(id)}/notes`, {
      method: 'PATCH',
      body: JSON.stringify(typeof expected === 'string'
        ? { notes, expected_notes: expected }
        : { notes, expected_notes_revision: expected.revision }),
    })
  },

  updateProxy(id: string, proxyUrl: string | null, expected: string): Promise<Account> {
    return request<Account>(`/api/accounts/${encodeURIComponent(id)}/proxy`, {
      method: 'PATCH',
      body: JSON.stringify({ proxy_url: proxyUrl, expected_proxy_revision: expected }),
    })
  },

  listGroups(signal?: AbortSignal): Promise<string[]> {
    return request<string[]>('/api/accounts/groups/list', { signal })
  },

  batchToggleGroup(group: string, enabled: boolean): Promise<{ ok: boolean; count: number; group: string; enabled: boolean }> {
    return request(`/api/accounts/groups/${encodeURIComponent(group)}/toggle`, {
      method: 'POST',
      body: JSON.stringify({ enabled }),
    })
  },

  listPresets(signal?: AbortSignal): Promise<AccountPreset[]> {
    return request<AccountPreset[]>('/api/accounts/presets/list', { signal })
  },

  createPreset(req: CreatePresetRequest): Promise<AccountPreset> {
    return request<AccountPreset>('/api/accounts/presets', {
      method: 'POST',
      body: JSON.stringify(req),
    })
  },

  async createSnapshotPreset(req: SnapshotPresetRequest): Promise<AccountPreset> {
    // Older POST routes ignore unknown fields, including request_id. Never
    // fall back to an endpoint that can silently duplicate an uncertain write.
    const saved = await request<AccountPreset>('/api/accounts/presets/snapshot/once', {
      expectedStatus: 200,
      method: 'POST',
      body: JSON.stringify(req),
    })
    const ids = new Set(req.expected_account_ids)
    if (saved?.id !== 'preset_' + req.request_id || saved.name !== req.name || saved.description !== (req.description ?? '') ||
      saved.action !== 'snapshot' || saved.is_system !== false ||
      !Array.isArray(saved.target_groups) || saved.target_groups.length ||
      !Array.isArray(saved.target_tiers) || saved.target_tiers.length || !Array.isArray(saved.account_ids) ||
      saved.account_ids.length !== ids.size || !saved.account_ids.every(id => ids.delete(id))) {
      throw new Error('快照回执与本次保存内容不符')
    }
    return saved
  },

  deletePreset(id: string): Promise<{ ok: boolean }> {
    return request<{ ok: boolean }>(`/api/accounts/presets/${encodeURIComponent(id)}`, {
      method: 'DELETE',
    })
  },

  applyPreset(id: string): Promise<ApplyPresetResponse> {
    return request<ApplyPresetResponse>(`/api/accounts/presets/${encodeURIComponent(id)}/apply`, {
      method: 'POST',
    })
  },
}
