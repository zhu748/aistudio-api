export interface MeowWrapForm {
  enabled: boolean
  deep_think: boolean
  custom_persona: string
}

/** Preserve only explicit user edits on reload without clobbering server changes. */
export function meowWrapPatch(
  base: MeowWrapForm,
  draft: MeowWrapForm,
  latest: MeowWrapForm = base,
): Partial<MeowWrapForm> {
  const patch: Partial<MeowWrapForm> = {}
  if (draft.enabled !== base.enabled && draft.enabled !== latest.enabled) {
    patch.enabled = draft.enabled
  }
  if (draft.deep_think !== base.deep_think && draft.deep_think !== latest.deep_think) {
    patch.deep_think = draft.deep_think
  }
  if (draft.custom_persona !== base.custom_persona && draft.custom_persona !== latest.custom_persona) {
    patch.custom_persona = draft.custom_persona
  }
  return patch
}
