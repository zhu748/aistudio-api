<script setup lang="ts">
import type { Component } from 'vue'

defineProps<{
  title: string
  description?: string
  icon: Component
  level?: 'h2' | 'h3'
}>()
</script>

<template>
  <header class="flex flex-wrap items-start justify-between gap-x-5 gap-y-3 border-b border-slate-100 pb-4">
    <div class="flex min-w-0 items-start gap-3">
      <span class="grid size-9 shrink-0 place-items-center rounded-xl bg-brand-50 text-brand-600">
        <component
          :is="icon"
          class="size-4.5"
          aria-hidden="true"
        />
      </span>
      <div class="min-w-0">
        <div class="flex flex-wrap items-center gap-2">
          <component
            :is="level ?? 'h3'"
            class="text-base font-semibold tracking-tight text-slate-900"
          >
            {{ title }}
          </component>
          <slot name="badge" />
        </div>
        <p
          v-if="description || $slots.description"
          class="mt-0.5 text-sm leading-relaxed text-slate-600"
        >
          <slot name="description">
            {{ description }}
          </slot>
        </p>
      </div>
    </div>
    <div
      v-if="$slots.actions"
      class="flex min-w-0 flex-wrap items-center gap-2"
    >
      <slot name="actions" />
    </div>
  </header>
</template>
