<script setup lang="ts">
import { computed } from 'vue'
import type { RequestMetricsResponse } from '@/types/stats.ts'
import { formatPercent } from './metricFormat.ts'

const props = defineProps<{ stats: RequestMetricsResponse; by: 'accounts' | 'keys' }>()
const isAccount = computed(() => props.by === 'accounts')
const rows = computed(() => {
  const { accounts, keys, since, until } = props.stats
  return Object.entries(isAccount.value ? accounts : keys)
    .map(([id, item]) => ({
      id,
      item,
      name: isAccount.value ? accounts[id].name : id,
      query: {
        since: String(since),
        until: String(until),
        ...(isAccount.value
          ? { account_id: id === '未调度' ? '__unassigned__' : id }
          : { key_id: id === '匿名' ? '__anonymous__' : id }),
      },
    }))
    .sort((a, b) => b.item.requests - a.item.requests)
})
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
            v-for="row in rows"
            :key="row.id"
            :data-stats-row="row.id"
            class="hover:bg-slate-50"
          >
            <td class="max-w-24 sm:max-w-48 truncate px-2 py-4 sm:px-5">
              <router-link
                :to="{ path: '/requests', query: row.query }"
                :title="row.name"
                :data-stats-link="by"
                class="inline-block max-w-full truncate align-top font-medium text-brand-700 hover:underline"
              >
                {{ row.name }}
              </router-link>
            </td>
            <td class="px-2 py-3 sm:px-3 text-right">
              {{ row.item.requests.toLocaleString() }}
            </td>
            <td class="px-2 py-3 sm:px-3 text-right">
              {{ formatPercent(row.item.success_rate) }}
            </td>
            <td class="px-2 py-3 sm:px-5 text-right">
              {{ row.item.total_tokens.toLocaleString() }}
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
