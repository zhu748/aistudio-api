<script setup lang="ts">
import { computed, toRefs } from 'vue'
import { useSystemStore } from '@/stores/system.ts'
import type { ModelStatItem } from '@/types/stats.ts'
import { Search } from 'lucide-vue-next'
import ModelStatsRow from './ModelStatsRow.vue'

const props = defineProps<{ stats: Record<string, ModelStatItem>; since?: number; until?: number }>()
const system = useSystemStore()
const { search, expanded, sort } = toRefs(system.modelTable)
const term = computed(() => search.value.trim().toLowerCase())
const rows = computed(() =>
  Object.entries(props.stats)
    .filter(([name]) => name.toLowerCase().includes(term.value))
    .sort(([, a], [, b]) =>
      sort.value === 'latency'
        ? (b.latency_p95_ms || 0) - (a.latency_p95_ms || 0)
        : sort.value === 'errors'
          ? b.requests - b.success - (a.requests - a.success)
          : b.requests - a.requests,
    ),
)

function toggle(name: string) {
  expanded.value = expanded.value === name ? '' : name
}
</script>

<template>
  <section class="surface-card overflow-hidden">
    <div class="px-5 py-4 border-b border-slate-100 flex flex-wrap items-center justify-between gap-3">
      <div>
        <h2 class="font-semibold">
          模型调用统计 <span class="text-xs font-medium text-slate-500 ml-2">{{ rows.length }} 个模型</span>
        </h2>
        <p class="text-xs text-slate-500 mt-1">
          按最终结果统计，重试成功只计一次。展开模型可查看账号明细。
        </p>
      </div>
      <div class="grid w-full min-w-0 items-center gap-2 sm:flex sm:w-auto">
        <div class="relative min-w-0">
          <Search class="w-4 h-4 absolute left-2.5 top-1/2 -translate-y-1/2 text-slate-400 pointer-events-none" /><input
            v-model="search"
            aria-label="搜索模型"
            class="field-input pl-8 w-full sm:w-48"
            placeholder="搜索模型"
          >
        </div>
        <select
          v-model="sort"
          aria-label="统计排序"
          class="field-input"
        >
          <option value="requests">
            调用数排序
          </option>
          <option value="errors">
            未成功数排序
          </option>
          <option value="latency">
            P95 耗时排序
          </option>
        </select>
      </div>
    </div>
    <div
      class="overflow-x-auto"
      role="region"
      tabindex="0"
      aria-label="模型调用统计表"
    >
      <table class="model-table w-full text-sm text-left whitespace-nowrap">
        <thead class="bg-slate-50 text-xs text-slate-500">
          <tr>
            <th class="p-4">
              模型
            </th>
            <th class="p-3 text-right">
              调用 / 成功率
            </th>
            <th class="p-3 text-right">
              未成功
            </th>
            <th class="p-3 text-right">
              上游尝试 / 重试率
            </th>
            <th class="p-3 text-right">
              首包 P50
            </th>
            <th class="p-3 text-right">
              耗时 P95
            </th>
            <th class="p-4 text-right">
              Token
            </th>
          </tr>
        </thead>
        <tbody class="divide-y divide-slate-100">
          <!-- Compare only visible values across snapshots. Pass the full,
               current breakdown to the expanded row, never to hidden rows. -->
          <ModelStatsRow
            v-for="[name, row] in rows"
            :key="name"
            :name="name"
            :details="expanded === name ? row : undefined"
            :requests="row.requests"
            :success="row.success"
            :success-rate="row.success_rate"
            :attempts="row.attempts"
            :retry-rate="row.retry_rate"
            :first-byte-p50-ms="row.first_byte_p50_ms"
            :latency-p95-ms="row.latency_p95_ms"
            :total-tokens="row.total_tokens"
            :since="since"
            :until="until"
            @toggle="toggle"
          />
          <tr
            v-if="!rows.length"
            class="model-empty"
          >
            <td
              colspan="7"
              class="px-4 py-10 whitespace-normal text-center text-slate-500"
            >
              {{ term ? '没有匹配的模型' : '当前时间范围暂无模型调用' }}
            </td>
          </tr>
        </tbody>
      </table>
    </div>
  </section>
</template>

<style scoped>
/* Keep a single set of interactive links and expansion state at every width. */
@media (max-width: 47.999rem) {
  .model-table, .model-table > tbody, .model-empty, .model-empty > td { display: block; }
  .model-table > thead {
    position: absolute;
    width: 1px;
    height: 1px;
    overflow: hidden;
    clip-path: inset(50%);
  }
}
</style>
