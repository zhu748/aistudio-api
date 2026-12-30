import { expect, test } from 'bun:test'
import { meowWrapPatch } from '../src/components/settings/meowWrapDraft.ts'

const base = { enabled: false, deep_think: false, custom_persona: '' }

test('no changes returns empty patch', () => {
  expect(meowWrapPatch(base, { ...base })).toEqual({})
})

test('preserves only local edits not already applied on server', () => {
  const draft = { enabled: true, deep_think: true, custom_persona: '|小猫之神|自定义喵~' }
  expect(meowWrapPatch(base, draft)).toEqual({
    enabled: true,
    deep_think: true,
    custom_persona: '|小猫之神|自定义喵~',
  })
  const latest = { enabled: true, deep_think: true, custom_persona: 'server-edit' }
  expect(meowWrapPatch(base, draft, latest)).toEqual({
    custom_persona: '|小猫之神|自定义喵~',
  })
})

test('deep think toggle patches independently', () => {
  expect(meowWrapPatch(base, { ...base, deep_think: true })).toEqual({ deep_think: true })
})
