import { expect, test } from 'bun:test'
import { meowWrapPatch } from '../src/components/settings/meowWrapDraft.ts'

const base = { enabled: false, custom_persona: '' }

test('no changes returns empty patch', () => {
  expect(meowWrapPatch(base, { ...base })).toEqual({})
})

test('preserves only local edits not already applied on server', () => {
  const draft = { enabled: true, custom_persona: '|小猫之神|自定义喵~' }
  expect(meowWrapPatch(base, draft)).toEqual({
    enabled: true,
    custom_persona: '|小猫之神|自定义喵~',
  })
  const latest = { enabled: true, custom_persona: 'server-edit' }
  expect(meowWrapPatch(base, draft, latest)).toEqual({
    custom_persona: '|小猫之神|自定义喵~',
  })
})
