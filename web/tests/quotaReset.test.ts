import { expect, test } from 'bun:test'
import { quotaResetCountdown } from '../src/components/accounts/quotaReset.ts'

const countdown = (stamp: string) => quotaResetCountdown(Date.parse(stamp))

test('ordinary Pacific days count full minutes, including exact minute boundaries', () => {
  expect(countdown('2026-08-01T12:30:00-07:00')).toBe('11h 30m')
  expect(countdown('2026-08-01T12:30:00.001-07:00')).toBe('11h 29m')
  expect(countdown('2026-12-31T23:59:00-08:00')).toBe('0h 1m')
  expect(countdown('2026-12-31T23:59:59.999-08:00')).toBe('0h 0m')
  expect(countdown('2027-01-01T00:00:00-08:00')).toBe('24h 0m')
})

test('spring forward shortens the new Pacific day, not the preceding one', () => {
  expect(countdown('2026-03-07T23:00:00-08:00')).toBe('1h 0m')
  expect(countdown('2026-03-08T00:00:00-08:00')).toBe('23h 0m')
  expect(countdown('2026-03-08T00:30:15-08:00')).toBe('22h 29m')
  expect(countdown('2026-03-08T01:59:59.999-08:00')).toBe('21h 0m')
  expect(countdown('2026-03-08T03:00:00-07:00')).toBe('21h 0m')
  expect(countdown('2026-03-09T00:00:00-07:00')).toBe('24h 0m')
})

test('both occurrences of 01:30 count down to the same midnight after fall back', () => {
  expect(countdown('2026-10-31T23:00:00-07:00')).toBe('1h 0m')
  expect(countdown('2026-11-01T00:00:00-07:00')).toBe('25h 0m')
  expect(countdown('2026-11-01T01:30:15-07:00')).toBe('23h 29m')
  expect(countdown('2026-11-01T01:30:15-08:00')).toBe('22h 29m')
  expect(countdown('2026-11-02T00:00:00-08:00')).toBe('24h 0m')
})

test('invalid clocks do not yield a guessed reset time or poison subsequent readings', () => {
  expect(quotaResetCountdown(NaN)).toBe('—')
  expect(quotaResetCountdown(Infinity)).toBe('—')
  expect(countdown('2028-03-01T07:00:00Z')).toBe('1h 0m')
})
