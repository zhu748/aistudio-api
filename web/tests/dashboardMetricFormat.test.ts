import { expect, test } from 'bun:test'
import { formatMsAsSeconds, formatPercent } from '../src/components/dashboard/metricFormat.ts'

test('dashboard latency uses seconds with two decimals, including below one second', () => {
  expect([undefined, null, 0, 7, 1234.56, 1999.9].map(formatMsAsSeconds))
    .toEqual(['—', '—', '0.00s', '0.01s', '1.23s', '2.00s'])
})

test('dashboard percentages keep their scale and distinguish zero from missing', () => {
  expect([undefined, null, 0, 0.06, 12.345, 99.968, 112.5].map(formatPercent))
    .toEqual(['—', '—', '0.0%', '0.1%', '12.3%', '100.0%', '112.5%'])
})
