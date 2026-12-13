<script setup lang="ts">
import { ref, watch, onMounted, onUnmounted } from 'vue'
import { Archive, Search } from 'lucide-vue-next'
import LogConsoleHeader from '@/components/logs/LogConsoleHeader.vue'
import { operationsApi } from '@/api/operations.ts'
import Button from '@/components/ui/Button.vue'
import ArchiveNotice from '@/components/logs/ArchiveNotice.vue'
import LogRow from '@/components/logs/LogRow.vue'
import { usePageRefresh } from '@/composables/usePageRefresh.ts'
import { useArchivePager } from '@/components/logs/useArchivePager.ts'

const props = defineProps<{
  category: string
  requestId: string
  model: string
  accountId: string
  initialSearch?: string
  linkedSearchRevision: number
}>()
const search = ref(props.initialSearch || '')
const level = ref('INFO')
function archiveFilters() {
  return {
    search: search.value,
    request_id: props.requestId,
    category: props.category,
    model: props.model,
    account_id: props.accountId,
    level: level.value,
  }
}
const { displayed, loading, error, load, refresh, turn, clear, invalidate } = useArchivePager(
  archiveFilters(),
  (page, filters, signal) => operationsApi.logs(new URLSearchParams({ page: String(page), ...filters }), signal),
)
let scopeTimer: ReturnType<typeof setTimeout> | undefined
function cancelScopeQuery() {
  if (scopeTimer !== undefined) {
    clearTimeout(scopeTimer)
    scopeTimer = undefined
  }
}
function submitDraft() {
  // Submitting already reads the current scope; never sample the draft again later.
  cancelScopeQuery()
  return load(1, archiveFilters())
}
function filterByFp(fp: string) {
  search.value = fp
  void submitDraft()
}
usePageRefresh(() => {
  // The scope watcher already submitted these filters. Don't start a second read
  // or pick up later unsubmitted edits when the typing timer expires.
  cancelScopeQuery()
  return refresh()
})
onMounted(() => { void load() })
watch(
  [() => props.initialSearch, () => props.linkedSearchRevision,
    () => props.category, () => props.requestId, () => props.model, () => props.accountId],
  ([text, linked, ...scope], [oldText, oldLinked, ...previous]) => {
    // Archive search can be an unsubmitted local draft. Unrelated URL fields don't own it.
    if (text !== oldText || linked !== oldLinked) search.value = text ?? ''
    clear(archiveFilters())
    if (scopeTimer === undefined && scope.every((value, i) => value === previous[i])) {
      void load(1)
      return
    }
    cancelScopeQuery()
    scopeTimer = setTimeout(submitDraft, 300)
  },
)
onUnmounted(() => {
  cancelScopeQuery()
  invalidate()
})
</script>

<template>
  <div class="space-y-4">
    <form
      class="surface-card space-y-3 rounded-2xl p-4 sm:p-5"
      aria-labelledby="archive-search-title"
      @submit.prevent="submitDraft"
    >
      <div>
        <h2
          id="archive-search-title"
          class="text-sm font-semibold"
        >
          查询归档
        </h2>
        <p class="mt-1 text-xs leading-relaxed text-slate-600">
          若当前页的日志已被清理，查询会回到首页。
        </p>
      </div>
      <div class="flex flex-wrap items-end gap-3">
        <label class="field-label basis-full sm:flex-1 sm:basis-52">
          关键词
          <input
            v-model="search"
            type="search"
            aria-label="历史日志关键词"
            placeholder="搜索归档内容"
            class="field-input"
          >
        </label>
        <label class="field-label">
          最低级别
          <select
            v-model="level"
            aria-label="最低级别"
            class="field-input"
          >
            <option
              v-for="item in ['DEBUG', 'INFO', 'WARNING', 'ERROR']"
              :key="item"
            >
              {{ item }}
            </option>
          </select>
        </label>
        <Button
          type="submit"
          variant="primary"
          :loading="loading"
        >
          <Search
            aria-hidden="true"
            class="size-3.5"
          />
          查询归档
        </Button>
      </div>
    </form>
    <p
      v-if="error"
      role="alert"
      class="rounded-xl border border-rose-200 bg-rose-50 px-4 py-3 text-sm text-rose-800 [overflow-wrap:anywhere]"
    >
      {{ error }}
    </p>
    <ArchiveNotice :page="displayed" />
    <section
      class="min-w-0 rounded-2xl border border-slate-800 bg-[#11182a] text-slate-200 shadow-sm"
      aria-labelledby="archive-log-title"
    >
      <LogConsoleHeader
        id="archive-log-title"
        title="查询结果"
      >
        <span class="text-slate-400 tabular-nums">
          <strong class="text-slate-200">{{ displayed.total.toLocaleString() }}</strong> 条匹配
        </span>
      </LogConsoleHeader>
      <div
        class="min-h-64 max-h-[min(65vh,640px)] overflow-auto px-3 py-2 text-xs outline-offset-[-3px] sm:px-4"
        tabindex="0"
        role="region"
        aria-label="归档日志内容"
      >
        <!-- Archive rows are stateless slots: the API has no unique row ID. -->
        <div
          v-if="displayed.items.length"
          class="divide-y divide-slate-800 font-mono"
        >
          <LogRow
            v-for="(entry, index) in displayed.items"
            :key="index"
            :entry="entry"
            variant="archive"
            @filter-fp="filterByFp"
          />
        </div>
        <div
          v-else
          class="flex min-h-56 flex-col items-center justify-center gap-2 px-3 py-7 text-center"
        >
          <span class="mb-1 grid size-10 place-items-center rounded-xl border border-slate-700 bg-slate-800/80 text-brand-300">
            <Archive
              aria-hidden="true"
              class="size-5"
            />
          </span>
          <p class="text-sm font-semibold text-slate-200">
            <template v-if="loading">
              正在查询归档…
            </template>
            <template v-else-if="error">
              暂时无法读取归档
            </template>
            <template v-else>
              {{ displayed.partial ? '可读的归档中没有匹配日志' : '暂无历史日志' }}
            </template>
          </p>
          <p
            v-if="!loading && !error && !displayed.partial"
            class="max-w-md text-xs leading-relaxed text-slate-400"
          >
            尝试更换关键词或降低日志级别。
          </p>
        </div>
      </div>
      <div class="flex flex-wrap items-center justify-between gap-2 rounded-b-2xl border-t border-slate-700/70 bg-white/[0.03] p-3 text-xs text-slate-300 sm:px-4">
        <span class="tabular-nums">第 {{ displayed.page }} / {{ Math.max(1, Math.ceil(displayed.total / displayed.page_size)) }} 页</span>
        <div class="flex gap-2">
          <Button
            size="sm"
            :disabled="displayed.page <= 1 || loading"
            @click="turn(-1)"
          >
            上一页
          </Button>
          <Button
            size="sm"
            :disabled="displayed.page * displayed.page_size >= displayed.total || loading"
            @click="turn(1)"
          >
            下一页
          </Button>
        </div>
      </div>
    </section>
  </div>
</template>
