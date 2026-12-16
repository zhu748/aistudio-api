<script setup lang="ts">
import { computed, nextTick, ref, shallowRef, watch, onMounted, onUnmounted } from 'vue'
import { Archive, Search } from 'lucide-vue-next'
import LogConsoleHeader from '@/components/logs/LogConsoleHeader.vue'
import { operationsApi, type LogPage } from '@/api/operations.ts'
import Button from '@/components/ui/Button.vue'
import ArchiveNotice from '@/components/logs/ArchiveNotice.vue'
import LogRow from '@/components/logs/LogRow.vue'
import { useResultReveal } from '@/composables/useResultReveal.ts'
import { refreshSuperseded, usePageRefresh } from '@/composables/usePageRefresh.ts'
import { alignLog, firstVisibleLog, restoredTop } from '@/components/logs/logViewport.ts'
import { captureArchiveFocus, archiveFocusTarget } from '@/components/logs/archiveFocus.ts'
import { useArchivePager } from '@/components/logs/useArchivePager.ts'
import { unconfirmedArchive, type ArchivePosition, type ArchiveReading } from '@/components/logs/logReturn.ts'

type TabReading = ArchiveReading & { index: number }

const props = defineProps<{
  previous?: ArchivePosition
  takeHandoff?: () => {
    preview?: { page: LogPage; filters: Record<string, string> }
    reading?: TabReading
  } | undefined
  category: string
  requestId: string
  model: string
  accountId: string
  initialSearch?: string
  linkedSearchRevision: number
}>()
const needsQuery = ref(!!props.previous?.needsQuery)
const search = ref(props.previous?.draftSearch ?? props.initialSearch ?? '')
const level = ref(props.previous?.draftLevel ?? 'INFO')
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
const initial = archiveFilters()
if (props.previous) {
  initial.search = props.previous.search
  initial.level = props.previous.level
}
const { displayed, displayedFilters, ready, loading, error, load, refresh, turn, clear, invalidate, returnTarget } = useArchivePager(
  initial,
  (page, filters, signal) => operationsApi.logs(new URLSearchParams({ page: String(page), with_positions: '1', ...filters }), signal),
)
const panel = ref<HTMLElement>()
// An empty loading or error pane cannot describe where the reader left off.
const restoring = shallowRef(props.previous)
const restoringHeight = computed(() => error.value ? undefined : restoring.value?.height)
const pane = ref<HTMLElement>()
const controls = ref<HTMLElement>()
const rows = ref<HTMLElement>()
const draft = computed(() => search.value !== displayedFilters.value.search || level.value !== displayedFilters.value.level)
const turnError = ref(false)
const failure = computed(() => ready.value ? `${error.value}（仍显示上次读取的第 ${displayed.value.page} 页）` : error.value)
let pendingFocus: (() => boolean) | undefined

function returnFocus(request: string) {
  if (!request || !rows.value) return
  // Forward to the detail before Back has finished reading: the empty
  // placeholder has no focused link. Carry only a still-unclaimed point.
  if (restoring.value?.focus) {
    if (document.activeElement === document.body && pendingFocus?.()) return restoring.value.focus
    return
  }
  return captureArchiveFocus(rows.value, displayed.value, request)
}

// Blank slots are backups. Neither a malformed marker nor a repeated one
// identifies a row. Ignore the optional extension, not the page, on failure.
function positions(page: LogPage) {
  const marks = page.positions
  if (page.source !== 'archive' || page.partial || page.dropped || !Array.isArray(marks)
    || marks.length !== page.items.length || !marks.every(mark => typeof mark === 'string'
      && (!mark || (mark.length === 22 && /^[A-Za-z0-9_-]+$/.test(mark))))) return
  return marks
}

let previewReading: { page: LogPage; point: TabReading } | undefined
let pendingReading: { claim: () => boolean; entry: number; path: string; reading: ArchiveReading } | undefined
function reserveReading(reading: ArchiveReading, top?: number) {
  const entry = window.history.state?.position
  const path = window.history.state?.current
  if (Number.isSafeInteger(entry) && typeof path === 'string') {
    const claim = reserveReveal({ pane: pane.value, top: top === undefined ? window.scrollY : () => restoredTop(top) })
    pendingReading = { entry, path, reading, claim }
  }
}
function takeReading() {
  const pending = pendingReading
  pendingReading = undefined
  if (pending?.claim()) return pending
}

function tabReading(): TabReading | undefined {
  const box = pane.value
  if (!rows.value || !box?.scrollTop || loading.value || error.value) return
  const page = displayed.value
  const marks = positions(page)
  if (!marks || rows.value.children.length !== page.items.length) return
  const hit = firstVisibleLog(box, rows.value.children)
  const mark = hit && marks[hit.index]
  if (mark && marks.indexOf(mark) === marks.lastIndexOf(mark))
    return { mark, ...hit, pageSize: page.page_size }
}

function readingPosition() {
  // On a rapid Forward the router has already moved to another entry.
  // Preserve only an unclaimed mark for this outgoing history item.
  if (restoring.value) return takeReading() ? restoring.value.reading : undefined
  const hit = tabReading()
  if (hit) return { mark: hit.mark, offset: hit.offset, top: window.scrollY, pageSize: hit.pageSize }
}

// The live sibling omits request; an ordinary history departure passes ''.
// A request link has its own focus proof and never uses a reading mark.
function position(request?: string): ArchivePosition | undefined {
  if (needsQuery.value) return unconfirmedArchive(search.value, level.value)
  if (!panel.value || !pane.value) return
  const { page, filters: { search: applied, level: severity } } = returnTarget()
  return {
    focus: returnFocus(request ?? ''),
    reading: request === '' ? readingPosition() : undefined,
    page,
    top: restoring.value?.top ?? pane.value.scrollTop,
    height: restoring.value?.height ?? panel.value.offsetHeight,
    search: applied, level: severity, draftSearch: search.value, draftLevel: level.value,
  }
}

// Offer only an already checked, ordinary file page. Don't hold on to the
// response envelope, unknown fields, nested signature data or unbounded messages.
const previewFields = [
  'time', 'ts', 'ts_ms', 'level', 'name', 'category', 'message', 'request_id', 'model', 'account_id', 'stage', 'ring_seq',
]
let readAt = 0
function preview() {
  const { page, page_size, items, source, total, partial, dropped } = displayed.value
  if (loading.value || error.value || draft.value || source !== 'archive' || partial || dropped
    || !items.length || items.length > 100) return
  let remaining = 32 * 1024
  for (const row of items) {
    for (const key in row) {
      const value = row[key as keyof typeof row]
      if (!previewFields.includes(key) || (value != null && typeof value === 'object')) return
      remaining -= key.length + (typeof value === 'string' ? value.length : 1)
      if (remaining < 0) return
    }
  }
  return { page: { page, page_size, items, source, total }, filters: displayedFilters.value, readAt }
}
defineExpose({ position, preview, tabReading })

// A reused row slot must never silently retarget a focused request link.
watch(displayed, (page, previous) => {
  readAt = Date.now()
  turnError.value = false
  if (page.items === previous.items) return
  const link = pane.value?.querySelector<HTMLAnchorElement>('a:focus')
  if (!link) return
  const href = link.href
  void nextTick(() => {
    if (link.matches(':focus') && href !== link.href) pane.value?.focus({ preventScroll: true })
  })
})
watch([displayed, displayedFilters], ([page, filters], [previous, old]) => {
  // A failed read leaves displayed untouched. Apply once on success, even
  // after a manual retry; an empty or corrected page also consumes the offset.
  const saved = restoring.value
  restoring.value = undefined
  const preview = previewReading
  previewReading = undefined
  if (!pane.value) return
  if (preview?.page === page) {
    // The preview contains these exact rows, but the viewport may have
    // changed. Its index is never used against a fresh response.
    const { point } = preview
    const row = rows.value?.children[point.index]
    if (row) {
      alignLog(pane.value, row, point.offset)
      // Start watching for user input *after* positioning the preview.
      reserveReading(point)
      return
    }
  }
  const pending = takeReading()
  const reading = pending && pending.entry === window.history.state?.position
    && pending.path === window.history.state?.current && pending.reading
  if (saved?.reading && saved.page === page.page && pane.value.scrollTop) return
  if (reading && props.previous?.page === page.page && page.page_size === reading.pageSize
    && rows.value?.children.length === page.items.length) {
    const marks = positions(page)
    const index = marks?.indexOf(reading.mark)
    if (index !== undefined && index >= 0 && index === marks?.lastIndexOf(reading.mark)) {
      alignLog(pane.value, rows.value.children[index]!, reading.offset)
      return
    }
  }
  if (saved?.page === page.page && page.items.length) pane.value.scrollTop = saved.top
  else if (page.page !== previous.page || filters.search !== old.search || filters.level !== old.level)
    pane.value.scrollTop = 0
}, { flush: 'post' })

const reserveReveal = useResultReveal(displayed)
function revealResults() {
  pane.value?.focus({ preventScroll: true })
  pane.value?.scrollIntoView({ block: 'start' })
}

async function turnPage(delta: -1 | 1) {
  const page = displayed.value.page
  controls.value?.focus({ preventScroll: true })
  // Moving an old query error now would scroll the page and cancel this turn.
  if (!error.value) turnError.value = true
  const claim = reserveReveal({ pane: pane.value })
  const ok = await turn(delta)
  if (!claim() || !controls.value?.matches(':focus')) return
  if (ok && page !== displayed.value.page) revealResults()
  // A wrapped error can push the still-focused pager below the viewport.
  else if (!ok && error.value) {
    turnError.value = true
    await nextTick()
    controls.value?.scrollIntoView({ block: 'nearest' })
  }
}

async function submitForm(event: SubmitEvent) {
  const form = event.currentTarget as HTMLFormElement
  // Loading disables the submit button. Preserve a stable focus owner but
  // don't blur a still-active search input when Enter submits the form.
  if (document.activeElement === event.submitter || document.activeElement === document.body)
    form.focus({ preventScroll: true })
  const owner = document.activeElement
  const claim = reserveReveal({ pane: pane.value })
  const ok = await submitDraft()
  if (claim() && ok && !draft.value && owner === document.activeElement && form.contains(owner)) revealResults()
}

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
  takeReading()
  restoring.value = undefined
  turnError.value = false
  needsQuery.value = false
  return load(1, archiveFilters())
}
function filterByFp(fp: string) {
  search.value = fp
  void submitDraft()
}
usePageRefresh(() => {
  if (needsQuery.value) return refreshSuperseded
  // The scope watcher already submitted these filters. Don't start a second read
  // or pick up later unsubmitted edits when the typing timer expires.
  cancelScopeQuery()
  return refresh()
})
onMounted(async () => {
  if (needsQuery.value) return
  const saved = props.previous?.focus
  const { preview: last, reading: tab } = props.takeHandoff?.() ?? {}
  const reading = props.previous?.reading
  if (!saved && last && !draft.value && last.page.page === props.previous?.page
    && Object.entries(initial).every(([key, value]) => last.filters[key] === value)) {
    if (tab?.pageSize === last.page.page_size) previewReading = { page: last.page, point: tab }
    displayed.value = last.page
  } else if (!saved && !last && reading) reserveReading(reading, reading.top)
  else if (!saved && !last && tab) reserveReading(tab)
  pendingFocus = saved && reserveReveal({ top: saved.top })
  const entry = saved && window.history.state?.position
  const ok = await load(props.previous?.page)
  // A manual retry keeps the old pixel fallback, not an unclaimed mark.
  takeReading()
  const claim = pendingFocus
  pendingFocus = undefined
  if (!claim || !saved) return
  const page = displayed.value
  const inner = pane.value?.scrollTop
  // The first successful response restores the inner offset in the post
  // watcher above. A later retry or refresh cannot claim this focus.
  const target = ok && page.page === props.previous?.page && rows.value
    ? await archiveFocusTarget(saved, rows.value, page) : undefined
  if (!claim() || !target || displayed.value !== page || loading.value ||
    window.history.state?.position !== entry || document.activeElement !== document.body ||
    window.scrollY !== saved.top || pane.value?.scrollTop !== inner) return
  const hit = document.elementFromPoint(saved.x, saved.y)
  if (target.contains(hit)) target.focus({ preventScroll: true })
})
watch(
  [() => props.initialSearch, () => props.linkedSearchRevision,
    () => props.category, () => props.requestId, () => props.model, () => props.accountId],
  ([text, linked, ...scope], [oldText, oldLinked, ...previous]) => {
    // Archive search can be an unsubmitted local draft. Unrelated URL fields don't own it.
    if (text !== oldText || linked !== oldLinked) search.value = text ?? ''
    if (needsQuery.value) return
    takeReading()
    restoring.value = undefined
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
  <div
    ref="panel"
    class="space-y-4"
    :style="{ minHeight: restoringHeight ? restoringHeight + 'px' : undefined }"
  >
    <form
      class="surface-card space-y-3 rounded-2xl p-4 sm:p-5"
      aria-labelledby="archive-search-title"
      tabindex="-1"
      @submit.prevent="submitForm"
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
      v-if="error && !turnError"
      role="alert"
      class="rounded-xl border border-rose-200 bg-rose-50 px-4 py-3 text-sm text-rose-800 [overflow-wrap:anywhere]"
    >
      {{ failure }}
    </p>
    <ArchiveNotice :page="displayed" />
    <p
      v-if="needsQuery"
      role="status"
      class="rounded-xl border border-amber-200 bg-amber-50 px-4 py-3 text-sm text-amber-900"
    >
      未能恢复上次归档筛选。请核对条件，再点击“查询归档”。
    </p>
    <section
      v-else
      class="min-w-0 rounded-2xl border border-slate-800 bg-[#11182a] text-slate-200 shadow-sm"
      aria-labelledby="archive-log-title"
    >
      <LogConsoleHeader
        id="archive-log-title"
        :title="(loading || error) && ready ? '上次查询结果' : '查询结果'"
      >
        <span
          v-if="loading && ready"
          role="status"
        >刷新中</span>
        <span
          v-if="draft"
          class="text-amber-300"
          role="status"
        >筛选尚未应用</span>
        <span
          v-if="ready"
          class="text-slate-400 tabular-nums"
        >
          <strong class="text-slate-200">{{ displayed.total.toLocaleString() }}</strong> 条匹配
        </span>
      </LogConsoleHeader>
      <div
        ref="pane"
        class="min-h-64 max-h-[min(65vh,640px)] scroll-mt-36 overflow-auto px-3 py-2 text-xs outline-offset-[-3px] sm:px-4"
        tabindex="0"
        role="region"
        aria-label="归档日志内容"
        :aria-busy="loading"
      >
        <!-- Marks are optional reading hints, not persistent row keys. -->
        <div
          ref="rows"
          v-memo="[displayed.items]"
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
          v-if="!displayed.items.length"
          class="flex min-h-56 flex-col items-center justify-center gap-2 px-3 py-7 text-center"
        >
          <span class="mb-1 grid size-10 place-items-center rounded-xl border border-slate-700 bg-slate-800/80 text-brand-300">
            <Archive
              aria-hidden="true"
              class="size-5"
            />
          </span>
          <p class="text-sm font-semibold text-slate-200">
            <template v-if="loading || (!ready && !error)">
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
            v-if="ready && !loading && !error && !displayed.partial"
            class="max-w-md text-xs leading-relaxed text-slate-400"
          >
            尝试更换关键词或降低日志级别。
          </p>
        </div>
      </div>
      <p
        v-if="error && turnError"
        role="alert"
        class="px-4 pt-2 text-sm text-rose-300 [overflow-wrap:anywhere]"
      >
        {{ failure }}
      </p>
      <div
        v-if="ready"
        ref="controls"
        tabindex="-1"
        role="group"
        aria-label="归档日志翻页"
        class="flex flex-wrap items-center justify-between gap-2 rounded-b-2xl border-t border-slate-700/70 bg-white/[0.03] p-3 text-xs text-slate-300 sm:px-4"
      >
        <span class="tabular-nums">第 {{ displayed.page }} / {{ Math.max(1, Math.ceil(displayed.total / displayed.page_size)) }} 页</span>
        <div class="flex gap-2">
          <Button
            size="sm"
            :disabled="displayed.page <= 1 || loading"
            @click="turnPage(-1)"
          >
            上一页
          </Button>
          <Button
            size="sm"
            :disabled="displayed.page * displayed.page_size >= displayed.total || loading"
            @click="turnPage(1)"
          >
            下一页
          </Button>
        </div>
      </div>
    </section>
  </div>
</template>
