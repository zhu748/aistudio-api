import { expect, test } from 'bun:test'
import { transportPatch } from '../src/components/settings/transportDraft.ts'

const original = { enabled: false, variants_enabled: true, models: ['olive', 'juniper', 'models/Older', 'Olive'] }

test('no changes, ordering, and toggling a choice back are not edits', () => {
  expect(transportPatch(original, original)).toEqual({})
  expect(transportPatch(original, { ...original, models: [...original.models].reverse() })).toEqual({})
  expect(transportPatch(original, { ...original, models: [...original.models, 'olive'] })).toEqual({})
})

test('a scalar edit cannot promote an effective env flag or a stale list', () => {
  const latest = { ...original, enabled: true, models: ['fir'] }
  expect(transportPatch(original, { ...original, variants_enabled: false }, latest)).toEqual({ variants_enabled: false })
  expect(transportPatch(original, { ...original, enabled: true }, latest)).toEqual({})
})

test('on reload only local checkbox intents survive; keep server order, duplicates and case', () => {
  const draft = { ...original, models: ['juniper', 'models/Older', 'Olive', 'lime'] }
  const latest = { ...original, models: ['Olive', 'extra', 'olive', 'olive', 'extra', 'models/Older'] }
  expect(transportPatch(original, draft, latest)).toEqual({ models: ['Olive', 'extra', 'extra', 'models/Older', 'lime'] })
  // Another editor has already added lime and removed olive.
  expect(transportPatch(original, draft, { ...latest, models: ['lime', 'extra'] })).toEqual({})
})

test('after reconciling, a second conflict will not resurrect server-owned changes', () => {
  const draft = { ...original, enabled: true, models: ['olive', 'models/Older', 'Olive', 'lime'] }
  const first = { ...original, models: ['olive', 'juniper', 'peach'] }
  const rebased = { ...first, ...transportPatch(original, draft, first) }
  expect(rebased.models).toEqual(['olive', 'peach', 'lime'])
  const second = { ...first, enabled: true, models: ['juniper', 'lemon'] }
  expect(transportPatch(first, rebased, second)).toEqual({ models: ['lemon', 'lime'] })
})
