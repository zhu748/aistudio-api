import { describe, expect, test } from 'bun:test'
import { inTimeZone } from './inTimeZone.ts'
import { historyTimeBound, localHistoryMinute } from '../src/utils/requestTimeBounds.ts'

describe('request history time bounds', () => {
  test('unchanged inputs retain the *current* route string, not a rounded or cached epoch', () => {
    const first = '1793514277.500000'
    const second = '1793514277.500001'
    const draft = localHistoryMinute(first)
    expect(localHistoryMinute(second)).toBe(draft)
    expect(historyTimeBound(draft, first)).toBe(first)
    expect(historyTimeBound(draft, second)).toBe(second)
    const scientific = '1.793514277500001e9'
    expect(historyTimeBound(draft, scientific)).toBe(scientific)
    expect(historyTimeBound(localHistoryMinute('0'), '0')).toBe('0')
  })

  test('clearing omits a bound; editing uses the local time the user entered', () => {
    const raw = '1793514277.500001'
    expect(historyTimeBound('', raw)).toBe('')
    const edit = '2026-10-23T11:05'
    const expected = String(new Date(2026, 9, 23, 11, 5).getTime() / 1000)
    for (const current of [raw, undefined, null, [raw]]) {
      expect(historyTimeBound(edit, current)).toBe(expected)
    }
  })

  test('non-scalar and non-decimal route values are never replayed', () => {
    const draft = localHistoryMinute('0')
    for (const current of [null, ['0'], ' ', '0x0', 'not-a-date']) {
      expect(historyTimeBound(draft, current)).toBe(String(new Date(draft).getTime() / 1000))
    }
  })

  test('the two occurrences of a repeated local minute retain their own instants', () =>
    inTimeZone('America/New_York', () => {
      const first = String(Date.parse('2026-11-01T01:24:37.500-04:00') / 1000)
      const second = String(Date.parse('2026-11-01T01:24:37.500-05:00') / 1000)
      const minute = '2026-11-01T01:24'
      expect(localHistoryMinute(first)).toBe(minute)
      expect(localHistoryMinute(second)).toBe(minute)
      expect(historyTimeBound(minute, first)).toBe(first)
      expect(historyTimeBound(minute, second)).toBe(second)
      expect(historyTimeBound(minute)).toBe(String(Date.parse('2026-11-01T01:24:00-04:00') / 1000))
    }))

  test('a half-hour gap is invalid, not an omitted bound or a shifted query', () =>
    inTimeZone('Australia/Lord_Howe', () => {
      expect(historyTimeBound('2026-10-04T01:59')).toBe(String(Date.parse('2026-10-04T01:59:00+10:30') / 1000))
      expect(historyTimeBound('2026-10-04T02:00')).toBeNull()
      expect(historyTimeBound('2026-10-04T02:29', '1793514277.5')).toBeNull()
      expect(historyTimeBound('2026-10-04T02:30')).toBe(String(Date.parse('2026-10-04T02:30:00+11:00') / 1000))
    }))
})

test('unrepresentable positive decimal bounds are not erased by an unrelated edit', () => {
  const raw = '99999999999999.0'
  expect(localHistoryMinute(raw)).toBe('')
  expect(historyTimeBound('', raw)).toBe(raw)
  for (const invalid of ['', ' ', 'bad', '2026-03-08T11:22:13Z', '-1', null, ['0']]) {
    expect(historyTimeBound('', invalid)).toBe('')
  }
})
