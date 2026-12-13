<script setup lang="ts">
import ThoughtSignatureBadges from '@/components/ThoughtSignatureBadges.vue'
import type { LogEntry } from '@/types'
import { stageLabels } from '@/utils/requests.ts'
import { requestLogRoute, SHORT_REQUEST_ID } from '@/utils/thoughtSignature.ts'

withDefaults(
  defineProps<{
    entry: LogEntry
    /** 是否渲染跳转到请求详情的链接 */
    linkToRequest?: boolean
    /** 请求详情里的极简单行渲染（无徽章、无链接） */
    compact?: boolean
    /** inline：运行日志列表行；archive：历史归档行 */
    variant?: 'inline' | 'archive'
  }>(),
  { linkToRequest: true, compact: false, variant: 'inline' },
)

const emit = defineEmits<{
  filterFp: [fp: string]
}>()

const levelBadgeClass: Record<string, string> = {
  ERROR: 'bg-rose-500/15 text-rose-400 border-rose-500/30',
  CRITICAL: 'bg-rose-500/25 text-rose-300 border-rose-500/40',
  WARNING: 'bg-amber-500/15 text-amber-300 border-amber-500/30',
  INFO: 'bg-sky-500/15 text-sky-300 border-sky-500/30',
  DEBUG: 'bg-slate-800 text-slate-400 border-slate-700',
}

const rowAccentClass: Record<string, string> = {
  ERROR: 'border-l-2 border-l-rose-500 bg-rose-950/20',
  CRITICAL: 'border-l-2 border-l-rose-500 bg-rose-950/30',
  WARNING: 'border-l-2 border-l-amber-400 bg-amber-950/15',
}

</script>

<template>
  <p
    v-if="compact"
    class="border-b border-slate-800 py-2 [overflow-wrap:anywhere]"
  >
    <span class="text-slate-400">{{ entry.ts }}</span>
    <span
      class="mx-1 inline-flex rounded border px-1.5 py-0.5 text-[10px] font-semibold leading-none"
      :class="levelBadgeClass[entry.level] || levelBadgeClass.DEBUG"
    >{{ entry.level }}</span>
    {{ entry.message }}
  </p>
  <div
    v-else
    class="min-w-0 border-l-2 px-2.5 py-2.5 transition-colors [overflow-wrap:anywhere] hover:bg-white/[0.04]"
    :class="rowAccentClass[entry.level] || 'border-l-transparent'"
  >
    <div class="flex flex-wrap items-baseline gap-x-2.5 gap-y-1">
      <span class="text-[11px] text-slate-400 tabular-nums">{{ entry.ts }}</span>
      <span
        class="inline-flex shrink-0 items-center rounded border px-1.5 py-0.5 text-[10px] font-semibold leading-none"
        :class="levelBadgeClass[entry.level] || levelBadgeClass.DEBUG"
      >{{ entry.level }}</span>
      <span
        v-if="variant === 'inline' && entry.category !== 'model'"
        class="max-w-full text-[11px] text-brand-300"
      >{{ entry.name }}</span>
      <span
        v-if="entry.model"
        class="max-w-full text-xs text-brand-300"
      >{{ entry.model }}</span>
      <span
        v-if="entry.account_id"
        class="max-w-full text-xs text-slate-400"
      >{{ entry.account_id }}</span>
      <span
        v-if="variant === 'inline' && entry.stage"
        class="text-xs text-slate-400"
      >
        {{ stageLabels[entry.stage] || entry.stage }}
      </span>
      <router-link
        v-if="variant === 'inline' && linkToRequest && entry.request_id && entry.category === 'model'"
        :to="requestLogRoute(entry)"
        class="max-w-full text-xs text-sky-300 hover:underline"
        :title="entry.request_id"
        :aria-label="`查看请求 ${entry.request_id}`"
      >
        {{ entry.request_id.length > SHORT_REQUEST_ID ? `${entry.request_id.slice(0, SHORT_REQUEST_ID)}…` : entry.request_id }} ↗
      </router-link>
    </div>
    <ThoughtSignatureBadges
      v-if="entry.sig_meta"
      :meta="entry.sig_meta"
      @filter-fp="emit('filterFp', $event)"
    />
    <p class="mt-1 text-[13px] leading-relaxed whitespace-pre-wrap text-slate-200">
      {{ entry.message }}
    </p>
    <router-link
      v-if="variant === 'archive' && entry.request_id"
      :to="requestLogRoute(entry)"
      class="mt-1 inline-block max-w-full text-xs text-sky-300 hover:underline"
    >
      {{ entry.request_id }} ↗
    </router-link>
  </div>
</template>
