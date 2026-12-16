<script setup lang="ts">
import { useId } from 'vue'
import type { CookieGroup } from './useCookieGroups.ts'
import { formatAccountTime } from '@/utils/format.ts'
import { ChevronRight, Cookie, FolderMinus } from 'lucide-vue-next'

defineProps<{
  group: CookieGroup
  activeStale: boolean
  collapsed: boolean
}>()

const emit = defineEmits<{
  toggle: []
  deleteGroup: []
}>()

const titleId = useId()
const panelId = useId()
</script>

<template>
  <div>
    <div
      class="flex items-center justify-between gap-1.5 px-3 py-1.5 sm:gap-3 sm:px-5"
      :class="group.hasActive ? 'bg-brand-50/60' : 'bg-white'"
    >
      <button
        type="button"
        :aria-expanded="!collapsed"
        :aria-controls="panelId"
        :aria-labelledby="titleId"
        class="flex min-w-0 flex-1 items-center gap-2 rounded-lg px-1 py-2 text-left hover:bg-slate-100/80 sm:gap-3 sm:px-1.5"
        @click="emit('toggle')"
      >
        <ChevronRight
          class="size-4 shrink-0 text-slate-500 transition-transform"
          :class="{ 'rotate-90': !collapsed }"
          aria-hidden="true"
        />
        <span
          class="hidden size-8 shrink-0 items-center justify-center rounded-lg sm:flex"
          :class="group.hasActive ? 'bg-brand-100 text-brand-700' : 'bg-slate-100 text-slate-600'"
        >
          <Cookie
            class="size-4"
            aria-hidden="true"
          />
        </span>
        <span class="min-w-0 flex-1">
          <span class="flex flex-wrap items-center gap-x-2 gap-y-1">
            <span
              :id="titleId"
              class="min-w-0 break-words text-sm font-semibold text-slate-900"
            >
              {{ group.name }}
            </span>
            <span class="whitespace-nowrap text-xs text-slate-600 tabular-nums">
              {{ group.accounts.length }} 个子账号
            </span>
            <span
              v-if="group.hasActive"
              class="whitespace-nowrap rounded-full bg-emerald-50 px-2 py-0.5 text-[10px] font-semibold text-emerald-700"
            >
              {{ activeStale ? '含上次激活节点' : '含激活节点' }}
            </span>
          </span>
          <span class="mt-1 flex min-w-0 flex-wrap items-center gap-x-3 gap-y-0.5 text-[11px] text-slate-600 tabular-nums">
            <span class="whitespace-nowrap">导入 {{ formatAccountTime(group.createdAt) }}</span>
            <span
              class="min-w-0 max-w-full truncate font-mono sm:max-w-56"
              :title="group.id"
            >指纹 {{ String(group.id || '').replace(/^cookie_/, '') }}</span>
          </span>
        </span>
      </button>

      <div class="flex shrink-0 items-center gap-2 sm:gap-3">
        <div class="hidden items-center gap-2.5 text-xs tabular-nums md:flex">
          <span class="text-slate-600">累计调用 <strong class="text-slate-800">{{ group.totalRequests ?? '—' }}</strong></span>
          <span :class="(group.totalRateLimited ?? 0) > 0 ? 'font-semibold text-amber-700' : 'text-slate-600'">
            429: {{ group.totalRateLimited ?? '—' }}
          </span>
        </div>
        <button
          type="button"
          class="flex min-h-8 items-center gap-1 rounded-md px-2 text-xs text-slate-500 hover:bg-rose-50 hover:text-rose-700"
          :aria-label="`删除整组 ${group.name}`"
          title="删除整份 Cookie 及其下所有子账号"
          @click="emit('deleteGroup')"
        >
          <FolderMinus class="size-4" />
          <span class="hidden md:inline">删除整组</span>
        </button>
      </div>
    </div>

    <div
      :id="panelId"
      data-account-rows
      :hidden="collapsed"
      class="space-y-2 border-t border-slate-100 bg-slate-50/80 px-2.5 py-2.5 sm:px-5"
    >
      <template v-if="!collapsed">
        <slot />
      </template>
    </div>
  </div>
</template>
