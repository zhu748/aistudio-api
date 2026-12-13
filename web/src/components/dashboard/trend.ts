import type { RequestMetricsResponse } from '@/types/stats.ts'

type Bucket = RequestMetricsResponse['series'][number]
export type TrendMetric = 'requests' | 'total_tokens'

// Four equal intervals, rounded up to a readable integer step (also for a single call).
export function trendTicks(peak: number) {
  const target = Math.max(1, peak / 4)
  const magnitude = 10 ** Math.floor(Math.log10(target))
  const step = Math.ceil(target / magnitude) * magnitude
  return [step * 4, step * 3, step * 2, step, 0]
}

// Keep every bucket even for long custom ranges, but only emit two SVG paths.
// The normalized plot runs from y=0 (upper limit) to y=100 (zero).
export function trendBars(series: Bucket[], metric: TrendMetric) {
  const ticks = trendTicks(series.reduce((maximum, point) => Math.max(maximum, point[metric]), 0))
  const base: string[] = []
  const failed: string[] = []
  function rect(index: number, lower: number, upper: number) {
    const top = 100 - upper / ticks[0] * 100
    const bottom = 100 - lower / ticks[0] * 100
    return `M${index + 0.17} ${top}h.66V${bottom}h-.66Z`
  }
  series.forEach((point, index) => {
    const value = metric === 'requests' ? point.success : point.total_tokens
    if (value > 0) base.push(rect(index, 0, value))
    if (metric === 'requests' && point.requests > point.success) {
      failed.push(rect(index, point.success, point.requests))
    }
  })
  return { ticks, base: base.join(''), failed: failed.join('') }
}

export function tickIndices(length: number, limit: number) {
  if (length <= 1) return length === 1 ? [0] : []
  const count = Math.min(length, limit)
  return Array.from({ length: count }, (_, index) => Math.round(index * (length - 1) / (count - 1)))
}

export function bucketAt(ratio: number, length: number) {
  return Math.min(length - 1, Math.max(0, Math.floor(ratio * length)))
}
