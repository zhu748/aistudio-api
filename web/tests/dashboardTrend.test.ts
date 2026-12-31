import { expect, test } from 'bun:test'
import { inTimeZone } from './inTimeZone.ts'
import { h, nextTick, shallowRef } from 'vue'
import { Node, renderer } from './dashboardRenderer.ts'
import { bucketAt, tickIndices, trendBars, trendTicks } from '../src/components/dashboard/trend.ts'

const bucket = (success: number, errors: number, total_tokens: number) => ({
  requests: success + errors, success, errors, total_tokens,
  timestamp: 0, rate_limited: 0, prompt_tokens: 0, completion_tokens: 0,
})

test('trend scale keeps idle and sparse ranges readable and contains the peak', () => {
  for (const peak of [0, 1]) expect(trendTicks(peak)).toEqual([4, 3, 2, 1, 0])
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

const { default: Trend } = await import('../src/components/dashboard/RequestTrend.vue')
const first = Date.parse('2026-11-01T01:00:00-04:00') / 1000
const second = first + 3600

function renderTrend() {
  const data = (times: number[], interval = 3600) => ({
    interval_seconds: interval, totals: { requests: times.length },
    series: times.map((timestamp, i) => ({ ...bucket(1, 0, i + 10), timestamp })),
  })
  const stats = shallowRef(data([first, second]))
  const root = new Node('root')
  const app = renderer.createApp({ render: () => h(Trend, { stats: stats.value }) })
  app.mount(root)
  const slider = () => root.find('div', 'slider')[0]
  return {
    slider,
    labels: () => root.find('span').map(node => node.label).filter(text => /^\d\d:\d\d$/.test(text)),
    async key(key: string, modifiers: Partial<KeyboardEvent> = {}) {
      const move = slider().props.onKeydown as (event: Partial<KeyboardEvent>) => void
      const event = Object.assign(new Event('keydown', { cancelable: true }), { key, ...modifiers })
      move(event)
      await nextTick()
      return event.defaultPrevented
    },
    async refresh(times: number[], interval?: number) {
      stats.value = data(times, interval)
      await nextTick()
    },
    [Symbol.dispose]: () => app.unmount(),
  }
}

test('the tooltip and slider distinguish both 01:00 buckets during the New York fall back', () =>
  inTimeZone('America/New_York', async () => {
    using chart = renderTrend()
    for (const [key, offset] of [['Home', '4'], ['ArrowRight', '5']]) {
      await chart.key(key)
      const slider = chart.slider()
      const date = String(slider.props['aria-valuetext']).split('，')[0]
      expect(date).toContain('01:00')
      expect(date).toMatch(new RegExp(`(?:GMT|UTC)[-−]0?${offset}\\b`))
      expect(slider.label).toContain(date)
    }
    await chart.refresh([Date.parse('2026-11-01T00:00:00Z') / 1000], 86400)
    await chart.key('Home')
    expect(chart.slider().label).toContain('2026-11-01 UTC')
    expect(chart.slider().props['aria-valuetext']).toContain('2026-11-01 UTC')
  }))

test('native shortcuts leave an unused chart alone; rolling refresh tracks only the selected bucket', async () => {
  using chart = renderTrend()
  await chart.refresh([first - 3600, first, second])
  for (const modifier of [{ altKey: true }, { metaKey: true }, { ctrlKey: true }])
    expect(await chart.key('ArrowRight', modifier)).toBe(false)
  expect(chart.slider().props['aria-valuenow']).toBe(1)
  expect(await chart.key('End')).toBe(true)
  await chart.refresh([first, second, second + 3600])
  expect(chart.slider().props['aria-valuenow']).toBe(2)
  expect(chart.slider().label).toContain('总调用')
  expect(chart.slider().props['aria-valuetext']).toContain('Token 11')
  await chart.refresh([second, second + 3600])
  expect(chart.slider().props['aria-valuenow']).toBe(1)
  expect(chart.slider().props['aria-valuetext']).toContain('Token 10')
  expect(chart.slider().label).toContain('总调用')
  await chart.refresh([second + 3600])
  expect(chart.slider().label).not.toContain('总调用')
  await chart.refresh([])
  expect(chart.slider()).toBeUndefined()
  await chart.refresh([first, second])
  expect(chart.slider().props['aria-valuenow']).toBe(1)
  expect(chart.slider().label).not.toContain('总调用')
})

test('a new response reprojects the same hourly buckets in the current zone without losing selection', () =>
  inTimeZone('America/New_York', async () => {
    using chart = renderTrend()
    await chart.key('End')
    expect(chart.labels()).toEqual(['01:00', '01:00'])
    process.env.TZ = 'UTC'
    await chart.refresh([first, second])
    expect(chart.labels()).toEqual(['05:00', '06:00'])
    expect(chart.slider().props['aria-valuenow']).toBe(2)
    expect(chart.slider().props['aria-valuetext']).toContain('06:00')
    expect(chart.slider().label).toContain('06:00')
  }))

test('a touch tap keeps the tooltip, but scrolling the chart dismisses it', async () => {
  using chart = renderTrend()
  const slider = chart.slider()
  const touch = { pointerType: 'touch', clientX: 75, currentTarget: { getBoundingClientRect: () => ({ left: 0, width: 100 }) } }
  const dispatch = (name: string) => (slider.props[name] as ((event: typeof touch) => void) | undefined)?.(touch)
  for (const cancelled of [false, true]) {
    dispatch('onPointerdown')
    if (cancelled) dispatch('onPointercancel')
    dispatch('onPointerleave')
    await nextTick()
    expect(slider.props['aria-valuenow']).toBe(2)
    expect(slider.label.includes('总调用')).toBe(!cancelled)
  }
})
