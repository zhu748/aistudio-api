<script setup lang="ts">
import { ref, watch, onMounted, onUnmounted } from 'vue'
import { operationsApi } from '@/api/operations.ts'
import Button from '@/components/ui/Button.vue'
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
    request_id: props.requestId.trim(),
    category: props.category,
    model: props.model.trim(),
    account_id: props.accountId.trim(),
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
  <div class="space-y-3">
    <form
      class="flex flex-wrap gap-2 bg-white border border-slate-200 rounded-xl p-4"
      @submit.prevent="submitDraft"
    >
      <input
        v-model="search"
        aria-label="历史日志关键词"
        placeholder="历史日志关键词"
        class="flex-1 border border-slate-200 rounded-lg p-2 text-xs"
      ><select
        v-model="level"
        aria-label="最低级别"
        class="border border-slate-200 rounded-lg p-2 text-xs"
      >
        <option
          v-for="item in ['DEBUG', 'INFO', 'WARNING', 'ERROR']"
          :key="item"
        >
          {{ item }}
        </option>
      </select><Button
        type="submit"
        :loading="loading"
      >
        查询归档
      </Button>
    </form>
    <p class="text-xs text-slate-500">
      归档随服务重启保留，最多保留 6 个 5MB 日志文件。若当前页已滚出归档，会回到首页。当前匹配 {{ displayed.total }} 条。
    </p>
    <p
      v-if="error"
      role="alert"
      class="text-rose-600 text-sm"
    >
      {{ error }}
    </p>
    <div
      class="bg-slate-950 text-slate-200 rounded-xl p-4 max-h-[65vh] min-h-80 overflow-auto text-xs font-mono"
    >
      <!-- Archive rows are stateless slots: the API has no unique row ID. -->
      <LogRow
        v-for="(entry, index) in displayed.items"
        :key="index"
        :entry="entry"
        variant="archive"
        @filter-fp="filterByFp"
      />
      <p
        v-if="!displayed.items.length"
        class="text-slate-500 py-12 text-center"
      >
        暂无历史日志
      </p>
    </div>
    <div class="flex items-center justify-between text-xs text-slate-500">
      <span>第 {{ displayed.page }} / {{ Math.max(1, Math.ceil(displayed.total / 100)) }} 页</span>
      <div class="flex gap-2">
        <Button
          :disabled="displayed.page <= 1 || loading"
          @click="turn(-1)"
        >
          上一页
        </Button><Button
          :disabled="displayed.page * 100 >= displayed.total || loading"
          @click="turn(1)"
        >
          下一页
        </Button>
      </div>
    </div>
  </div>
</template>
