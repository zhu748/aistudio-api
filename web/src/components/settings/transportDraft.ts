import type { TagStopConfig } from '@/types/system.ts'

export interface TransportForm {
  enabled: boolean
  variants_enabled: boolean
  models: string[]
  preset_tool_name?: string
  meow_compat?: boolean
  tag_stop?: TagStopConfig
}

function sameTagStop(a?: TagStopConfig, b?: TagStopConfig): boolean {
  if (!a && !b) return true
  if (!a || !b) return false
  return a.enabled === b.enabled && a.tag === b.tag && a.count === b.count && a.exempt_tag === b.exempt_tag
}

/** Preserve only the user's edits, including individual checkbox choices, on reload. */
export function transportPatch(base: TransportForm, draft: TransportForm, latest = base): Partial<TransportForm> {
  const patch: Partial<TransportForm> = {}
  for (const key of ['enabled', 'variants_enabled'] as const) {
    if (draft[key] !== base[key] && draft[key] !== latest[key]) patch[key] = draft[key]
  }
  if (draft.preset_tool_name !== undefined && draft.preset_tool_name !== base.preset_tool_name && draft.preset_tool_name !== latest.preset_tool_name) {
    patch.preset_tool_name = draft.preset_tool_name
  }
  if (draft.meow_compat !== undefined && draft.meow_compat !== base.meow_compat && draft.meow_compat !== latest.meow_compat) {
    patch.meow_compat = draft.meow_compat
  }
  if (draft.tag_stop !== undefined && !sameTagStop(draft.tag_stop, base.tag_stop) && !sameTagStop(draft.tag_stop, latest.tag_stop)) {
    patch.tag_stop = { ...draft.tag_stop }
  }
  if (draft.models !== base.models) {
    const before = new Set(base.models)
    const chosen = new Set(draft.models)
    const current = new Set(latest.models)
    const added = [...chosen].filter(id => !before.has(id) && !current.has(id))
    const retained = latest.models.filter(id => !before.has(id) || chosen.has(id))
    if (added.length || retained.length !== latest.models.length) patch.models = [...retained, ...added]
  }
  return patch
}
