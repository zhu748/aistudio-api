<script setup lang="ts">
import { computed } from 'vue'
import type { RequestMetricsResponse } from '@/types/stats.ts'
import { formatCount, formatPercent } from './metricFormat.ts'
import UsageBreakdownLink from './UsageBreakdownLink.vue'

const props = defineProps<{ stats: RequestMetricsResponse; by: 'accounts' | 'keys' }>()
const isAccount = computed(() => props.by === 'accounts')
const rows = computed(() =>
  Object.entries(props.stats[props.by]).sort(([, a], [, b]) => b.requests - a.requests),
)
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
          <tr
            v-for="[id, item] in rows"
            :key="id"
            :data-stats-row="id"
            class="hover:bg-slate-50"
          >
            <td class="max-w-24 sm:max-w-48 truncate px-2 py-4 sm:px-5">
              <UsageBreakdownLink
                :id="id"
                :by="by"
                :name="isAccount ? stats.accounts[id].name : id"
                :since="stats.since"
                :until="stats.until"
              />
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
