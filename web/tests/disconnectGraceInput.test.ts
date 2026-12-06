import { describe, expect, test } from 'bun:test'
import { disconnectGraceInput } from '../src/components/settings/disconnectGraceInput'

describe('disconnect grace form', () => {
  test('retains explicit 0 and both ends of the window', () => {
    for (let i = 0; i <= 120; i++) expect(disconnectGraceInput(String(i))).toBe(i)
    expect(disconnectGraceInput('0030')).toBe(30)
  })
  test('does not coerce or round invalid input into a valid duration', () => {
    for (const raw of ['', ' ', '\n', '30 ', ' 3', '3\n', '.5', '30.0', '2.0000000000000001', '1e-999', '1e2', '+5', '-0', '-1', '121', '９', 'NaN', 'Infinity', '9'.repeat(1000)]) {
      expect(disconnectGraceInput(raw)).toBeNull()
    }
  })
})
