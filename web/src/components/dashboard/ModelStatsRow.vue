<script setup lang="ts">
import { computed } from 'vue'
import { stringifyQuery, useLink, useRouter } from 'vue-router'
import { ArrowUpRight } from 'lucide-vue-next'
import type { ModelStatItem } from '@/types/stats.ts'
import { formatCount, formatMsAsSeconds, formatPercent } from './metricFormat.ts'

const props = defineProps<{
  name: string
  since?: number
  until?: number
  details?: ModelStatItem
  requests: number
  success: number
  successRate?: number | null
  attempts?: number
  retryRate?: number | null
  firstByteP50Ms?: number | null
  latencyP95Ms?: number | null
  totalTokens: number
}>()
const emit = defineEmits<{ toggle: [name: string] }>()

const failureFilter = { result: 'failed' }
function requestLink(failed = false) {
  const model = props.name
  return {
    path: '/requests',
    query: {
      model: model === '未识别模型' ? '__unknown__' : model,
      ...(props.since != null ? { since: String(props.since) } : {}),
      ...(props.until != null ? { until: String(props.until) } : {}),
      ...(failed ? failureFilter : {}),
    },
  }
}

// Both targets use the same absolute path, no hash, and a model query.
// Encode the common part once without matching /requests twice per row
// on each poll. Keep useLink for clicks and for custom query serializers.
const { history, stringifyQuery: custom } = useRouter().options
const to = computed(() => requestLink())
const { href: all, navigate } = useLink({ to })
const { href: failed, navigate: showFailures } = useLink({ to: computed(() => requestLink(true)) })
const failureSuffix = '&' + stringifyQuery(failureFilter)
const fullPath = computed(() => to.value.path + '?' + stringifyQuery(to.value.query))
const href = custom ? all : computed(() => history.createHref(fullPath.value))
const failedHref = custom ? failed : computed(() => history.createHref(fullPath.value + failureSuffix))
</script>

<template>
  <tr
    :data-stats-row="name"
    class="model-summary hover:bg-slate-50/70"
    :class="{ 'bg-brand-50': !!details }"
  >
    <td class="p-4">
      <button
        class="inline-flex max-w-full items-center gap-2 text-left font-medium text-slate-900 hover:text-brand-700"
        data-stats-toggle
        :aria-expanded="!!details"
        @click="emit('toggle', name)"
      >
        <svg
          aria-hidden="true"
          viewBox="0 0 24 24"
          class="w-4 h-4 shrink-0 text-slate-500 transition-transform"
          :class="details ? '' : '-rotate-90'"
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
        :href="href"
        data-stats-link="all"
        class="text-brand-700 font-semibold hover:underline"
        :aria-label="`查看 ${name} 的 ${requests} 次调用`"
        @click="navigate"
      >
        {{ formatCount(requests) }}
      </a>
      <div class="text-xs text-slate-500 mt-1">
        {{ formatPercent(successRate) }}
      </div>
    </td>
    <td class="p-3 text-right">
      <span
        class="metric-label"
        aria-hidden="true"
      >未成功</span>
      <a
        :href="failedHref"
        data-stats-link="failed"
        :aria-label="`查看 ${name} 的 ${requests - success} 次未成功调用`"
        :class="
          requests > success
            ? 'text-rose-600 hover:underline font-semibold'
            : 'text-slate-400'
        "
        @click="showFailures"
      >
        {{ requests - success }}
      </a>
    </td>
    <td class="p-3 text-right tabular-nums">
      <span
        class="metric-label"
        aria-hidden="true"
      >尝试 / 重试率</span>
      {{ attempts || 0 }}
      <div class="text-xs text-slate-500 mt-1">
        {{ formatPercent(retryRate) }}
      </div>
    </td>
    <td class="p-3 text-right tabular-nums">
      <span
        class="metric-label"
        aria-hidden="true"
      >首包 P50</span>
      {{ formatMsAsSeconds(firstByteP50Ms) }}
    </td>
    <td class="p-3 text-right tabular-nums">
      <span
        class="metric-label"
        aria-hidden="true"
      >耗时 P95</span>
      {{ formatMsAsSeconds(latencyP95Ms) }}
    </td>
    <!-- P95 already provides the gap. Let more digits fit under the padded
         Token header before auto layout has to resize every row. -->
    <td class="p-4 text-right tabular-nums md:pl-0">
      <span
        class="metric-label"
        aria-hidden="true"
      >Token</span>
      {{ formatCount(totalTokens) }}
    </td>
  </tr>
  <tr
    v-if="details"
    :data-stats-row="name"
    class="model-details"
  >
    <td
      colspan="7"
      class="bg-slate-50 px-4 sm:px-6 py-4 whitespace-normal wrap-anywhere"
    >
      <div class="flex flex-wrap gap-x-6 gap-y-3 text-xs text-slate-600">
        <span>输入 {{ formatCount(details.prompt_tokens) }}</span>
        <span>输出 {{ formatCount(details.completion_tokens) }}</span>
        <span>思考 {{ formatCount(details.reasoning_tokens || 0) }}</span>
        <span>缓存 {{ formatCount(details.cached_tokens || 0) }}</span>
        <span>总耗时 P50 {{ formatMsAsSeconds(details.latency_p50_ms) }}</span>
        <span>首包 P95 {{ formatMsAsSeconds(details.first_byte_p95_ms) }}</span>
        <a
          :href="href"
          data-stats-link="detail"
          class="inline-flex items-center gap-1 text-brand-700"
          @click="navigate"
        >
          查看调用记录<ArrowUpRight class="w-3.5 h-3.5" />
        </a>
      </div>
      <div class="flex flex-wrap gap-2 mt-3">
        <span
          v-for="(count, reason) in details.finish_reasons"
          :key="reason"
          class="px-2 py-1 rounded bg-white border border-slate-200 text-xs"
        >{{ reason }} · {{ count }}</span>
      </div>
      <div
        v-if="details.accounts?.length"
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
              v-for="account in details.accounts"
              :key="account.account_id"
            >
              <td class="p-3">
                <router-link
                  :data-stats-link="`account:${account.account_id}`"
                  :to="{
                    path: '/requests',
                    query: {
                      ...requestLink().query,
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
                {{ formatCount(account.total_tokens) }}
              </td>
            </tr>
          </tbody>
        </table>
      </div>
    </td>
  </tr>
</template>

<style scoped>
.metric-label { display: none; }

@media (max-width: 47.999rem) {
  .model-details, .model-details > td, .model-summary > td { display: block; }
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
