<script setup lang="ts">
import { CircleCheck, Layers3, UsersRound } from 'lucide-vue-next'

defineProps<{
  available: boolean
  total: number
  ready: number | null
  enabled: number
}>()
</script>

<template>
  <dl class="grid grid-cols-3 gap-px overflow-hidden rounded-xl border border-slate-200 bg-slate-200">
    <div
      v-for="metric in [
        { label: '账号总数', value: total, icon: UsersRound, color: 'text-brand-700', surface: 'bg-brand-50' },
        { label: '已启用', value: enabled, icon: Layers3, color: 'text-sky-700', surface: 'bg-sky-50' },
        { label: '调度就绪', value: ready, icon: CircleCheck, color: 'text-emerald-700', surface: 'bg-emerald-50' },
      ]"
      :key="metric.label"
      class="flex min-w-0 flex-col items-start gap-2.5 bg-white px-3 py-3.5 sm:flex-row sm:items-center sm:gap-3.5 sm:px-5 sm:py-4"
    >
      <component
        :is="metric.icon"
        :class="[metric.color, metric.surface]"
        class="size-8 shrink-0 rounded-lg p-1.5 sm:size-10 sm:p-2.5"
        aria-hidden="true"
      />
      <div class="min-w-0">
        <dt class="text-xs font-medium text-slate-600">
          {{ metric.label }}
        </dt>
        <dd class="mt-0.5 text-xl font-semibold leading-tight tracking-tight text-slate-900 tabular-nums sm:text-2xl">
          {{ available && metric.value !== null ? metric.value.toLocaleString() : '—' }}
        </dd>
      </div>
    </div>
  </dl>
</template>
