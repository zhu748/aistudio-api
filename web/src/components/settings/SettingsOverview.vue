<script setup lang="ts">
import { computed } from 'vue'
import { Activity, Globe, Server, ShieldCheck } from 'lucide-vue-next'
import type { SystemConfig } from '@/types/system.ts'

const props = defineProps<{ config: SystemConfig | null }>()

const facts = computed(() => {
  const cfg = props.config
  return [
    { label: '监听端口', value: cfg ? `:${cfg.port || 8080}` : '—', icon: Server, mono: true },
    {
      label: '日志级别',
      value: cfg ? cfg.log_level || 'INFO' : '—',
      note: cfg ? (cfg.dump_to_file ? '正文转储开' : '正文转储关') : undefined,
      icon: Activity,
      mono: true,
    },
    {
      label: '全局出口代理',
      value: cfg ? (cfg.proxy_configured ? '已启用代理' : '直连模式') : '—',
      icon: Globe,
    },
    {
      label: '控制台鉴权',
      value: cfg ? (cfg.auth_enabled ? '已启用鉴权' : '免密访问') : '—',
      icon: ShieldCheck,
      warning: cfg && !cfg.auth_enabled,
    },
  ]
})
</script>

<template>
  <dl
    aria-label="当前运行配置"
    class="surface-card grid grid-cols-2 overflow-hidden rounded-2xl sm:grid-cols-4"
  >
    <div
      v-for="(fact, index) in facts"
      :key="fact.label"
      class="min-w-0 space-y-1.5 px-3 py-3 sm:px-4 sm:py-3.5"
      :class="[
        index % 2 ? 'border-l border-slate-100' : '',
        index >= 2 ? 'border-t border-slate-100 sm:border-t-0' : '',
        index === 2 ? 'sm:border-l sm:border-slate-100' : '',
      ]"
    >
      <dt class="flex items-center gap-1.5 text-xs font-medium text-slate-600">
        <component
          :is="fact.icon"
          class="size-3.5 shrink-0 text-brand-600"
          aria-hidden="true"
        />
        {{ fact.label }}
      </dt>
      <dd
        class="flex flex-wrap items-baseline gap-x-2 text-sm font-semibold"
        :class="fact.warning ? 'text-amber-800' : 'text-slate-900'"
      >
        <span :class="fact.mono ? 'font-mono' : ''">{{ fact.value }}</span>
        <span
          v-if="fact.note"
          class="text-xs font-normal text-slate-600"
        >{{ fact.note }}</span>
      </dd>
    </div>
  </dl>
</template>
