<script setup lang="ts">
import { computed, toRefs } from 'vue'
import { useSystemStore } from '@/stores/system.ts'
import type { ModelStatItem } from '@/types/stats.ts'
import { Search } from 'lucide-vue-next'
import ModelDetails from './ModelDetails.vue'
import { formatCount, formatMsAsSeconds, formatPercent } from './metricFormat.ts'
import { useModelLinks } from './useModelLinks.ts'

const props = defineProps<{ stats: Record<string, ModelStatItem>; since?: number; until?: number }>()
const system = useSystemStore()
const { search, expanded, sort } = toRefs(system.modelTable)
const term = computed(() => search.value.trim().toLowerCase())
const ranked = computed(() =>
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

const { models, open } = useModelLinks(ranked, props)

function toggle(name: string) {
  expanded.value = expanded.value === name ? '' : name
}
</script>

<template>
  <section class="surface-card overflow-hidden">
    <div class="px-5 py-4 border-b border-slate-100 flex flex-wrap items-center justify-between gap-3">
      <div>
        <h2 class="font-semibold">
          模型调用统计 <span class="text-xs font-medium text-slate-500 ml-2">{{ models.rows.length }} 个模型</span>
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
          <!-- Only the expanded model needs the full breakdown. Keep the
               eight visible metrics and both links current on every read. -->
          <!-- Vue 3.5 compiles v-memo on the keyed v-for fragment, not its first tr. -->
          <!-- eslint-disable vue/no-useless-template-attributes -->
          <template
            v-for="{ name, row, links } in models.rows"
            :key="name"
            v-memo="[
              links, expanded === name ? row : undefined,
              row.requests, row.success, row.success_rate, row.attempts,
              row.retry_rate, row.first_byte_p50_ms, row.latency_p95_ms, row.total_tokens,
            ]"
          >
            <!-- eslint-enable vue/no-useless-template-attributes -->
            <tr
              :data-stats-row="name"
              class="model-summary hover:bg-slate-50/70"
              :class="{ 'bg-brand-50': expanded === name }"
            >
              <td class="p-4">
                <button
                  class="inline-flex max-w-full items-center gap-2 text-left font-medium text-slate-900 hover:text-brand-700"
                  data-stats-toggle
                  :aria-expanded="expanded === name"
                  @click="toggle(name)"
                >
                  <svg
                    aria-hidden="true"
                    viewBox="0 0 24 24"
                    class="w-4 h-4 shrink-0 text-slate-500 transition-transform"
                    :class="expanded === name ? '' : '-rotate-90'"
                  >
                    <path
                      d="M6 9l6 6 6-6"
                      fill="none"
                      stroke="currentColor"
                      stroke-width="2"
                      stroke-linecap="round"
                      stroke-linejoin="round"
                    />
                  </svg>
                  <span class="font-mono text-[13px] whitespace-normal wrap-anywhere">{{ name }}</span>
                </button>
              </td>
              <td class="p-3 text-right tabular-nums">
                <span
                  class="metric-label"
                  aria-hidden="true"
                >调用 / 成功率</span>
                <a
                  :href="links.href"
                  data-stats-link="all"
                  class="text-brand-700 font-semibold hover:underline"
                  :aria-label="`查看 ${name} 的 ${row.requests} 次调用`"
                  @click="open($event, links)"
                >
                  {{ formatCount(row.requests) }}
                </a>
                <div class="text-xs text-slate-500 mt-1">
                  {{ formatPercent(row.success_rate) }}
                </div>
              </td>
              <td class="p-3 text-right">
                <span
                  class="metric-label"
                  aria-hidden="true"
                >未成功</span>
                <a
                  :href="links.failedHref"
                  data-stats-link="failed"
                  :aria-label="`查看 ${name} 的 ${row.requests - row.success} 次未成功调用`"
                  :class="
                    row.requests > row.success
                      ? 'text-rose-600 hover:underline font-semibold'
                      : 'text-slate-400'
                  "
                  @click="open($event, links, true)"
                >
                  {{ row.requests - row.success }}
                </a>
              </td>
              <td class="p-3 text-right tabular-nums">
                <span
                  class="metric-label"
                  aria-hidden="true"
                >尝试 / 重试率</span>
                {{ row.attempts ?? '—' }}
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
              <!-- P95 already provides the gap. Let more digits fit under the padded
                   Token header before auto layout has to resize every row. -->
              <td class="p-4 text-right tabular-nums md:pl-0">
                <span
                  class="metric-label"
                  aria-hidden="true"
                >Token</span>
                {{ formatCount(row.total_tokens) }}
              </td>
            </tr>
            <ModelDetails
              v-if="expanded === name"
              :name="name"
              :details="row"
              :links="links"
              :open="open"
            />
          </template>
          <tr
            v-if="!models.rows.length"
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
.metric-label { display: none; }
@media (max-width: 47.999rem) {
  .model-table, .model-table > tbody, .model-empty, .model-empty > td { display: block; }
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
    display: block;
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
