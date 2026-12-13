import { expect, test } from 'bun:test'
import { bucketAt, tickIndices, trendBars, trendTicks } from '../src/components/dashboard/trend.ts'

const bucket = (success: number, errors: number, total_tokens: number) => ({
  requests: success + errors, success, errors, total_tokens,
  timestamp: 0, rate_limited: 0, prompt_tokens: 0, completion_tokens: 0,
})

test('trend scale keeps idle and sparse ranges readable and contains the peak', () => {
  expect(trendTicks(0)).toEqual([4, 3, 2, 1, 0])
  expect(trendTicks(1)).toEqual([4, 3, 2, 1, 0])
  expect(trendTicks(9035)).toEqual([12000, 9000, 6000, 3000, 0])
})

test('failed requests stack above successful ones without affecting token scale', () => {
  const series = [bucket(2, 2, 160), bucket(0, 0, 0), bucket(0, 1, 0)]
  const requests = trendBars(series, 'requests')
  expect(requests.base).toContain('M0.17 50h.66V100')
  expect(requests.failed).toContain('M0.17 0h.66V50')
  expect(requests.failed).toContain('M2.17 75h.66V100')
  expect(requests.failed).not.toContain('M1.17')
  const tokens = trendBars(series, 'total_tokens')
  expect(tokens.failed).toBe('')
  expect(tokens.ticks[0]).toBe(160)
  expect(tokens.base).toContain('M0.17 0h.66V100')
})

test('ticks include both ends and the pointer resolves to the original, unmerged bucket', () => {
  expect(tickIndices(0, 5)).toEqual([])
  expect(tickIndices(1, 5)).toEqual([0])
  expect(tickIndices(4, 5)).toEqual([0, 1, 2, 3])
  expect(tickIndices(5001, 5)).toEqual([0, 1250, 2500, 3750, 5000])
  expect([-0.01, 0, .5, .999, 1, 1.5].map(ratio => bucketAt(ratio, 25))).toEqual([0, 0, 12, 24, 24, 24])
})
