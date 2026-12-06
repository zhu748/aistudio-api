<script setup lang="ts">
import type { ProxyCheck } from '@/api/operations.ts'

defineProps<{ checks: ProxyCheck[]; roomy?: boolean }>()
</script>

<template>
  <div
    v-for="check in checks"
    :key="check.name"
    :class="[
      roomy ? 'rounded-lg border p-3 text-xs space-y-2' : 'rounded-lg border p-2.5 text-[11px] space-y-1',
      check.ok ? 'border-emerald-200 bg-emerald-50' : 'border-rose-200 bg-rose-50',
    ]"
  >
    <p class="font-semibold">
      {{ check.name }} · {{ check.ok ? '通过' : '失败' }}
    </p>
    <p>
      {{ check.elapsed_ms }}ms <span v-if="check.status_code">· HTTP {{ check.status_code }}</span>
    </p>
    <p
      v-if="check.ip"
      class="font-mono"
    >
      {{ check.ip }}
    </p>
    <p
      v-if="check.error"
      class="break-all text-rose-700"
    >
      {{ check.error }}
    </p>
  </div>
</template>
