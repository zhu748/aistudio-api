<script setup lang="ts">
import { nextTick, onScopeDispose, ref, useId } from 'vue'
import { ChevronRight, ListChecks } from 'lucide-vue-next'
import type { RequestHistoryRow } from '@/composables/requestHistorySnapshot.ts'
import Button from '@/components/ui/Button.vue'
import { duration, protocolLabels, requestResultClass, requestResultLabel } from '@/utils/requests.ts'

defineProps<{
  rows: RequestHistoryRow[]
  loading: boolean
  sameFilters: boolean
  showingSnapshot: boolean
}>()

const emit = defineEmits<{ show: [row: RequestHistoryRow] }>()

// Match Tailwind xl without mounting a second, hidden set of rows and actions.
const wide = window.matchMedia('(min-width: 80rem)')
const desktop = ref(wide.matches)
const rowPrefix = `${useId()}-request-`
defineExpose({
  focusRow(id: string) {
    const button = document.getElementById(rowPrefix + id)
    if (!button) return false
    button.focus({ preventScroll: true })
    if (document.activeElement !== button) return false
    button.scrollIntoView({ block: 'nearest', inline: 'nearest' })
    return true
  },
})
function changeLayout() {
  const id = document.activeElement?.id
  desktop.value = wide.matches
  if (id?.startsWith(rowPrefix)) void nextTick(() => document.getElementById(id)?.focus())
}
wide.addEventListener('change', changeLayout)
onScopeDispose(() => wide.removeEventListener('change', changeLayout))

function shortId(id: string) {
  return id.length > 16 ? `${id.slice(0, 16)}…` : id
}
</script>

<template>
  <div class="px-4 py-4 sm:px-5">
    <h2
      id="finished-requests-title"
      class="text-sm font-semibold"
    >
      历史请求
    </h2>
    <p
      class="mt-1 text-xs text-slate-600"
      aria-live="polite"
    >
      {{ showingSnapshot
        ? (loading ? '已显示上次记录，正在更新…' : '当前显示上次读取的记录')
        : '等待交付的记录也会显示在这里，暂不计入看板统计。' }}
    </p>
  </div>
  <div
    v-if="rows.length && desktop"
    class="relative overflow-x-auto"
    tabindex="0"
    role="region"
    aria-label="历史请求列表"
  >
    <table class="w-full text-sm text-left whitespace-nowrap">
      <thead class="border-y border-slate-100 bg-slate-50/90 text-xs text-slate-600">
        <tr>
          <th
            scope="col"
            class="p-4"
          >
            时间 / 请求 ID
          </th>
          <th
            scope="col"
            class="p-3"
          >
            模型 / 协议
          </th>
          <th
            scope="col"
            class="p-3"
          >
            账号
          </th>
          <th
            scope="col"
            class="p-3"
          >
            结果 / HTTP
          </th>
          <th
            scope="col"
            class="p-3 text-right"
          >
            首包 / 总耗时
          </th>
          <th
            scope="col"
            class="p-3 text-right"
          >
            尝试 / Token
          </th>
          <th
            scope="col"
            class="p-4 text-right"
          >
            操作
          </th>
        </tr>
      </thead>
      <tbody class="divide-y divide-slate-100">
        <tr
          v-for="row in rows"
          :key="row.request_id"
          class="transition-colors hover:bg-brand-50/55 focus-within:bg-brand-50/55"
        >
          <td class="p-4 text-xs">
            {{ new Date(row.started_at * 1000).toLocaleString() }}
            <div
              class="text-slate-500 font-mono mt-1"
              :title="row.request_id"
            >
              {{ shortId(row.request_id) }}
            </div>
          </td>
          <td class="p-3">
            <div
              class="max-w-52 truncate font-mono text-xs font-medium"
              :title="row.model"
            >
              {{ row.model || '未解析' }}
            </div>
            <div class="text-xs text-slate-500 mt-1">
              {{ protocolLabels[row.protocol || ''] || row.protocol || '—' }} ·
              {{ row.is_stream ? '流式' : '非流式' }}
            </div>
          </td>
          <td
            class="p-3 max-w-48 truncate text-xs"
            :title="row.account_name || row.account_id"
          >
            {{ row.account_name || row.account_id || '未调度' }}
          </td>
          <td class="p-3">
            <span
              class="status-pill"
              :class="requestResultClass(row)"
            >{{ requestResultLabel(row) }}</span><span
              class="text-xs text-slate-500 ml-2"
            >{{ row.status_code || '—' }}</span>
          </td>
          <td class="p-3 text-right text-xs tabular-nums">
            {{ duration(row.first_byte_ms) }} / {{ duration(row.elapsed_ms) }}
          </td>
          <td class="p-3 text-right text-xs tabular-nums">
            {{ row.attempt_count }} 次
            <div class="text-slate-500 mt-1">
              {{ row.total_tokens ?? '—' }}
            </div>
          </td>
          <td class="p-4">
            <Button
              :id="rowPrefix + row.request_id"
              size="xs"
              :aria-label="`查看请求 ${row.request_id}`"
              @click="emit('show', row)"
            >
              查看<ChevronRight
                aria-hidden="true"
                class="size-3"
              />
            </Button>
          </td>
        </tr>
      </tbody>
    </table>
  </div>
  <div
    v-else-if="rows.length"
    class="divide-y divide-slate-100 border-t border-slate-100"
  >
    <button
      v-for="row in rows"
      :id="rowPrefix + row.request_id"
      :key="row.request_id"
      type="button"
      class="w-full cursor-pointer space-y-2.5 p-4 text-left hover:bg-brand-50/55"
      @click="emit('show', row)"
    >
      <div class="flex justify-between items-start gap-3">
        <span class="line-clamp-2 min-w-0 text-sm font-semibold font-mono [overflow-wrap:anywhere]">{{ row.model || '未解析模型' }}</span><span
          class="status-pill shrink-0"
          :class="requestResultClass(row)"
        >{{ requestResultLabel(row) }}</span>
      </div>
      <p class="text-xs text-slate-500 truncate">
        {{ protocolLabels[row.protocol || ''] || row.protocol || '—' }} · {{ row.is_stream ? '流式' : '非流式' }} · {{ row.account_name || row.account_id || '未调度' }}
      </p>
      <div class="flex flex-wrap justify-between gap-2 text-xs text-slate-500">
        <span>{{ new Date(row.started_at * 1000).toLocaleString() }}</span>
        <span>{{ duration(row.elapsed_ms) }} · {{ row.attempt_count }} 次尝试 · {{ row.total_tokens ?? '—' }} Token</span>
      </div>
      <div class="flex items-center justify-between gap-2 text-xs text-brand-700">
        <span class="font-mono">{{ shortId(row.request_id) }}</span>
        <span class="inline-flex items-center gap-1">查看<ChevronRight
          aria-hidden="true"
          class="size-3.5"
        /></span>
      </div>
    </button>
  </div>
  <div
    v-else
    class="flex flex-col items-center border-t border-slate-100 px-6 py-12 text-center"
  >
    <div class="mb-3 grid size-11 place-items-center rounded-xl bg-brand-50 text-brand-700">
      <ListChecks
        aria-hidden="true"
        class="size-5"
      />
    </div>
    <p class="text-sm font-semibold text-slate-800">
      {{ loading ? '正在加载请求记录…' : !sameFilters ? '尚未取得当前筛选的请求记录' : '当前筛选条件下暂无历史请求' }}
    </p>
    <p
      v-if="!loading && sameFilters"
      class="mt-1.5 text-xs leading-relaxed text-slate-600"
    >
      尝试调整筛选条件，或在新的调用结束后刷新。
    </p>
  </div>
</template>
