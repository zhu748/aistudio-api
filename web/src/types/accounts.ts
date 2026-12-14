import type { AccountRotationStats } from './rotation.ts'

export interface Account {
  id: string
  name: string
  email: string | null
  created_at: string
  last_used?: string | null
  auth_user: string
  cookie_id?: string | null
  tier?: string
  enabled: boolean
  verification_required?: boolean
  group: string
  notes?: string
  name_revision?: string
  notes_revision?: string
  proxy_url?: string | null
  proxy_revision?: string
  delete_revision?: string
  group_revision?: string
  // Unchanged fields inherit edit_instance, never the legacy content hashes.
  edit_instance?: string
  name_edit?: string
  notes_edit?: string
  proxy_edit?: string
}

export type AccountWithStats = Omit<Account, 'last_used' | 'auth_user' | 'email'> &
  Partial<AccountRotationStats> & {
    auth_user: string
    email: string | null
    last_used?: string | null
  }

export interface AccountPreset {
  id: string
  name: string
  description?: string
  action: 'snapshot' | 'enable_all' | 'disable_all' | 'filter_tier' | 'filter_group' | string
  account_ids: string[]
  target_tiers: string[]
  target_groups: string[]
  is_system: boolean
  delete_revision?: string
  created_at?: string
  updated_at?: string
}

export interface CreatePresetRequest {
  name: string
  description?: string
  action?: string
  account_ids?: string[]
  target_tiers?: string[]
  target_groups?: string[]
}

export interface SnapshotPresetRequest {
  request_id: string
  expected_account_ids: string[]
  name: string
  description?: string
}

interface PresetResult {
  preset_id: string
  preset_name: string
  enabled_account_ids: string[]
  disabled_account_ids: string[]
}

export interface PresetPreview extends PresetResult {
  revision: string
  blocked: boolean
  enable_ids: string[]
  disable_ids: string[]
  missing_account_ids: string[]
}

export interface ApplyPresetResponse extends PresetResult {
  ok: boolean
  enabled_count: number
  disabled_count: number
}

export interface ImportCookiesRequest {
  cookies: string
  name?: string
  email?: string
  account_id?: string
  auth_user?: string
  tier?: string
  /** 可选：导入时直接绑定出口代理；也可写在 cookies 文本里由后端自动识别 */
  proxy_url?: string | null
}

export interface ImportCookiesResponse {
  account_id: string
  name: string
  cookie_count: number
  auth_user: string
  tier?: string
  proxy_url?: string | null
}

export interface ProbeAndImportRequest {
  cookies: string
  name_prefix?: string
  /** 可选：探测与后续请求共用该代理；留空则从 cookies 文本中自动识别 */
  proxy_url?: string | null
}

export interface ProbeAndImportResponse {
  imported_count: number
  accounts: Account[]
}

export interface BundleAccountItem {
  id?: string
  name?: string
  email?: string
  cookies: string
  auth_user?: string
  tier?: string
  proxy_url?: string | null
}

export interface ImportBundleRequest {
  file_path?: string
  content?: string
  accounts?: BundleAccountItem[]
}

export interface ImportBundleResponse {
  imported_count: number
  accounts: Account[]
}
