import { expect, test } from 'bun:test'
import { formatAccountTime } from '../src/utils/format.ts'
import { inTimeZone } from './inTimeZone.ts'

test('account timestamps use UTC on the wire and the current local zone at display time', async () => {
  const stamp = '2026-12-31 18:15:09'
  await inTimeZone('UTC', () => {
    expect(formatAccountTime(stamp)).toBe('12/31 18:15')
  })
  await inTimeZone('Asia/Shanghai', () => {
    expect(formatAccountTime(stamp)).toBe('01/01 02:15')
  })
  await inTimeZone('Asia/Kathmandu', () => {
    expect(formatAccountTime(stamp, { withSeconds: true })).toBe('01/01 00:00:09')
  })
})

test('spring transition follows the offset of the recorded instant, not the viewer’s current offset', () =>
  inTimeZone('America/Los_Angeles', () => {
    expect(formatAccountTime('2026-03-08 09:59:59')).toBe('03/08 01:59')
    expect(formatAccountTime('2026-03-08 10:00:00')).toBe('03/08 03:00')
    expect(formatAccountTime('2026-03-08 02:30:00')).toBe('03/07 18:30')
  }))

test('autumn transition returns to the first minute of the repeated hour', () =>
  inTimeZone('America/Los_Angeles', () => {
    expect(formatAccountTime('2026-11-01 08:59:59')).toBe('11/01 01:59')
    expect(formatAccountTime('2026-11-01 09:00:00')).toBe('11/01 01:00')
  }))

test('legacy offsets and Date objects keep their instant; local ISO inputs are still local', () =>
  inTimeZone('America/New_York', () => {
    expect(formatAccountTime('2028-02-29T00:15:09+05:45')).toBe('02/28 13:30')
    expect(formatAccountTime('2028-02-28T18:30:09Z')).toBe('02/28 13:30')
    expect(formatAccountTime(new Date('2028-02-28T10:30:09-08:00'))).toBe('02/28 13:30')
    expect(formatAccountTime('2028-02-29T00:15:09')).toBe('02/29 00:15')
    expect(formatAccountTime('2028-02-29')).toBe('02/28 19:00')
  }))

test('missing timestamps stay empty and malformed wire dates do not become a different day', () => {
  for (const value of [null, undefined, '', new Date(NaN)]) expect(formatAccountTime(value)).toBe('-')
  for (const raw of ['unknown', '2026-13-02 00:00:00', '2026-02-29 12:34:56', '2026-06-25 24:00:00']) {
    expect(formatAccountTime(raw)).toBe(raw)
  }
})
