<script setup lang="ts">
import { computed } from 'vue'
import type { RequestMetricsResponse } from '@/types/stats.ts'
import { formatCount, formatPercent } from './metricFormat.ts'
import { useUsageLinks } from './useUsageLinks.ts'

const props = defineProps<{ stats: RequestMetricsResponse; by: 'accounts' | 'keys' }>()
const isAccount = computed(() => props.by === 'accounts')
const rows = computed(() =>
  Object.entries(props.stats[props.by]).sort(([, a], [, b]) => b.requests - a.requests),
)
const links = useUsageLinks(() => props.by, () => ({
  since: String(props.stats.since), until: String(props.stats.until),
}))
</script>

<template>
  <section class="surface-card overflow-hidden">
    <h2 class="p-5 font-semibold">
      {{ isAccount ? '账号调用分布' : '客户端密钥分布' }}
    </h2>
    <div class="overflow-x-auto">
      <table class="w-full text-left text-xs whitespace-nowrap">
        <thead class="bg-slate-50 text-slate-600">
          <tr>
            <th class="px-2 py-3 sm:px-5">
              {{ isAccount ? '最终服务账号' : '密钥标识' }}
            </th>
            <th class="px-2 py-3 sm:px-3 text-right">
              调用
            </th>
            <th class="px-2 py-3 sm:px-3 text-right">
              成功率
            </th>
            <th class="px-2 py-3 sm:px-5 text-right">
              Token
            </th>
          </tr>
        </thead>
        <tbody class="divide-y divide-slate-100">
          <!-- Key handles identity. Compare the visible cells and filters;
               a fixed-window refresh replaces even unchanged records. -->
          <tr
            v-for="[id, item] in rows"
            :key="id"
            v-memo="[
              by, stats.since, stats.until, isAccount && stats.accounts[id].name,
              item.requests, item.success_rate, item.total_tokens,
            ]"
            :data-stats-row="id"
            class="hover:bg-slate-50"
          >
            <td class="max-w-24 sm:max-w-48 truncate px-2 py-4 sm:px-5">
              <a
                :href="links.href(id)"
                :title="isAccount ? stats.accounts[id].name : id"
                :data-stats-link="by"
                class="text-brand-700 hover:underline inline-block max-w-full truncate align-top font-medium"
                @click="links.open($event, id)"
              >
                {{ isAccount ? stats.accounts[id].name : id }}
              </a>
            </td>
            <td class="px-2 py-3 sm:px-3 text-right">
              {{ formatCount(item.requests) }}
            </td>
            <td class="px-2 py-3 sm:px-3 text-right">
              {{ formatPercent(item.success_rate) }}
            </td>
            <td class="px-2 py-3 sm:px-5 text-right">
              {{ formatCount(item.total_tokens) }}
            </td>
          </tr>
          <tr v-if="!rows.length">
            <td
              colspan="4"
              class="p-8 text-center text-slate-500"
            >
              {{ isAccount ? '暂无账号调用' : '暂无密钥调用' }}
            </td>
          </tr>
        </tbody>
      </table>
    </div>
  </section>
</template>
