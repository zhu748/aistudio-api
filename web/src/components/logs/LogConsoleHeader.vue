<script setup lang="ts">
import { Terminal } from 'lucide-vue-next'

defineProps<{ id: string; title: string }>()
</script>

<template>
  <header class="flex flex-wrap items-center justify-between gap-2 rounded-t-2xl border-b border-slate-700/70 bg-white/[0.03] px-3 py-3 sm:px-4">
    <h2
      :id="id"
      class="flex items-center gap-2 text-sm font-semibold"
    >
      <Terminal
        aria-hidden="true"
        class="size-4 text-brand-300"
      />
      {{ title }}
    </h2>
    <div class="flex flex-wrap items-center gap-2 text-xs">
      <slot />
    </div>
  </header>
</template>
