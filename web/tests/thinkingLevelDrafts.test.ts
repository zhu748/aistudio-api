import { expect, test } from 'bun:test'
import { useThinkingLevelDrafts } from '../src/components/settings/useThinkingLevelDrafts.ts'
import type { ThinkingLevelModel } from '../src/types/system.ts'

const model = (id: string, values: Partial<ThinkingLevelModel> = {}): ThinkingLevelModel => ({
  id, displayName: id, supportedLevels: [1, 2, 3], defaultLevel: 2,
  level: null, locked: null, effectiveLevel: 'MEDIUM', effectiveLocked: false,
  source: 'profile', isImageModel: false, isVideoModel: false, isAudioModel: false, ...values,
})

test('refresh rebases only the selected fields, including inherited level and lock', () => {
  const d = useThinkingLevelDrafts(), a = model('A'), b = model('B', { level: 'LOW' })
  d.level.set(a, 'HIGH')
  d.level.set(b, '')
  const next = [model('B', { level: 'MEDIUM' }), model('A', { effectiveLocked: true })]
  d.receive(next)
  expect(d.locked.value(next[1])).toBe(true)
  expect(d.submit(next)).toEqual({ models: [{ model: 'B', level: null }, { model: 'A', level: 'HIGH' }] })
  d.settle(false)
  const agreed = [model('A', { level: 'HIGH' }), model('B')]
  d.receive(agreed)
  d.receive([a, b]) // Once confirmed by a read, an old edit must not revive.
  expect(d.submit([a, b])).toEqual({ models: [] })
})

test('save acknowledges only submitted fields; later change back to inherit or false stays pending', () => {
  const d = useThinkingLevelDrafts(), a = model('A'), b = model('B')
  d.level.set(a, 'HIGH')
  d.locked.set(a, true)
  expect(d.submit([a, b]).models).toEqual([{ model: 'A', level: 'HIGH', locked: true }])
  d.level.set(a, '')
  d.locked.set(a, false)
  d.locked.set(b, true)
  d.settle(true)
  const savedA = model('A', { level: 'HIGH', locked: true, effectiveLocked: true })
  d.receive([savedA, b])
  expect(d.submit([b, savedA]).models).toEqual([{ model: 'B', locked: true }, { model: 'A', level: null, locked: false }])
})

test('a later choice equal to the sent value survives a conflicting receipt, without rewriting the other field', () => {
  const d = useThinkingLevelDrafts(), a = model('A')
  d.level.set(a, 'HIGH')
  d.locked.set(a, true)
  d.submit([a])
  d.level.set(a, 'LOW')
  d.level.set(a, 'HIGH')
  d.settle(true)
  const remote = model('A', { level: 'LOW', locked: false })
  d.receive([remote])
  expect(d.submit([remote]).models).toEqual([{ model: 'A', level: 'HIGH' }])
})

test('a failed save followed by a read retains newer edits but never resurrects an undo', () => {
  const d = useThinkingLevelDrafts(), a = model('A'), b = model('B')
  d.level.set(a, 'HIGH')
  d.locked.set(b, true)
  d.submit([a, b])
  d.level.set(a, 'LOW')
  d.resetRow(b)
  d.settle(false)
  d.receive([a, b])
  expect(d.submit([a, b]).models).toEqual([{ model: 'A', level: 'LOW' }])
  d.resetRow(a)
  d.settle(true)
  d.receive([a])
  expect(d.isDirty(a)).toBe(false)
})

test('no change, no capability and missing or similarly named models never introduce a write', () => {
  const d = useThinkingLevelDrafts(), a = model('A', { effectiveLocked: true }), other = model('a')
  d.locked.set(a, false)
  d.locked.set(a, true)
  expect(d.submit([a]).models).toEqual([])
  d.level.set(a, 'HIGH')
  for (const available of [[], [other], [model('A', { supportedLevels: [] })]]) {
    d.receive(available)
    expect(d.submit(available).models).toEqual([])
  }
  expect(d.submit([a, other]).models).toEqual([{ model: 'A', level: 'HIGH' }])
  d.settle(false)
  d.resetAll()
  d.receive([a, other])
  expect(d.submit([a, other]).models).toEqual([])
})

test('a removed option stays out of the same model’s valid lock-only write, and can be restored or discarded', () => {
  for (const action of ['restore', 'replace', 'discard']) {
    const d = useThinkingLevelDrafts(), a = model('A'), reduced = model('A', { supportedLevels: [1, 2] })
    d.level.set(a, 'HIGH')
    d.receive([reduced])
    expect(d.level.paused(reduced)).toBe('HIGH')
    expect(d.isDirty(reduced)).toBe(false)
    expect(d.submit([reduced]).models).toEqual([])
    d.locked.set(reduced, true)
    expect(d.submit([reduced]).models).toEqual([{ model: 'A', locked: true }])
    d.settle(true)
    if (action === 'replace') d.level.set(reduced, 'LOW')
    if (action === 'discard') d.resetRow(reduced)
    d.receive([a])
    expect(d.level.paused(a)).toBeUndefined()
    const expected = action === 'discard' ? [] : [{ model: 'A', level: action === 'restore' ? 'HIGH' : 'LOW' }]
    expect(d.submit([a]).models).toEqual(expected)
  }
})
