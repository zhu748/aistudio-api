<script setup lang="ts">
import type { Component } from 'vue'

defineProps<{
  label: string
  icon: Component
  tone: 'violet' | 'green' | 'blue' | 'orange'
  value: string
}>()

const iconTone = {
  violet: 'bg-brand-50 text-brand-700',
  green: 'bg-emerald-50 text-emerald-700',
  blue: 'bg-sky-50 text-sky-700',
  orange: 'bg-orange-50 text-orange-700',
}
</script>

<template>
  <div class="surface-card flex flex-col gap-2.5 p-3.5 sm:p-5">
    <dt class="flex items-center gap-2 text-xs font-medium text-slate-600 sm:text-[13px]">
      <component
        :is="icon"
        aria-hidden="true"
        class="size-7 shrink-0 rounded-lg p-1.5 sm:size-8 sm:p-2"
        :class="iconTone[tone]"
      />
      {{ label }}
    </dt>
    <dd class="flex flex-1 flex-col gap-2 tabular-nums">
      <span
        class="leading-tight font-semibold tracking-tight text-slate-950 wrap-anywhere"
        :class="value.length > 10 ? 'text-lg sm:text-2xl' : 'text-xl sm:text-[28px]'"
      >{{ value }}</span>
      <span class="mt-auto flex flex-wrap items-baseline gap-x-2 gap-y-1 text-xs leading-relaxed text-slate-500">
        <slot />
      </span>
    </dd>
  </div>
</template>
