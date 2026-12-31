<script setup lang="ts">
import { computed } from 'vue'
import { logLevel } from '@/components/logs/logLevel.ts'
import ThoughtSignatureBadges from '@/components/ThoughtSignatureBadges.vue'
import type { LogEntry } from '@/types'
import { stageLabels } from '@/utils/requests.ts'
import { requestLogRoute, SHORT_REQUEST_ID } from '@/utils/thoughtSignature.ts'

const { entry, compact, variant = 'inline' } = defineProps<{
  entry: LogEntry
  /** 请求详情中的简洁行，不显示链接。 */
  compact?: boolean
  variant?: 'inline' | 'archive'
}>()

const label = computed(() => entry.level?.trim() ? entry.level : 'INFO')
const severity = computed(() => logLevel(entry.level))

const emit = defineEmits<{
  filterFp: [fp: string]
}>()
</script>

<template>
  <p
    v-if="compact"
    class="border-b border-slate-800 py-2 [overflow-wrap:anywhere]"
  >
    <span class="text-slate-400">{{ entry.ts }}</span>
    <span
      class="mx-1 inline-flex rounded border px-1.5 py-0.5 text-[10px] font-semibold leading-none"
      :class="severity.badge"
    >{{ label }}</span>
    {{ entry.message }}
  </p>
  <div
    v-else
    class="min-w-0 border-l-2 px-2.5 py-2.5 transition-colors [overflow-wrap:anywhere] hover:bg-white/[0.04]"
    :class="severity.accent"
  >
    <div class="flex flex-wrap items-baseline gap-x-2.5 gap-y-1">
      <span class="text-[11px] text-slate-400 tabular-nums">{{ entry.ts }}</span>
      <span
        class="inline-flex shrink-0 items-center rounded border px-1.5 py-0.5 text-[10px] font-semibold leading-none"
        :class="severity.badge"
      >{{ label }}</span>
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
        v-if="variant === 'inline' && entry.request_id && entry.category === 'model'"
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
