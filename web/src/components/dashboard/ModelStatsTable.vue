<script setup lang="ts">
import { computed, ref } from 'vue'
import type { ModelStatItem } from '@/types/stats.ts'
import { Search, ArrowUpRight, ChevronDown } from 'lucide-vue-next'
import { formatMsAsSeconds, formatPercent } from './metricFormat.ts'

const props = defineProps<{ stats: Record<string, ModelStatItem>; since?: number; until?: number }>()
const search = ref('')
const expanded = ref('')
const sort = ref('requests')
const term = computed(() => search.value.trim().toLowerCase())
const rows = computed(() =>
  Object.entries(props.stats)
    .map(([name, item]) => ({ name, ...item }))
    .filter((row) => row.name.toLowerCase().includes(term.value))
    .sort((a, b) =>
      sort.value === 'latency'
        ? (b.latency_p95_ms || 0) - (a.latency_p95_ms || 0)
        : sort.value === 'errors'
          ? b.requests - b.success - (a.requests - a.success)
          : b.requests - a.requests,
    ),
)
function requestLink(model: string, failed = false) {
  return {
    path: '/requests',
    query: {
      model: model === '未识别模型' ? '__unknown__' : model,
      ...(props.since != null ? { since: String(props.since) } : {}),
      ...(props.until != null ? { until: String(props.until) } : {}),
      ...(failed ? { result: 'failed' } : {}),
    },
  }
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
          <template
            v-for="row in rows"
            :key="row.name"
          >
            <tr
              class="model-summary hover:bg-slate-50/70"
              :class="{ 'bg-brand-50': expanded === row.name }"
            >
              <td class="p-4">
                <button
                  class="inline-flex max-w-full items-center gap-2 text-left font-medium text-slate-900 hover:text-brand-700"
                  :aria-expanded="expanded === row.name"
                  @click="expanded = expanded === row.name ? '' : row.name"
                >
                  <ChevronDown
                    class="w-4 h-4 shrink-0 text-slate-500 transition-transform"
                    :class="expanded === row.name ? '' : '-rotate-90'"
                  /><span class="font-mono text-[13px] whitespace-normal wrap-anywhere">{{ row.name }}</span>
                </button>
              </td>
              <td class="p-3 text-right tabular-nums">
                <span
                  class="metric-label"
                  aria-hidden="true"
                >调用 / 成功率</span>
                <router-link
                  :to="requestLink(row.name)"
                  class="text-brand-700 font-semibold hover:underline"
                  :aria-label="`查看 ${row.name} 的 ${row.requests} 次调用`"
                >
                  {{ row.requests.toLocaleString() }}
                </router-link>
                <div class="text-xs text-slate-500 mt-1">
                  {{ formatPercent(row.success_rate) }}
                </div>
              </td>
              <td class="p-3 text-right">
                <span
                  class="metric-label"
                  aria-hidden="true"
                >未成功</span>
                <router-link
                  :to="requestLink(row.name, true)"
                  :aria-label="`查看 ${row.name} 的 ${row.requests - row.success} 次未成功调用`"
                  :class="
                    row.requests > row.success
                      ? 'text-rose-600 hover:underline font-semibold'
                      : 'text-slate-400'
                  "
                >
                  {{ row.requests - row.success }}
                </router-link>
              </td>
              <td class="p-3 text-right tabular-nums">
                <span
                  class="metric-label"
                  aria-hidden="true"
                >尝试 / 重试率</span>
                {{ row.attempts || 0 }}
                <div class="text-xs text-slate-500 mt-1">
                  {{ formatPercent(row.retry_rate) }}
                </div>
              </td>
              <td class="p-3 text-right tabular-nums">
                <span
                  class="metric-label"
                  aria-hidden="true"
                >首包 P50</span>
                {{ formatMsAsSeconds(row.first_byte_p50_ms) }}
              </td>
              <td class="p-3 text-right tabular-nums">
                <span
                  class="metric-label"
                  aria-hidden="true"
                >耗时 P95</span>
                {{ formatMsAsSeconds(row.latency_p95_ms) }}
              </td>
              <td class="p-4 text-right tabular-nums">
                <span
                  class="metric-label"
                  aria-hidden="true"
                >Token</span>
                {{ row.total_tokens.toLocaleString() }}
              </td>
            </tr>
            <tr v-if="expanded === row.name">
              <td
                colspan="7"
                class="bg-slate-50 px-4 sm:px-6 py-4 whitespace-normal wrap-anywhere"
              >
                <div class="flex flex-wrap gap-x-6 gap-y-3 text-xs text-slate-600">
                  <span>输入 {{ row.prompt_tokens.toLocaleString() }}</span><span>输出 {{ row.completion_tokens.toLocaleString() }}</span><span>思考 {{ (row.reasoning_tokens || 0).toLocaleString() }}</span><span>缓存 {{ (row.cached_tokens || 0).toLocaleString() }}</span><span>总耗时 P50 {{ formatMsAsSeconds(row.latency_p50_ms) }}</span><span>首包 P95 {{ formatMsAsSeconds(row.first_byte_p95_ms) }}</span><router-link
                    :to="requestLink(row.name)"
                    class="inline-flex items-center gap-1 text-brand-700"
                  >
                    查看调用记录<ArrowUpRight class="w-3.5 h-3.5" />
                  </router-link>
                </div>
                <div class="flex flex-wrap gap-2 mt-3">
                  <span
                    v-for="(count, reason) in row.finish_reasons"
                    :key="reason"
                    class="px-2 py-1 rounded bg-white border border-slate-200 text-xs"
                  >{{ reason }} · {{ count }}</span>
                </div>
                <div
                  v-if="row.accounts?.length"
                  class="mt-4 overflow-x-auto rounded-lg border border-slate-200 bg-white"
                >
                  <table class="w-full text-xs whitespace-nowrap">
                    <thead class="bg-slate-50 text-slate-500">
                      <tr>
                        <th class="p-3">
                          最终服务账号
                        </th>
                        <th class="p-3 text-right">
                          调用
                        </th>
                        <th class="p-3 text-right">
                          成功率
                        </th>
                        <th class="p-3 text-right">
                          耗时 P95
                        </th>
                        <th class="p-3 text-right">
                          Token
                        </th>
                      </tr>
                    </thead>
                    <tbody class="divide-y divide-slate-100">
                      <tr
                        v-for="account in row.accounts"
                        :key="account.account_id"
                      >
                        <td class="p-3">
                          <router-link
                            :to="{
                              path: '/requests',
                              query: {
                                ...requestLink(row.name).query,
                                account_id:
                                  account.account_id === '未调度' ? '__unassigned__' : account.account_id,
                              },
                            }"
                            class="text-brand-700 hover:underline"
                          >
                            {{ account.name }}
                          </router-link>
                        </td>
                        <td class="p-3 text-right">
                          {{ account.requests }}
                        </td>
                        <td class="p-3 text-right">
                          {{ formatPercent(account.success_rate) }}
                        </td>
                        <td class="p-3 text-right">
                          {{ formatMsAsSeconds(account.latency_p95_ms) }}
                        </td>
                        <td class="p-3 text-right">
                          {{ account.total_tokens.toLocaleString() }}
                        </td>
                      </tr>
                    </tbody>
                  </table>
                </div>
              </td>
            </tr>
          </template>
          <tr v-if="!rows.length">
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
.metric-label { display: none; }

/* Keep a single set of interactive links and expansion state at every width. */
@media (max-width: 47.999rem) {
  .model-table, .model-table > tbody, .model-table > tbody > tr:not(.model-summary),
  .model-table > tbody > tr > td { display: block; }
  .model-table > thead {
    position: absolute;
    width: 1px;
    height: 1px;
    overflow: hidden;
    clip-path: inset(50%);
  }
  .model-summary {
    display: grid;
    grid-template-columns: repeat(3, minmax(0, 1fr));
    align-items: start;
    gap: 12px 8px;
    padding: 16px;
  }
  .model-summary > td {
    padding: 0;
    font-size: 13px;
    text-align: left;
    white-space: normal;
    overflow-wrap: anywhere;
  }
  .model-summary > td:first-child { grid-column: 1 / -1; }
  .metric-label {
    display: block;
    margin-bottom: 4px;
    color: var(--color-slate-500);
    font-size: 11px;
  }
}
</style>
