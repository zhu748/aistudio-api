<script setup lang="ts">
import { computed } from 'vue'
import { useRouter, type LocationQueryRaw } from 'vue-router'
import type { ModelStatItem } from '@/types/stats.ts'
import { formatCount, formatMsAsSeconds, formatPercent } from './metricFormat.ts'
import { useUsageLinks } from './useUsageLinks.ts'

const props = defineProps<{ accounts: NonNullable<ModelStatItem['accounts']>; query: LocationQueryRaw }>()
const links = useUsageLinks(() => 'accounts', () => props.query)
const custom = useRouter().options.stringifyQuery

// The model row replaces its query only when filters change. Reuse just
// the URLs of surviving IDs across metric changes and reordering. A custom
// serializer may have other dependencies; always let the router resolve it.
type Urls = { query: LocationQueryRaw; byId: Map<string, string> }
const urls = computed((previous?: Urls): Urls => {
  const query = props.query
  const reuse = !custom && previous?.query === query ? previous.byId : undefined
  const byId = new Map<string, string>()
  for (const { account_id: id } of props.accounts) byId.set(id, reuse?.get(id) ?? links.href(id))
  return { query, byId }
})
</script>

<template>
  <table class="w-full text-xs whitespace-nowrap">
    <thead class="bg-slate-50 text-slate-500">
      <tr>
        <th
          v-for="(label, index) in ['最终服务账号', '调用', '成功率', '耗时 P95', 'Token']"
          :key="label"
          scope="col"
          class="p-3"
          :class="{ 'text-right': index > 0 }"
        >
          {{ label }}
        </th>
      </tr>
    </thead>
    <tbody class="divide-y divide-slate-100">
      <tr
        v-for="{ account_id: id, name, requests, success_rate, latency_p95_ms, total_tokens } in accounts"
        :key="id"
        v-memo="[urls.byId.get(id), name, requests, success_rate, latency_p95_ms, total_tokens]"
      >
        <td class="p-3">
          <a
            :href="urls.byId.get(id)"
            :data-stats-link="`account:${id}`"
            class="text-brand-700 hover:underline"
            @click="links.open($event, id)"
          >
            {{ name }}
          </a>
        </td>
        <td class="p-3 text-right">
          {{ requests }}
        </td>
        <td class="p-3 text-right">
          {{ formatPercent(success_rate) }}
        </td>
        <td class="p-3 text-right">
          {{ formatMsAsSeconds(latency_p95_ms) }}
        </td>
        <td class="p-3 text-right">
          {{ formatCount(total_tokens) }}
        </td>
      </tr>
    </tbody>
  </table>
</template>
