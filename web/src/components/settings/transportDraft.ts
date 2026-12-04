export interface TransportForm {
  enabled: boolean
  variants_enabled: boolean
  models: string[]
}

/** Preserve only the user's edits, including individual checkbox choices, on reload. */
export function transportPatch(base: TransportForm, draft: TransportForm, latest = base): Partial<TransportForm> {
  const patch: Partial<TransportForm> = {}
  for (const key of ['enabled', 'variants_enabled'] as const) {
    if (draft[key] !== base[key] && draft[key] !== latest[key]) patch[key] = draft[key]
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
