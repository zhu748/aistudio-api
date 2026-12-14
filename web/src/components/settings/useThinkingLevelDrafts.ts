import { shallowReactive } from 'vue'
import { THINKING_LEVEL_NAMES } from '@/components/config/schema.ts'
import type { ThinkingLevelModel, UpdateThinkingLevelsConfigRequest } from '@/types/system.ts'

// Keep only explicit edits. A later selection owns its field even if the user
// selects the old baseline again while a different value is being saved.
function draftField<T extends string | boolean>(
  tentative: () => boolean,
  baseline: (m: ThinkingLevelModel) => T,
  available: (m: ThinkingLevelModel, choice: T) => boolean = () => true,
) {
  const edits = shallowReactive(new Map<string, { value: T }>())
  const sent = new Map<string, { value: T }>()
  function selected(m: ThinkingLevelModel) {
    const edit = edits.get(m.id)
    return edit && available(m, edit.value) ? edit : undefined
  }
  const paused = (m: ThinkingLevelModel) => !selected(m) ? edits.get(m.id)?.value : undefined
  const value = (m: ThinkingLevelModel) => selected(m)?.value ?? baseline(m)
  const dirty = (m: ThinkingLevelModel) => value(m) !== baseline(m)

  function set(m: ThinkingLevelModel, next: T) {
    if (next === baseline(m) && !sent.has(m.id) && !tentative()) edits.delete(m.id)
    else edits.set(m.id, { value: next })
  }

  function submit(m: ThinkingLevelModel) {
    const edit = selected(m)
    if (edit && edit.value !== baseline(m)) {
      sent.set(m.id, edit)
      return edit.value
    }
  }

  function settle(saved: boolean) {
    if (saved) {
      for (const [id, edit] of sent) if (edits.get(id) === edit) edits.delete(id)
    }
    sent.clear()
  }

  function receive(models: ThinkingLevelModel[]) {
    if (!edits.size) return
    for (const m of models) if (edits.get(m.id)?.value === baseline(m)) edits.delete(m.id)
  }

  return {
    value, paused, dirty, set, submit, settle, receive,
    edited: (id: string) => edits.has(id),
    reset: (id: string) => edits.delete(id), clear: () => edits.clear(),
  }
}

export function chipLabel(code: number): string {
  return THINKING_LEVEL_NAMES[code] ?? String(code)
}

export function useThinkingLevelDrafts(tentative = () => false) {
  const level = draftField(tentative, m => m.level ?? '', (m, choice) =>
    !choice || m.supportedLevels.some(code => chipLabel(code) === choice))
  const locked = draftField(tentative, m => m.locked ?? m.effectiveLocked)
  const isDirty = (m: ThinkingLevelModel) => m.supportedLevels.length > 0 && (level.dirty(m) || locked.dirty(m))

  function submit(models: ThinkingLevelModel[]): UpdateThinkingLevelsConfigRequest {
    const entries: UpdateThinkingLevelsConfigRequest['models'] = []
    for (const m of models) {
      if (!isDirty(m)) continue
      const l = level.submit(m), lock = locked.submit(m)
      const entry: (typeof entries)[number] = { model: m.id }
      if (l !== undefined) entry.level = l || null // An explicit choice to inherit, not an omitted field.
      if (lock !== undefined) entry.locked = lock
      entries.push(entry)
    }
    return { models: entries }
  }

  return {
    level, locked, isDirty, submit,
    edited: (m: ThinkingLevelModel) => level.edited(m.id) || locked.edited(m.id),
    receive(models: ThinkingLevelModel[]) { level.receive(models); locked.receive(models) },
    settle(saved: boolean) { level.settle(saved); locked.settle(saved) },
    resetRow(m: ThinkingLevelModel) { level.reset(m.id); locked.reset(m.id) },
    resetAll() { level.clear(); locked.clear() },
  }
}
