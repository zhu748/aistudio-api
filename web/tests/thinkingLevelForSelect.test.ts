import { expect, test } from 'bun:test'
import { thinkingLevelForSelect } from '../src/components/config/schema.ts'

test('numeric YAML levels use backend codes, not the dropdown order', () => {
  expect([1, 2, 3, 4, 5, 6].map(thinkingLevelForSelect)).toEqual([
    'LOW', 'MEDIUM', 'HIGH', 'MINIMAL', 'VERY_HIGH', 'EXTRA_HIGH',
  ])
  expect([0, 7, 2.5].map(thinkingLevelForSelect)).toEqual([null, null, null])
})

test('non-numeric YAML values keep their existing display semantics', () => {
  expect([undefined, null, ''].map(thinkingLevelForSelect)).toEqual([null, null, null])
  expect(['LOW', '2', 'custom', false, [1, 2], {}].map(thinkingLevelForSelect)).toEqual([
    'LOW', '2', 'custom', 'false', '1,2', '[object Object]',
  ])
})
