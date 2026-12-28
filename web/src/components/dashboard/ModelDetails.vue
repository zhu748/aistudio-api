<script setup lang="ts">
import { ArrowUpRight } from 'lucide-vue-next'
import type { ModelStatItem } from '@/types/stats.ts'
import ModelAccounts from './ModelAccounts.vue'
import { formatCount, formatMsAsSeconds } from './metricFormat.ts'
import { cacheHitRate } from '@/utils/requests.ts'
import type { ModelLinks, useModelLinks } from './useModelLinks.ts'

defineProps<{
  name: string
  details: ModelStatItem
  links: ModelLinks
  open: ReturnType<typeof useModelLinks>['open']
}>()
</script>

<template>
  <tr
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
        <span>思考 {{ formatCount(details.reasoning_tokens) }}</span>
        <span>缓存 {{ formatCount(details.cached_tokens) }}<template v-if="cacheHitRate(details.cached_tokens, details.prompt_tokens)"> {{ cacheHitRate(details.cached_tokens, details.prompt_tokens) }}</template></span>
        <span>总耗时 P50 {{ formatMsAsSeconds(details.latency_p50_ms) }}</span>
        <span>首包 P95 {{ formatMsAsSeconds(details.first_byte_p95_ms) }}</span>
        <a
          :href="links.href"
          data-stats-link="detail"
          class="inline-flex items-center gap-1 text-brand-700"
          @click="open($event, links)"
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
        <ModelAccounts
          :accounts="details.accounts"
          :query="links.query"
        />
      </div>
    </td>
  </tr>
</template>

<style scoped>
@media (max-width: 47.999rem) {
  .model-details, .model-details > td { display: block; }
}
</style>
