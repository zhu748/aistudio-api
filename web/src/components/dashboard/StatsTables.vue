<script setup lang="ts">
import { useStatsReturn } from '@/composables/statsReturn.ts'
import { useSystemStore } from '@/stores/system.ts'
import type { RequestMetricsResponse } from '@/types/stats.ts'
import ModelStatsTable from './ModelStatsTable.vue'
import UsageBreakdown from './UsageBreakdown.vue'

defineProps<{ stats: RequestMetricsResponse }>()
const { tables, activate, clear } = useStatsReturn(useSystemStore())
</script>

<template>
  <div
    ref="tables"
    class="space-y-4 sm:space-y-5"
    @click.capture="activate"
    @blur.capture="clear"
  >
    <ModelStatsTable
      :stats="stats.models"
      :since="stats.since"
      :until="stats.until"
    />
    <div class="grid gap-5 xl:grid-cols-2">
      <UsageBreakdown
        :stats="stats"
        by="accounts"
      />
      <UsageBreakdown
        :stats="stats"
        by="keys"
      />
    </div>
  </div>
</template>
