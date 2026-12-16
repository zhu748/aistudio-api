import type { ModelOverrideItem, ThinkingConfig } from './types.ts'

// Profiles and model overrides share the level and lock rules, but not
// clearing semantics: the caller must store null or remove the override.
export type ThinkingSelection = NonNullable<ThinkingConfig['level']> | null

export function withThinkingLevel(rule: ModelOverrideItem, level: ThinkingSelection) {
  if (level === null) return null
  const previous = rule?.generation_config_defaults?.thinking_config || { mode: 1 }
  return { ...previous, level }
}

// Thinking strength occupies generationConfig[16] on the wire.
const THINKING_CONFIG_SLOT = 16

export function thinkingLocked(rule: ModelOverrideItem) {
  return rule.lock_generation_config_indexes?.includes(THINKING_CONFIG_SLOT) ?? false
}

export function withThinkingLock(rule: ModelOverrideItem, locked: boolean) {
  const indexes = (rule?.lock_generation_config_indexes ?? []).filter(index => index !== THINKING_CONFIG_SLOT)
  if (locked) {
    indexes.push(THINKING_CONFIG_SLOT)
    indexes.sort((a, b) => a - b)
  }
  return indexes
}
