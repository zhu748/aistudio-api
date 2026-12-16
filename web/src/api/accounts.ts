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
  PresetPreview,
} from '@/types'

export const editKey = { name: 'name_edit', notes: 'notes_edit', proxy_url: 'proxy_edit' } as const
export type EditField = keyof typeof editKey
export type EditResult = Pick<Account, 'id' | 'edit_instance' | typeof editKey[EditField]> & Partial<Pick<Account, EditField>>

export function editRevision(row: EditResult, field: EditField) {
  const tag = row[editKey[field]]
  return tag === undefined ? row.edit_instance : tag
}

// The display flags may be newer or older than the list's profile revision.
// Send both, never the full account (which can contain proxy credentials).
export type ToggleTarget = Pick<Account, 'id' | 'delete_revision' | 'enabled' | 'verification_required'>

export type ActiveAccount = Account & { active_revision?: string }

export function validProfileRevision(revision: unknown): revision is string {
  return typeof revision === 'string' && /^[0-9a-f]{32}$/.test(revision)
}

export interface CookieGroupPreview {
  revision: string
  members: Pick<Account, 'id' | 'name'>[]
}

const groupMembersPath = (cookieId: string) => `/api/accounts/group/${encodeURIComponent(cookieId)}/members`

const presetPath = (id: string) => `/api/accounts/presets/${encodeURIComponent(id)}`

// Each account belongs to exactly one result list. Changes must be a
// duplicate-free subset of the corresponding result, not just equal counts.
function validPresetPreview(id: string, plan: PresetPreview) {
  if (plan?.preset_id !== id || typeof plan.preset_name !== 'string' || !plan.preset_name ||
    typeof plan.blocked !== 'boolean' || typeof plan.revision !== 'string' || !/^[a-f0-9]{64}$/.test(plan.revision)) return false
  const ids = new Set<string>()
  function add(list: string[]) {
    if (!Array.isArray(list)) return false
    for (const item of list) {
      if (typeof item !== 'string' || !item.trim() || ids.has(item)) return false
      ids.add(item)
    }
    return true
  }
  function subset(list: string[], changes: string[]) {
    const result = new Set(list)
    return Array.isArray(changes) && changes.every(item => result.delete(item))
  }
  return add(plan.enabled_account_ids) && add(plan.disabled_account_ids) && add(plan.missing_account_ids) &&
    subset(plan.enabled_account_ids, plan.enable_ids) && subset(plan.disabled_account_ids, plan.disable_ids)
}

function sameIDs(ids: string[], expected: string[]) {
  return Array.isArray(ids) && ids.length === expected.length && ids.every((id, i) => id === expected[i])
}

export const accountsApi = {
  async list(signal?: AbortSignal): Promise<Account[]> {
    const rows = await request<Account[]>('/api/accounts', { signal, expectedStatus: 200 })
    if (!Array.isArray(rows) || !rows.every(row => typeof row?.id === 'string' && row.id.trim())) {
      throw new Error('账号列表响应不完整')
    }
    return rows
  },

  async getActive(signal?: AbortSignal): Promise<ActiveAccount | null> {
    try {
      const active = await request<ActiveAccount>('/api/accounts/active', { signal, expectedStatus: 200 })
      if (typeof active?.id !== 'string' || !active.id.trim()) throw new Error('激活账号响应不完整')
      return active
    } catch (err) {
      // An empty/disabled pool is authoritative; a transient or unrelated 404 is not.
      if (err instanceof ApiError && err.status === 404 && err.detail === '没有活跃账号') return null
      throw err
    }
  },

  async activate(id: string, instance: string, revision: string) {
    const receipt = await request<{ ok: boolean; id: string; edit_instance: string; previous_revision: string }>('/api/accounts/activate/checked', {
      method: 'POST', expectedStatus: 200,
      body: JSON.stringify({ id, expected_instance: instance, expected_active_revision: revision }),
    })
    if (receipt?.ok !== true || receipt.id !== id || receipt.edit_instance !== instance || receipt.previous_revision !== revision) {
      throw new Error('激活回执与所选账号不符')
    }
    return receipt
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

  async delete(id: string, revision: string) {
    const receipt = await request<{ ok: boolean; id: string; revision: string; deleted: boolean }>('/api/accounts/delete/checked', {
      method: 'POST', expectedStatus: 200,
      body: JSON.stringify({ id, expected_revision: revision }),
    })
    if (receipt?.ok !== true || receipt.id !== id || receipt.revision !== revision || typeof receipt.deleted !== 'boolean') {
      throw new Error('删除回执与子账号不符')
    }
    return receipt
  },

  // Old PATCH routes silently ignore new conditions. Never retry through them.
  async updateProfile(id: string, field: EditField, value: string | null, revision: string): Promise<EditResult> {
    const receipt = await request<{
      ok: boolean; id: string; field: string; value: string | null
      revision: string; edit_instance: string; edit_revision: string
    }>('/api/accounts/profile/checked', {
      method: 'POST', expectedStatus: 200,
      body: JSON.stringify({ id, field, value, expected_revision: revision }),
    })
    if (receipt?.ok !== true || receipt.id !== id || receipt.field !== field || receipt.revision !== revision ||
      !validProfileRevision(receipt.edit_instance) || !validProfileRevision(receipt.edit_revision)) {
      throw new Error('未能确认账号资料保存结果，草稿已保留，请核对后重试。')
    }
    return { id, edit_instance: receipt.edit_instance, [field]: receipt.value, [editKey[field]]: receipt.edit_revision }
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
  async previewCookieGroup(cookieId: string, signal?: AbortSignal): Promise<unknown> {
    const preview = await request<{ profiles_checked?: boolean }>(groupMembersPath(cookieId), { signal })
    if (preview?.profiles_checked !== true) throw new Error('无法核对整组账号资料，请升级服务后再删除。')
    return preview
  },
  async deleteCookieGroup(cookieId: string, revision: string): Promise<{ deleted: number }> {
    const receipt = await request<{ deleted: number; revision: string }>(`${groupMembersPath(cookieId)}?expected_revision=${encodeURIComponent(revision)}`, {
      method: 'DELETE', expectedStatus: 200,
    })
    if (receipt?.revision !== revision) throw new Error('删除回执与凭据组不符')
    return receipt
  },
  importBundle(req: ImportBundleRequest): Promise<ImportBundleResponse> {
    return request<ImportBundleResponse>('/api/accounts/import-bundle', {
      method: 'POST',
      body: JSON.stringify(req),
    })
  },

  async toggle(target: ToggleTarget, enabled: boolean) {
    const { id, delete_revision: revision, enabled: previous, verification_required: pending } = target
    const receipt = await request<{ ok: boolean; id: string; revision: string; enabled: boolean }>('/api/accounts/toggle/checked', {
      method: 'POST', expectedStatus: 200,
      body: JSON.stringify({
        id, enabled, expected_revision: revision, expected_enabled: previous, expected_verification_required: pending,
      }),
    })
    if (receipt?.ok !== true || receipt.id !== id || receipt.revision !== revision || receipt.enabled !== enabled) {
      throw new Error('账号启停回执与确认内容不符')
    }
    return receipt
  },

  async updateGroup(id: string, group: string, revision: string) {
    // Legacy PUT ignores unknown conditions. A move must never fall back to it.
    const receipt = await request<{ ok: boolean; id: string; revision: string; group: string }>('/api/accounts/move/checked', {
      method: 'POST', expectedStatus: 200,
      body: JSON.stringify({ id, group, expected_revision: revision }),
    })
    if (receipt?.ok !== true || receipt.id !== id || receipt.revision !== revision || receipt.group !== group) {
      throw new Error('分组回执与确认内容不符')
    }
    return receipt
  },

  async listGroups(signal?: AbortSignal): Promise<string[]> {
    const groups = await request<unknown>('/api/accounts/groups/list', { signal, expectedStatus: 200 })
    if (!Array.isArray(groups) || !groups.every(group => typeof group === 'string')) throw new Error('分组列表不完整')
    return groups
  },

  batchToggleGroup(group: string, enabled: boolean): Promise<{ ok: boolean; count: number; group: string; enabled: boolean }> {
    return request(`/api/accounts/groups/${encodeURIComponent(group)}/toggle`, {
      method: 'POST',
      body: JSON.stringify({ enabled }),
    })
  },

  async listPresets(signal?: AbortSignal): Promise<AccountPreset[]> {
    const rows = await request<AccountPreset[]>('/api/accounts/presets/list', { signal, expectedStatus: 200 })
    const strings = (list: unknown) => Array.isArray(list) && list.every(item => typeof item === 'string')
    const ids = new Set<string>()
    if (!Array.isArray(rows)) throw new Error('方案列表不完整')
    for (const row of rows) {
      if (typeof row?.id !== 'string' || !row.id || ids.has(row.id) || typeof row.name !== 'string' ||
        typeof row.is_system !== 'boolean' || typeof row.action !== 'string' ||
        (row.description !== undefined && typeof row.description !== 'string') ||
        !strings(row.account_ids) || !strings(row.target_groups) || !strings(row.target_tiers)) {
        throw new Error('方案列表不完整')
      }
      ids.add(row.id)
    }
    return rows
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

  async deletePreset(id: string, revision: string) {
    const result = await request<{ ok: boolean; preset_id: string; revision: string }>(`${presetPath(id)}/delete/checked`, {
      method: 'POST', expectedStatus: 200, body: JSON.stringify({ expected_revision: revision }),
    })
    if (result?.ok !== true || result.preset_id !== id || result.revision !== revision) {
      throw new Error('方案删除回执不符')
    }
  },

  async previewPreset(id: string, signal: AbortSignal): Promise<PresetPreview> {
    const plan = await request<PresetPreview>(`${presetPath(id)}/preview`, { signal, expectedStatus: 200 })
    if (!validPresetPreview(id, plan)) throw new Error('预览名单不完整，未应用方案。')
    return plan
  },

  async applyPreset(plan: PresetPreview): Promise<ApplyPresetResponse> {
    // The legacy /apply endpoint ignores the request body. Never fall back to it.
    const result = await request<ApplyPresetResponse>(`${presetPath(plan.preset_id)}/apply/checked`, {
      expectedStatus: 200,
      method: 'POST',
      body: JSON.stringify({ expected_revision: plan.revision }),
    })
    if (result?.ok !== true || result.preset_id !== plan.preset_id || result.preset_name !== plan.preset_name ||
      result.enabled_count !== plan.enabled_account_ids.length || result.disabled_count !== plan.disabled_account_ids.length ||
      !sameIDs(result.enabled_account_ids, plan.enabled_account_ids) || !sameIDs(result.disabled_account_ids, plan.disabled_account_ids)) {
      throw new Error('应用回执与预览名单不符')
    }
    return result
  },
}
