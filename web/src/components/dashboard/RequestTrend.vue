<script setup lang="ts">
import { computed, ref, useId, watch } from 'vue'
import { ChartNoAxesColumn } from 'lucide-vue-next'
import type { RequestMetricsResponse } from '@/types/stats.ts'
import { dashboardTimeFormat } from './metricFormat.ts'
import { bucketAt, tickIndices, trendBars, type TrendMetric } from './trend.ts'

const props = defineProps<{ stats: RequestMetricsResponse }>()
const metric = ref<TrendMetric>('requests')
const tokenMode = computed(() => metric.value === 'total_tokens')
const bars = computed(() => trendBars(props.stats.series, metric.value))
const count = computed(() => props.stats.series.length)
const gradientId = useId()
const tickFormat = new Intl.NumberFormat('en-US', { notation: 'compact', maximumFractionDigits: 1 })
const tickLabels = computed(() => bars.value.ticks.map(tickFormat.format))
// Intl captures the default zone when constructed. Refresh with each response, not each hover.
const hourly = computed(() => props.stats.interval_seconds === 86400 ? null : {
  detail: dashboardTimeFormat(),
  axis: new Intl.DateTimeFormat('zh-CN', { hour: '2-digit', minute: '2-digit', hourCycle: 'h23' }),
})
// Daily buckets start at midnight UTC; do not shift them to the preceding local date.
const day = new Intl.DateTimeFormat('zh-CN', { month: '2-digit', day: '2-digit', timeZone: 'UTC' })
const labels = computed(() => tickIndices(count.value, 5).map(index => {
  const timestamp = props.stats.series[index].timestamp * 1000
  return { index, text: (hourly.value?.axis ?? day).format(timestamp) }
}))

const cursor = ref(0)
const visible = ref(false)
const current = computed(() => props.stats.series[cursor.value])
const dateLabel = computed(() => {
  if (!current.value) return ''
  const time = current.value.timestamp * 1000
  return hourly.value ? hourly.value.detail.format(time) : new Date(time).toISOString().split('T', 1)[0] + ' UTC'
})
const cursorText = computed(() => {
  const item = current.value
  if (!item) return ''
  return `${dateLabel.value}，成功 ${item.success}，未成功 ${item.requests - item.success}，Token ${item.total_tokens}`
})
const center = computed(() => (cursor.value + 0.5) / count.value * 100 + '%')
// Polling replaces the entire response. A rolling window can move the same bucket.
watch(() => props.stats, (next, previous) => {
  if (next.totals.requests && next.interval_seconds === previous.interval_seconds) {
    const timestamp = previous.series[cursor.value]?.timestamp
    if (timestamp === next.series[cursor.value]?.timestamp) return
    const index = visible.value ? next.series.findIndex(item => item.timestamp === timestamp) : -1
    if (index !== -1) {
      cursor.value = index
      return
    }
  }
  visible.value = false
  cursor.value = 0
})

function inspect(event: PointerEvent) {
  const rect = (event.currentTarget as HTMLElement).getBoundingClientRect()
  cursor.value = bucketAt((event.clientX - rect.left) / rect.width, count.value)
  visible.value = true
}
function leave(event: PointerEvent) {
  if (event.pointerType !== 'touch') visible.value = false
}
function move(event: KeyboardEvent) {
  if (event.altKey || event.ctrlKey || event.metaKey) return
  const { key } = event
  let next: number
  if (key === 'Home') next = 0
  else if (key === 'End') next = count.value - 1
  else if (key === 'ArrowLeft' || key === 'ArrowDown') next = cursor.value - 1
  else if (key === 'ArrowRight' || key === 'ArrowUp') next = cursor.value + 1
  else {
    if (key === 'Escape') visible.value = false
    return
  }
  event.preventDefault()
  cursor.value = Math.max(0, Math.min(next, count.value - 1))
  visible.value = true
}
</script>

<template>
  <section class="surface-card flex flex-col p-4 sm:p-5">
    <div class="flex flex-wrap items-center justify-between gap-2">
      <h2 class="font-semibold">
        {{ tokenMode ? 'Token 趋势' : '请求趋势' }}
      </h2>
      <div
        role="group"
        aria-label="趋势指标"
        class="inline-flex rounded-lg bg-slate-100 p-1 text-xs font-medium"
      >
        <button
          v-for="option in (['requests', 'total_tokens'] as const)"
          :key="option"
          type="button"
          class="rounded-md px-3 py-1.5"
          :class="metric === option ? 'bg-white text-brand-700 shadow-xs' : 'text-slate-600 hover:text-slate-900'"
          :aria-pressed="metric === option"
          @click="metric = option"
        >
          {{ option === 'requests' ? '调用' : 'Token' }}
        </button>
      </div>
    </div>
    <div class="mt-3 flex flex-wrap items-center gap-4 text-xs text-slate-600">
      <span class="flex items-center gap-1.5">
        <span class="size-2.5 rounded-[3px] bg-brand-500" />
        {{ tokenMode ? 'Token 总量' : '成功' }}
      </span>
      <span
        v-if="!tokenMode"
        class="flex items-center gap-1.5"
      >
        <span class="size-2.5 rounded-[3px] bg-rose-400" /> 未成功
      </span>
      <span class="ml-auto text-slate-500">{{ hourly ? '按小时 · 本地时间' : '按日 · UTC' }}</span>
    </div>
    <div
      v-if="count && stats.totals.requests"
      class="mt-6 grid flex-1 grid-cols-[auto_1fr] grid-rows-[1fr_auto] gap-x-3 gap-y-2 text-[11px] text-slate-500 tabular-nums"
    >
      <div
        aria-hidden="true"
        class="flex flex-col justify-between text-right -my-2"
      >
        <span
          v-for="tick in tickLabels"
          :key="tick"
        >{{ tick }}</span>
      </div>
      <div
        role="slider"
        tabindex="0"
        :aria-label="(tokenMode ? 'Token 趋势' : '请求趋势') + '，按左右方向键查看各时段'"
        :aria-valuetext="cursorText"
        :aria-valuemin="1"
        :aria-valuemax="count"
        :aria-valuenow="cursor + 1"
        class="relative min-h-44 touch-pan-y rounded-sm"
        @pointermove="inspect"
        @pointerdown="inspect"
        @pointerleave="leave"
        @pointercancel="visible = false"
        @focus="visible = true"
        @blur="visible = false"
        @keydown="move"
      >
        <div class="pointer-events-none absolute inset-0 flex flex-col justify-between">
          <div
            v-for="tick in bars.ticks"
            :key="tick"
            class="border-t border-dashed border-slate-200 last:border-solid"
          />
        </div>
        <svg
          aria-hidden="true"
          :viewBox="`0 0 ${count} 100`"
          preserveAspectRatio="none"
          class="pointer-events-none absolute inset-0 h-full w-full"
        >
          <defs>
            <linearGradient
              :id="gradientId"
              x1="0"
              y1="0"
              x2="0"
              y2="1"
            >
              <stop stop-color="var(--color-brand-500)" />
              <stop
                offset="1"
                stop-color="var(--color-brand-600)"
              />
            </linearGradient>
          </defs>
          <path
            :d="bars.base"
            :fill="`url(#${gradientId})`"
          />
          <path
            :d="bars.failed"
            fill="var(--color-rose-400)"
          />
        </svg>
        <template v-if="visible && current">
          <div
            class="pointer-events-none absolute inset-y-0 border-l border-dashed border-brand-800"
            :style="{ left: center }"
          />
          <div
            aria-hidden="true"
            class="pointer-events-none absolute top-1 flex w-44 max-w-full -translate-x-1/2 flex-col gap-1 rounded-lg bg-slate-950/95 p-3 text-xs text-white shadow-lg"
            :style="{ left: `clamp(5.5rem, ${center}, 100% - 5.5rem)` }"
          >
            <span class="mb-1 text-slate-300">{{ dateLabel }}</span>
            <span class="flex justify-between">总调用 <b>{{ current.requests.toLocaleString() }}</b></span>
            <span class="flex justify-between">成功 <b>{{ current.success.toLocaleString() }}</b></span>
            <span class="flex justify-between">未成功 <b>{{ (current.requests - current.success).toLocaleString() }}</b></span>
            <span class="flex justify-between">Token <b>{{ current.total_tokens.toLocaleString() }}</b></span>
          </div>
        </template>
      </div>
      <div
        aria-hidden="true"
        class="relative col-start-2 h-4"
      >
        <span
          v-for="(label, index) in labels"
          :key="index"
          class="absolute -translate-x-1/2"
          :style="{ left: `clamp(1rem, ${(label.index + .5) / count * 100}%, 100% - 1rem)` }"
          :class="{ 'hidden sm:block': labels.length === 5 && index % 2 === 1 }"
        >{{ label.text }}</span>
      </div>
    </div>
    <div
      v-else
      class="my-auto flex min-h-48 flex-col items-center justify-center gap-2 text-sm text-slate-500"
    >
      <ChartNoAxesColumn class="size-10 rounded-xl bg-brand-50 p-2 text-brand-600" />
      当前时间范围暂无{{ stats.totals.requests ? '分时数据' : '已完成调用' }}
    </div>
  </section>
</template>
