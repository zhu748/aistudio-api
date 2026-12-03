import { expect, test } from 'bun:test'
import { accountHealth, countAccountHealth } from '../src/utils/accountHealth.ts'

test('overlapping account states count once across rows and pool totals', () => {
  const rows = Array.from({ length: 32 }, (_, mask) => ({
    verification_required: Boolean(mask & 16),
    enabled: !(mask & 8),
    session_expired: Boolean(mask & 4),
    availability: mask & 2 ? 'partial' as const : 'ready' as const,
    is_available: !(mask & 1),
  }))

  const expected = [
    'ready', ...Array(3).fill('limited'), ...Array(4).fill('expired'),
    ...Array(8).fill('disabled'), ...Array(16).fill('verification'),
  ]
  expect(rows.map(accountHealth)).toEqual(expected)
  expect(countAccountHealth(rows)).toEqual({ all: 32, ready: 1, limited: 3, verification: 16, expired: 4, disabled: 8 })
})

test('missing rotation fields and standalone availability labels retain their original meaning', () => {
  expect(accountHealth({ enabled: true })).toBe('ready')
  expect(accountHealth({ enabled: true, availability: 'disabled' })).toBe('ready')
  expect(accountHealth({ enabled: true, availability: 'expired' })).toBe('ready')
  expect(countAccountHealth([])).toEqual({ all: 0, ready: 0, limited: 0, verification: 0, expired: 0, disabled: 0 })
})
