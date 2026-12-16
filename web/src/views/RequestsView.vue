<script setup lang="ts">
import { computed, nextTick, onBeforeUnmount, onMounted, onUnmounted, reactive, ref, shallowRef, useId, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Activity, ChevronRight, Download, Ellipsis, RefreshCw, Search, Trash2, Pause, Play, SlidersHorizontal } from 'lucide-vue-next'
import { getTokenGeneration } from '@/api/client.ts'
import { operationsApi, type RequestSummary } from '@/api/operations.ts'
import RequestHistoryResults from '@/components/logs/RequestHistoryResults.vue'
import RequestDetail from '@/components/RequestDetail.vue'
import Button from '@/components/ui/Button.vue'
import { usePolling } from '@/composables/usePolling.ts'
import { useResultReveal } from '@/composables/useResultReveal.ts'
import { refreshSuperseded, usePageRefresh } from '@/composables/usePageRefresh.ts'
import { useConfirm } from '@/composables/useConfirm.ts'
import { useToastStore } from '@/stores/toast.ts'
import { useHistoryExport } from '@/stores/historyExport.ts'
import { useSystemStore } from '@/stores/system.ts'
import {
  duration,
  focusRequestButton,
  resultLabels,
  protocolLabels,
  stageLabels,
} from '@/utils/requests.ts'
import { historyNumber, historyPage, historyTimeBound, historyWindow, invalidLocalTime, localHistoryMinute } from '@/utils/requestTimeBounds.ts'
import { lastQueryValue } from '@/utils/operationalQuery.ts'
import { errorMessage } from '@/utils/errors.ts'
import { emptyFilters, type LogPosition, type RequestOpener, useRequestReturn } from '@/composables/requestReturn.ts'
import { historyEntry } from '@/composables/historyEntry.ts'
import { topModal } from '@/composables/modalScroll.ts'
import { restoreScroll } from '@/composables/scrollReturn.ts'
import { historyPollMs, isEmptyHistoryPage, useRequestHistorySnapshot, type RequestHistoryRow } from '@/composables/requestHistorySnapshot.ts'
import { useReadOwner } from '@/composables/useReadOwner.ts'
import { requestListPageSize, useRequestListPager } from './useRequestListPager.ts'

const route = useRoute()
const router = useRouter()
const toast = useToastStore()
const systemStore = useSystemStore()
const { confirm } = useConfirm('visit')
// An empty response is a settled layout; before the first response it isn't.
const active = shallowRef<RequestSummary[]>()
const activeSection = ref<HTMLElement>()
const activePrefix = `${useId()}-active-`
const loading = ref(false)
const historyExport = useHistoryExport()
const filtersForm = ref<HTMLFormElement>()
const error = ref('')
const activeError = ref('')
const autoRefresh = ref(true)
const advanced = ref(false)
const updatedAt = ref('')
const showingSnapshot = ref(false)
const snapshot = useRequestHistorySnapshot()
// Immutable snapshots: only a new response or a clear should rebuild the three datalists.
type RequestOptions = Awaited<ReturnType<typeof operationsApi.options>>
const options = shallowRef<RequestOptions | null>(null)
const optionsFailed = ref(false)
const needsReview = ref(false)
let reviewedScope: string | undefined
const filters = ref({ ...emptyFilters })
// Display equivalent deep links as checked without rewriting them on unrelated edits.
const retryOnly = computed({
  get: () => historyBoolean(filters.value.retried) === true,
  set: (enabled: boolean) => { filters.value.retried = enabled ? 'true' : undefined },
})
// Match parameterBool in the gateway: no trimming, and invalid is not false.
function historyBoolean(raw?: string): boolean | null {
  switch (raw?.toLowerCase()) {
    case '1': case 'true': case 'yes': case 'on': case 'y': case 't': return true
    case undefined:
    case '0': case 'false': case 'no': case 'off': case 'n': case 'f': return false
    default: return null
  }
}
const slowThreshold = 30_000
const slowOnly = computed({
  get: () => historyNumber(filters.value.min_elapsed_ms) === slowThreshold,
  set: (enabled: boolean) => { filters.value.min_elapsed_ms = enabled ? String(slowThreshold) : undefined },
})
const filterKeys = Object.keys(filters.value) as (keyof typeof filters.value)[]
const appliedFilters = computed(() => {
  const result: Record<string, string> = {}
  for (const key of filterKeys) {
    const value = lastQueryValue(route.query[key])
    if (value === undefined) continue
    // Empty text is a no-op. Empty numeric and boolean filters must reach validation.
    if (value || key === 'since' || key === 'until' || key === 'min_elapsed_ms' || key === 'retried')
      result[key] = value
  }
  return result
})
// A zone change may alter the projection of an instant. Keep edited fields as drafts.
const shownMinutes = reactive({ since: '', until: '' })
function syncTimeFields(replaceDrafts: boolean) {
  for (const key of ['since', 'until'] as const) {
    if (!replaceDrafts && filters.value[key] !== shownMinutes[key]) continue
    const raw = appliedFilters.value[key]
    shownMinutes[key] = raw ? localHistoryMinute(raw) : ''
    filters.value[key] = shownMinutes[key]
  }
}
const appliedFilterCount = computed(() => Object.keys(appliedFilters.value).length)
const rawPage = computed(() => lastQueryValue(route.query.page) ?? '1')
const submitted = computed(() => ({
  page: historyPage(rawPage.value),
  scope: JSON.stringify(appliedFilters.value),
}))
const { displayed, pages, sameFilters, accept, target, turn, loadRoute } = useRequestListPager<RequestHistoryRow>(
  () => submitted.value,
  (page) => router.replace({ query: { ...route.query, page: String(page) } }),
  load,
)
const previous = snapshot.restore(submitted.value, systemStore.historyGeneration)
if (previous) {
  displayed.value = previous.page
  updatedAt.value = new Date(previous.readAt).toLocaleTimeString()
  showingSnapshot.value = true
}
const rows = computed(() => displayed.value?.items ?? [])
const total = computed(() => displayed.value?.total ?? 0)
// Keep a settled empty page in place only while rechecking that exact query.
const confirmedEmpty = computed(() => !!displayed.value && isEmptyHistoryPage(displayed.value) && showingPage())
const previousResult = computed(() => !!displayed.value && (showingSnapshot.value || !!error.value || !showingPage()))
const selectedId = computed(() => (typeof route.query.request_id === 'string' ? route.query.request_id : ''))
const selectedTab = computed({
  get: () => typeof route.query.tab === 'string' ? route.query.tab : '',
  set: (tab: string) => {
    const query = { ...route.query }
    if (tab === 'overview') delete query.tab
    else query.tab = tab
    void router.replace({ query })
  },
})
const historyReads = useReadOwner()
let historyReadVersion = 0
const optionReads = useReadOwner()
const activeReads = useReadOwner()
let pendingActive: { result: Promise<boolean>; finished: Set<string> } | undefined

// Validate the whole list before its IDs can retire live buttons or replace
// a snapshot. Check only fields used by the corresponding list.
const optionalText = (value?: string | null) => value == null || typeof value === 'string'
function validRows(items: RequestSummary[], list: 'active' | 'history') {
  if (!items.length) return true
  const ids = new Set<string>()
  for (const row of items) {
    if (typeof row?.request_id !== 'string' || !row.request_id || ids.has(row.request_id)
      || !Number.isFinite(row.started_at) || !Number.isSafeInteger(row.attempt_count) || row.attempt_count < 0
      || (row.elapsed_ms != null && !Number.isFinite(row.elapsed_ms))
      || typeof row.account_id !== 'string' || typeof row.model !== 'string'
      || !optionalText(row.account_name) || !optionalText(row.protocol)) return false
    if (list === 'active') {
      if (row.result !== 'running' || typeof row.key_id !== 'string'
        || !optionalText(row.requested_model) || !optionalText(row.stage)) return false
    } else if (typeof row.result !== 'string' || row.result === 'running'
      || typeof row.is_stream !== 'boolean' || !Number.isInteger(row.status_code)
      || !optionalText(row.delivery_state) || (row.first_byte_ms != null && !Number.isFinite(row.first_byte_ms))
      || (row.total_tokens != null && typeof row.total_tokens === 'object')) return false
    ids.add(row.request_id)
  }
  return true
}

function validActive(response: Awaited<ReturnType<typeof operationsApi.active>>) {
  return Array.isArray(response?.items) && response.total === response.items.length && validRows(response.items, 'active')
}

function validHistory(response: Awaited<ReturnType<typeof operationsApi.requests>>, page: number) {
  if (!Array.isArray(response?.items) || response.page !== page || !Number.isInteger(page) || page < 1
    || response.page_size !== requestListPageSize || !Number.isSafeInteger(response.total) || response.total < 0) return false
  // Summary rows and count share one SQLite snapshot. An out-of-range
  // page (even a very large deep link) must be empty before correction.
  const remaining = response.total - (page - 1) * requestListPageSize
  return response.items.length === Math.max(0, Math.min(requestListPageSize, remaining)) && validRows(response.items, 'history')
}

// An unrelated history page should not invalidate the filtered live list.
function unfinished(items: RequestSummary[], finished: Set<string>) {
  if (!finished.size || !items.some(row => finished.has(row.request_id))) return items
  return items.filter(row => !finished.has(row.request_id))
}

// 两份快照可能跨过同一请求的完成点。已完成的 ID 不再显示为执行中；
// 慢查询跨页复用时，只保留这次读取期间见过的 ID，读取结束即释放。
watch(rows, items => {
  if (!items.length || (!pendingActive && !active.value?.length)) return
  const finished = pendingActive?.finished ?? new Set<string>()
  for (const row of items) finished.add(row.request_id)
  if (active.value?.length) active.value = unfinished(active.value, finished)
}, { flush: 'sync' })

// Active rows are filtered locally, so changing the history URL does not require another GET.
async function readActive(): Promise<boolean> {
  if (pendingActive) return pendingActive.result
  const signal = activeReads.begin()
  if (!signal) return false
  const finished = new Set(rows.value.map(row => row.request_id))
  const current = () => activeReads.owns(signal) && viewSession === getTokenGeneration()
  const result = operationsApi.active(signal)
    .then(response => {
      if (!current()) return false
      if (!validActive(response)) {
        activeError.value = '请求列表不完整，请刷新重试'
        return false
      }
      active.value = unfinished(response.items, finished)
      activeError.value = ''
      return true
    }, err => {
      if (current()) activeError.value = errorMessage(err, '执行状态加载失败')
      return false
    })
    .finally(() => {
      if (activeReads.owns(signal)) pendingActive = undefined
      activeReads.finish(signal)
    })
  pendingActive = { result, finished }
  return result
}

function params() {
  return new URLSearchParams({
    page: rawPage.value, page_size: String(requestListPageSize), ...appliedFilters.value,
  })
}
// 这个信号只决定是否反馈本次刷新，不取消共享数据的独立读取。
const currentRefresh = shallowRef<AbortController>()
const refreshing = computed(() => loading.value || !!currentRefresh.value)
function abandonRefresh() {
  currentRefresh.value?.abort()
  currentRefresh.value = undefined
}

async function load(feedback?: AbortSignal): Promise<boolean> {
  if (feedback?.aborted) return false
  if (feedback !== currentRefresh.value?.signal) abandonRefresh()
  const [historyOk, activeOk] = await Promise.all([readHistory(feedback), readActive()])
  return historyOk && activeOk
}

const historySection = ref<HTMLElement>()
const pageControls = ref<HTMLElement>()
// If retention removes the focused target, defer native disabling until
// blur. The direction is already inert via aria-disabled and turnPage.
const directions = [-1, 1] as const
const focusedDirection = ref<-1 | 1>()
const reserveReveal = useResultReveal(displayed)
let pendingTurn: { page: number; claim: () => boolean } | undefined
function finishTurn() {
  const owner = pendingTurn
  pendingTurn = undefined
  return owner?.claim() ? owner.page : undefined
}
async function turnPage(delta: -1 | 1) {
  if (loading.value || !displayed.value || target(delta) === null) return
  // An explicit turn can make the clicked direction unavailable. Keep a
  // stable focus owner unless the reader moves to a filter or dialog.
  pageControls.value?.focus({ preventScroll: true })
  const owner = { page: displayed.value.page, claim: reserveReveal({ controls: pageControls.value }) }
  pendingTurn = owner
  try {
    return await turn(delta)
  } finally {
    // A cancelled navigation need not start a read or notify the watcher.
    if (pendingTurn === owner && !loading.value) finishTurn()
  }
}

// A correction can take more than one GET. Wait for the actual page and DOM.
watch(loading, busy => {
  if (busy || !pendingTurn) return
  const from = finishTurn()
  if (from !== undefined && displayed.value && displayed.value.page !== from
    && !selectedId.value && pageControls.value?.matches(':focus')) {
    historySection.value?.focus({ preventScroll: true })
    historySection.value?.scrollIntoView({ block: 'start' })
  }
}, { flush: 'post' })

async function readHistory(feedback?: AbortSignal) {
  const signal = historyReads.begin()
  if (!signal) return false
  historyReadVersion++
  const keepRow = reserveFocusedRow()
  const session = getTokenGeneration()
  const generation = systemStore.historyGeneration
  const isLatest = () => historyReads.owns(signal) && getTokenGeneration() === session && systemStore.historyGeneration === generation
  const { scope, page } = submitted.value
  loading.value = true
  try {
    const startedAt = Date.now()
    const response = await operationsApi.requests(params(), signal)
    if (!isLatest()) return false
    if (!validHistory(response, page)) {
      error.value = '请求历史数据不完整'
      return false
    }
    // Commit the list, timestamp and loading state in one render. Even an
    // empty result grows when its loading hint changes. Only corrections wait.
    const accepted = accept(response, scope, feedback)
    const ok = typeof accepted === 'boolean' ? accepted : await accepted
    if (ok && isLatest()) {
      error.value = ''
      const readAt = Date.now()
      syncTimeFields(false)
      if (scope === reviewedScope) {
        needsReview.value = false
        reviewedScope = undefined
      }
      updatedAt.value = new Date(readAt).toLocaleTimeString()
      showingSnapshot.value = false
      if (displayed.value) snapshot.remember(displayed.value, generation, readAt, startedAt)
    }
    return ok
  } catch (err) {
    if (isLatest()) error.value = errorMessage(err, '请求历史加载失败')
    return false
  } finally {
    // The separate active read still contributes to refresh feedback, but
    // shouldn't prevent a page turn after the history response is usable.
    if (historyReads.owns(signal)) {
      historyReads.finish(signal)
      loading.value = false
    }
    keepRow?.()
  }
}

function submittedText(draft: string, raw?: string) {
  return draft === raw ? raw : draft.trim()
}

// Compare with the projection shown to the user. Do not reinterpret the
// minute in a new time zone or discard the precision of a deep link.
const hasDraft = computed(() => filterKeys.some(key => {
  const raw = appliedFilters.value[key]
  if (key === 'since' || key === 'until') return filters.value[key] !== shownMinutes[key]
  if (key === 'retried' || key === 'min_elapsed_ms') return filters.value[key] !== raw
  return submittedText(filters.value[key], raw) !== (raw ?? '')
}))

// Native validation runs before submit, even inside the collapsed panel.
// Keep the partial edit and direct a single correction to the first invalid field.
function revealInvalidTime(event?: Event) {
  const input = filtersForm.value?.querySelector<HTMLInputElement>(':invalid')
  if (!input || (event && input !== event.currentTarget)) return false
  advanced.value = true
  const label = input.name === 'since' ? '开始' : '结束'
  toast.error(input.validity.badInput ? `请补全或清除${label}时间后再查询` : input.validationMessage)
  void nextTick(() => input.focus())
  return true
}

async function apply() {
  const query: Record<string, string> = {}
  for (const key of filterKeys) {
    if (key === 'retried' || key === 'min_elapsed_ms') {
      const raw = filters.value[key]
      if (raw !== undefined) query[key] = raw
      continue
    }
    const draft = filters.value[key]
    const raw = appliedFilters.value[key]
    if (key === 'since' || key === 'until') {
      const value = historyTimeBound(draft, raw, shownMinutes[key])
      if (value === null) {
        advanced.value = true
        toast.error(invalidLocalTime(key === 'since'))
        return
      }
      if (value || raw === '') query[key] = value
    } else {
      const text = submittedText(draft, raw)
      if (text) query[key] = text
    }
  }
  const { since, until } = historyWindow(query)
  if (until >= 0 && since > until) {
    toast.error('开始时间不能晚于结束时间')
    return
  }
  await submit(query)
}
function reset() {
  filters.value = { ...emptyFilters }
  return submit({})
}
async function submit(query: Record<string, string>) {
  // Normalizing duplicate parameters can change the URL without changing
  // either watched value. A deliberate resubmission still retries the read.
  const { scope } = submitted.value
  const page = rawPage.value
  // As with appliedFilters, the query follows filterKeys order. Only a
  // successful read of a deliberately reviewed scope can lift this block.
  if (needsReview.value) reviewedScope = JSON.stringify(query)
  await router.replace({ path: '/requests', query })
  if (submitted.value.scope === scope && rawPage.value === page) await load()
}
const historyResults = ref<InstanceType<typeof RequestHistoryResults>>()
const formEntry = ref<number>()
// Only an in-view click has a DOM opener. A traversal can reuse a still-
// focused button from another entry, even a different row in the same list.
const openedHere = ref<number>()
const detailFocusOwner = computed(() => selectedId.value ? openedHere.value : formEntry.value)
let openedFromActive = false
// Only after Modal checks the owner and tries the exact button. A poll
// may have removed its entire section or moved its ID to a different list.
function focusDetailSection() {
  const section = openedFromActive && activeSection.value || historySection.value
  section?.focus({ preventScroll: true })
}
let opener: RequestOpener | undefined
let restoredOpener: RequestOpener | undefined
function showingPage(requested = submitted.value) {
  const list = displayed.value
  return list?.scope === requested.scope && list.page === requested.page
}
function showDetail(row: Pick<RequestHistoryRow, 'request_id'>, fromHistory = false) {
  openedHere.value = formEntry.value
  openedFromActive = !fromHistory
  opener = fromHistory && !showingPage() ? undefined : { id: row.request_id, active: !fromHistory }
  const query = { ...route.query }
  query.request_id = row.request_id
  delete query.tab
  void router.replace({ query })
}
function closeDetail() {
  opener = undefined
  const query = { ...route.query }
  delete query.request_id
  delete query.tab
  void router.replace({ query })
}
// Pagination does not affect the export: it includes every matching page,
// subject to server limits. Never silently use a different filter set.
const exportHint = computed(() => {
  if (historyExport.pending) return '正按导出时的条件下载，切页不中断。'
  if (needsReview.value) return '部分筛选未能恢复，请核对后查询或重置，再导出。'
  if (hasDraft.value) return '筛选条件已修改，请先查询再导出。'
  if (!sameFilters.value) return loading.value ? '正在查询，结果返回后可导出。' : '请重新查询，成功后再导出。'
  return ''
})

function exportRows() {
  // Even an empty model can hide a partial native time.
  if (exportHint.value || revealInvalidTime()) return
  return historyExport.start(params())
}

async function clear() {
  const session = getTokenGeneration()
  if (!(await confirm('清空全部请求历史和对应统计？这会删除筛选范围外和等待交付的记录，保留执行中的调用。此操作无法恢复。'))) return
  if (session !== getTokenGeneration()) return
  try {
    const cleared = await systemStore.clearRequestHistory()
    if (cleared && session === getTokenGeneration()) toast.success('已清空请求历史')
  } catch (err) {
    if (session === getTokenGeneration()) toast.error(errorMessage(err, '清空失败'))
  }
}

watch(() => systemStore.historyGeneration, () => {
  // A call listed by the outstanding active GET may have finished
  // before the DELETE. Only a fresh read can tell which ones survived.
  opener = restoredOpener = undefined
  activeReads.cancel()
  pendingActive = undefined
  // Don't fall back to deleted data if the next GET fails.
  displayed.value = null
  showingSnapshot.value = false
  updatedAt.value = ''
  if (options.value) options.value = { ...options.value, models: [], keys: [] }
  void refresh()
})
const visibleActive = computed(() => {
  // The active snapshot is immutable. No work (or new array) is needed
  // for an empty feed or for the common unfiltered view.
  const items = active.value ?? []
  if (!items.length || !appliedFilterCount.value) return items
  const f = appliedFilters.value
  if (f.result) return []
  const { since, until } = historyWindow(f)
  const minElapsed = historyNumber(f.min_elapsed_ms ?? '0')
  const retried = historyBoolean(f.retried)
  if (!(since >= 0 && until >= 0 && minElapsed >= 0) || retried === null) return []
  // Like query.text, stop at the 257th Unicode code point (including newlines).
  if (f.search && /^.{257}/su.test(f.search)) return []

  const model = f.model === '__unknown__' ? '' : f.model?.replace(/^models\//, '')
  const account = f.account_id === '__unassigned__' ? '' : f.account_id
  const key = f.key_id === '__anonymous__' ? '' : f.key_id
  const term = f.search?.toLowerCase()
  return items.filter(row => {
    if (model !== undefined && (row.model || row.requested_model || '').replace(/^models\//, '') !== model) return false
    if (account !== undefined && row.account_id !== account) return false
    if (key !== undefined && row.key_id !== key) return false
    if (f.protocol && row.protocol !== f.protocol) return false
    if (row.started_at < since || row.started_at > until) return false
    if (retried && row.attempt_count < 2) return false
    if (minElapsed > 0 && (row.elapsed_ms ?? 0) < minElapsed) return false
    // History searches individual columns, never across two adjacent fields.
    return !term || row.request_id.toLowerCase().includes(term) || row.model?.toLowerCase().includes(term)
      || row.account_id?.toLowerCase().includes(term) || row.account_name?.toLowerCase().includes(term)
      || row.key_id?.toLowerCase().includes(term)
  })
})
function activeReady() {
  if (selectedId.value) return true // never add a delayed scroll behind a dialog
  if (activeError.value || (!loading.value && error.value)) return false
  if (active.value) return true
}
const detail = ref<InstanceType<typeof RequestDetail>>()
// A failed or unfinished recheck must not endorse the previous page.
onBeforeUnmount(() => {
  snapshot.confirmRecent(systemStore.historyGeneration,
    loading.value || error.value || showingSnapshot.value ? undefined : detail.value?.matchesRecent)
})
const logVisit = shallowRef<LogPosition>()
const enterRequest = useRequestReturn(() => {
  // A partial date cannot survive a remount. Keep its applied bound for
  // review instead of treating an empty native value as an explicit clear.
  const draft = { ...filters.value }
  const invalid = filtersForm.value?.querySelectorAll<HTMLInputElement>(':invalid') ?? []
  for (const { name } of invalid) {
    if ((name === 'since' || name === 'until') && !draft[name]) draft[name] = shownMinutes[name]
  }
  return {
    logs: detail.value?.logPosition(),
    filters: draft, shownMinutes: { ...shownMinutes },
    advanced: advanced.value, autoRefresh: autoRefresh.value,
    opener,
    needsReview: needsReview.value || invalid.length > 0,
  }
}, () => systemStore.historyGeneration, {
  hasActive: () => !!activeSection.value,
  activeReady,
  historyTop: () => historySection.value?.getBoundingClientRect().top,
  historyRows: () => {
    const prefix = historyResults.value?.rowPrefix
    const section = historySection.value
    if (!prefix || !section || !rows.value.length) return
    const edge = document.querySelector('header.sticky')?.getBoundingClientRect().bottom ?? 0
    if (edge >= window.innerHeight) return
    return {
      rows: rows.value,
      edge,
      box(id) {
        const button = document.getElementById(prefix + id)
        if (button && section.contains(button)) return (button.closest('tr') ?? button).getBoundingClientRect()
      },
    }
  },
  table: () => historyResults.value?.table,
})
const viewSession = getTokenGeneration()

// A wider model or status can push the surviving action outside the
// horizontal scroller. Don't expose an action the reader had scrolled away.
function reserveFocusedRow() {
  const results = historyResults.value
  const table = results?.table
  if (!table || pendingTurn || !showingPage() || selectedId.value || topModal() || document.hidden) return
  const button = document.activeElement
  if (button?.tagName !== 'BUTTON' || !button.id.startsWith(results.rowPrefix) || !table.contains(button)) return

  const read = historyReadVersion
  const query = route.query
  const prior = displayed.value
  const claim = reserveReveal({ horizontal: table, controls: table })
  const current = () => read === historyReadVersion && query === route.query && showingPage()
    && !document.hidden && !topModal() && viewSession === getTokenGeneration()
    && table === historyResults.value?.table && button === document.activeElement && button.matches(':focus')

  return () => {
    if (!claim() || prior === displayed.value || !current()) return
    // A normal accepted read patches the DOM once, after its finally block.
    const old = button.getBoundingClientRect()
    const frame = table.getBoundingClientRect()
    if (old.left < frame.left || old.right > frame.right ||
      !button.contains(document.elementFromPoint(old.left + old.width / 2, old.top + old.height / 2))) return

    void nextTick(() => {
      if (!current()) return
      const action = button.getBoundingClientRect()
      const box = table.getBoundingClientRect()
      if (action.bottom <= 0 || action.top >= window.innerHeight || !box.width) return
      // Move only this box, not the page. Account for CSS zoom, either
      // writing direction and the 2px focus outline with its 2px offset.
      const shift = Math.min(0, action.left - box.left) || Math.max(0, action.right - box.right)
      if (shift) table.scrollLeft += shift * table.offsetWidth / box.width + Math.sign(shift) * 4
    })
  }
}

// Move focus before removal, while the exact button still owns it. Only
// the focused section opts out of anchoring; surviving rows keep native
// scroll anchoring as new records arrive above them.
watch([displayed, visibleActive, submitted], ([list, live, query], [old, oldLive, prior]) => {
  const history = historySection.value
  if (!history || selectedId.value || topModal() || document.hidden || viewSession !== getTokenGeneration() ||
    query.scope !== prior.scope || query.page !== prior.page) return

  const focused = document.activeElement
  const activeList = activeSection.value
  if (activeList && live !== oldLive && (focused === activeList || focused?.id?.startsWith(activePrefix))) {
    if (!live.length) history.focus({ preventScroll: true })
    else if (focused !== activeList) {
      const id = focused.id.slice(activePrefix.length)
      if (!live.some(row => row.request_id === id)) activeList.focus({ preventScroll: true })
    }
    return
  }

  if (list === old || !showingPage() || old?.scope !== query.scope || old.page !== query.page) return
  const prefix = historyResults.value?.rowPrefix
  if (!prefix || !focused?.id?.startsWith(prefix)) return
  const id = focused.id.slice(prefix.length)
  if (!rows.value.some(row => row.request_id === id)) history.focus({ preventScroll: true })
})

watch(() => route.query, (_, previous, cleanup) => {
  if (!restoredOpener || selectedId.value === restoredOpener.id) return
  const { id, active: fromActive } = restoredOpener
  restoredOpener = undefined
  const entry = historyEntry(route.fullPath)
  if (!entry || entry.position !== formEntry.value || selectedId.value || previous.request_id !== id ||
    viewSession !== getTokenGeneration() || topModal()) return
  // The leaving dialog can still hold focus during its exit transition.
  const focused = document.activeElement
  if (focused !== document.body && !focused?.closest('[role="dialog"]')) return
  // Never substitute a completed row (or its new neighbour) for a live button.
  const focusButton = () => fromActive
    ? !activeError.value && focusRequestButton(activePrefix + id)
    : showingPage() && historyResults.value?.focusRow(id)
  if (focusButton()) return

  // Give keyboard users a stable destination while the original read finishes.
  // Never let a retry, a later poll or a change of focus claim this handoff.
  historySection.value?.focus({ preventScroll: true })
  const waiting = fromActive ? pendingActive && !active.value && !activeError.value : loading.value
  if (!waiting) return
  const read = historyReadVersion
  const ready = () => {
    if (read !== historyReadVersion) return false
    if (fromActive) return activeReady()
    return loading.value ? undefined : showingPage()
  }
  cleanup(restoreScroll({
    ...entry,
    focus() {
      if (!topModal() && historySection.value?.matches(':focus')) focusButton()
    },
  }, [ready], () => systemStore.historyGeneration))
}, { flush: 'post' })
watch(
  // Query identity also changes on a traversal to exactly the same URL.
  [() => route.query, () => submitted.value.scope, rawPage],
  ([, scope, page], [, previousScope, previousPage]) => {
    // Bind to this entry's applied query, not the draft or the next URL.
    // A matching history snapshot is ready immediately, independent of options.
    const requested = submitted.value
    const entry = enterRequest?.(() => {
      // Even a warm history snapshot has no active buttons. Don't scroll
      // it underneath the dialog; closing will reveal the real opener.
      if (restoredOpener?.active && !active.value) return false
      if (showingPage(requested)) return true
      return loading.value && !selectedId.value ? undefined : false
    })
    if (entry || scope !== previousScope || page !== previousPage) {
      // Capture ran against the outgoing dialog. The incoming path (including
      // the request ID) must match exactly; a new entry gets its own visit.
      const saved = entry?.controls
      logVisit.value = saved && saved.generation === systemStore.historyGeneration && saved.logs
        ? saved.logs : { page: 1, top: 0 }
      openedHere.value = undefined
      opener = restoredOpener = undefined
    }
    if (entry) {
      finishTurn()
      // Reset native controls: partial dates and the open More menu.
      // Do not remount the results or refetch an unchanged query.
      formEntry.value = entry.position
      reviewedScope = undefined
      needsReview.value = entry.controls === null
      autoRefresh.value = !needsReview.value
      advanced.value = false
    }
    const returned = entry?.controls
    if (returned) {
      filters.value = returned.filters
      Object.assign(shownMinutes, returned.shownMinutes)
      syncTimeFields(false)
      autoRefresh.value = returned.autoRefresh
      advanced.value = returned.advanced
      needsReview.value = returned.needsReview
      if (returned.generation === systemStore.historyGeneration && returned.opener?.id === selectedId.value) {
        restoredOpener = opener = returned.opener
      }
    } else if (entry || scope !== previousScope) {
      for (const key of filterKeys) {
        if (key === 'retried' || key === 'min_elapsed_ms') filters.value[key] = appliedFilters.value[key]
        else if (key !== 'since' && key !== 'until') filters.value[key] = appliedFilters.value[key] ?? ''
      }
      syncTimeFields(true)
      if (filters.value.since || filters.value.until || filters.value.protocol || filters.value.key_id)
        advanced.value = true
    }
    if (scope !== previousScope || page !== previousPage) void loadRoute()
  },
  { immediate: true },
)

// Each datalist is keyed by its submitted value. Labels are optional,
// but a missing list is not confirmation that there are no suggestions.
function validChoices<T>(items: T[], value: (item: T) => string | undefined) {
  if (!Array.isArray(items)) return false
  if (!items.length) return true
  const seen = new Set<string>()
  for (const item of items) {
    const id = value(item)
    if (typeof id !== 'string' || !id || seen.has(id)) return false
    seen.add(id)
  }
  return true
}

function validOptions(data: RequestOptions) {
  if (typeof data.enabled !== 'boolean' || !Number.isSafeInteger(data.history_days) || data.history_days < 1
    || !validChoices(data.models, id => id) || !validChoices(data.keys, id => id)
    || !validChoices(data.accounts, item => optionalText(item?.name) ? item?.id : undefined)) return false
  const names = data.key_names
  if (names == null) return true
  if (typeof names !== 'object' || Array.isArray(names)) return false
  for (const id in names) if (!optionalText(names[id])) return false
  return true
}

async function loadOptions(): Promise<boolean> {
  const signal = optionReads.begin()
  if (!signal) return false
  const generation = systemStore.historyGeneration
  try {
    const response = await operationsApi.options(signal).catch(() => null)
    if (!optionReads.owns(signal) || viewSession !== getTokenGeneration() || generation !== systemStore.historyGeneration) return false
    if (!response || !validOptions(response)) {
      optionsFailed.value = true
      return false
    }
    options.value = response
    optionsFailed.value = false
    return true
  } finally {
    optionReads.finish(signal)
  }
}

// The local button waits for all three reads. Page refresh and clear must
// still be able to supersede an older read, and paging only needs history.
function refreshHere() {
  if (!refreshing.value) return refresh()
}

async function refresh(): Promise<boolean | typeof refreshSuperseded> {
  abandonRefresh()
  const owner = new AbortController()
  currentRefresh.value = owner
  const { signal } = owner
  const abandoned = new Promise<typeof refreshSuperseded>(resolve =>
    signal.addEventListener('abort', () => resolve(refreshSuperseded), { once: true }),
  )
  try {
    return await Promise.race([
      abandoned,
      Promise.all([load(signal), loadOptions()]).then(([requestsOk, optionsOk]) => requestsOk && optionsOk),
    ])
  } finally {
    if (currentRefresh.value === owner) currentRefresh.value = undefined
  }
}

onMounted(() => {
  void loadOptions()
})
onUnmounted(abandonRefresh)
usePolling(
  () => {
    if (autoRefresh.value && !refreshing.value) return load()
  },
  historyPollMs,
  { immediate: false },
)
usePageRefresh(refresh)
</script>

<template>
  <div class="min-w-0 space-y-5">
    <section class="surface-card rounded-2xl p-4 sm:p-5">
      <div class="flex flex-wrap items-start justify-between gap-4">
        <div class="min-w-0">
          <h2 class="flex flex-wrap items-center gap-2.5 text-base font-semibold tracking-tight">
            记录工作台
            <span
              v-if="displayed"
              class="rounded-full bg-brand-50 px-2 py-0.5 text-xs font-semibold tabular-nums text-brand-700"
            >{{ total.toLocaleString() }} 条{{ !sameFilters ? '（上次筛选）' : '' }}</span>
          </h2>
          <p class="mt-1.5 text-xs leading-relaxed text-slate-600">
            {{ options?.enabled && !optionsFailed ? '每次调用一条最终记录' : '请求历史' }}<span v-if="options && !optionsFailed">
              · 保留 {{ options.history_days }} 天</span><span v-if="updatedAt">
              · {{ previousResult ? '上次读取' : '本次读取' }} {{ updatedAt }}</span>
          </p>
        </div>
        <div
          class="grid w-full grid-cols-2 gap-2 sm:flex sm:w-auto sm:flex-wrap sm:items-center"
          role="group"
          aria-label="请求记录操作"
        >
          <Button
            :aria-disabled="refreshing"
            :aria-busy="refreshing"
            class="aria-disabled:cursor-wait aria-disabled:opacity-50"
            @click="refreshHere"
          >
            <RefreshCw
              aria-hidden="true"
              class="size-3.5"
              :class="{ 'animate-spin': refreshing }"
            />刷新
          </Button>
          <Button
            :loading="historyExport.pending"
            :disabled="!!exportHint"
            aria-describedby="request-export-hint"
            @click="exportRows"
          >
            <Download
              aria-hidden="true"
              class="size-3.5"
            />导出
          </Button>
          <Button
            :aria-pressed="autoRefresh"
            aria-label="自动刷新"
            @click="autoRefresh = !autoRefresh"
          >
            <Pause
              v-if="autoRefresh"
              aria-hidden="true"
              class="size-3.5 text-brand-600"
            />
            <Play
              v-else
              aria-hidden="true"
              class="size-3.5"
            />
            {{ autoRefresh ? '自动刷新' : '已暂停' }}
          </Button>
          <details
            :key="formEntry"
            class="relative sm:ml-auto"
          >
            <summary
              class="flex min-h-9 cursor-pointer list-none items-center justify-center gap-1.5 rounded-lg border border-slate-200 px-2.5 text-xs font-medium text-slate-600 hover:bg-slate-100 sm:border-transparent [&::-webkit-details-marker]:hidden"
              aria-label="更多记录操作"
            >
              <Ellipsis
                aria-hidden="true"
                class="size-4"
              />更多
            </summary>
            <div class="absolute right-0 top-full z-10 mt-1 w-max rounded-xl border border-slate-200 bg-white p-2 shadow-lg">
              <Button
                variant="danger"
                :loading="systemStore.clearingHistory"
                @click="clear"
              >
                <Trash2
                  aria-hidden="true"
                  class="size-3.5"
                />清空请求历史
              </Button>
            </div>
          </details>
        </div>
      </div>
      <p
        id="request-export-hint"
        role="status"
        class="mt-2 text-xs leading-relaxed text-slate-600"
      >
        {{ exportHint || '导出当前筛选的所有页，受导出上限限制。' }}
      </p>
    </section>
    <p
      v-if="optionsFailed"
      role="alert"
      class="bg-amber-50 text-amber-800 rounded-lg p-3 text-sm"
    >
      筛选选项加载失败。<template v-if="options">
        上次成功读取：采集{{ options.enabled ? '开启' : '关闭' }}，保留 {{ options.history_days }} 天。筛选建议可能已过期。
      </template><template v-else>
        暂无法确认采集状态和保留天数。
      </template>可继续输入 ID 查询。
    </p>
    <p
      v-else-if="options && !options.enabled"
      class="bg-amber-50 text-amber-800 rounded-lg p-3 text-sm"
    >
      请求历史采集已关闭，新的调用结束后不会保存。执行中状态仍可查看。
    </p>
    <form
      :key="formEntry"
      ref="filtersForm"
      class="surface-card space-y-4 rounded-2xl p-4 sm:p-5"
      aria-labelledby="request-filters-title"
      @submit.prevent="apply"
      @reset="reset"
    >
      <div class="flex flex-wrap items-center gap-2">
        <SlidersHorizontal
          aria-hidden="true"
          class="size-4 text-brand-600"
        />
        <h2
          id="request-filters-title"
          class="text-sm font-semibold"
        >
          筛选请求
        </h2>
        <span
          v-if="appliedFilterCount"
          class="rounded-full bg-brand-50 px-2 py-0.5 text-xs text-brand-700"
        >已应用 {{ appliedFilterCount }} 项</span>
      </div>
      <div class="grid grid-cols-1 sm:grid-cols-2 xl:grid-cols-4 gap-3">
        <label class="field-label">关键词<input
          v-model="filters.search"
          class="field-input"
          placeholder="请求 ID、模型、账号名称"
        ></label>
        <label class="field-label">模型<input
          v-model="filters.model"
          list="request-models"
          class="field-input"
          placeholder="全部模型"
        ><datalist
          id="request-models"
          v-memo="[options]"
        >
          <option
            v-for="item in options?.models"
            :key="item"
            :value="item"
          /></datalist></label>
        <label class="field-label">账号<input
          v-model="filters.account_id"
          list="request-accounts"
          class="field-input"
          placeholder="选择账号或输入 ID"
        ><datalist
          id="request-accounts"
          v-memo="[options]"
        >
          <option
            v-for="item in options?.accounts"
            :key="item.id"
            :value="item.id"
          >
            {{ item.name }}
          </option>
        </datalist></label>
        <label class="field-label">最终结果<select
          v-model="filters.result"
          class="field-input"
        >
          <option value="">全部结果</option>
          <option value="failed">全部未成功</option>
          <option
            v-for="(label, key) in resultLabels"
            v-show="key !== 'running'"
            :key="key"
            :value="key"
          >
            {{ label }}
          </option>
        </select></label>
      </div>
      <div
        v-show="advanced"
        id="request-advanced-filters"
        class="grid grid-cols-1 gap-3 rounded-xl bg-slate-50/80 p-3 sm:grid-cols-2 xl:grid-cols-4"
      >
        <label class="field-label">开始时间<input
          v-model="filters.since"
          name="since"
          type="datetime-local"
          class="field-input invalid:scroll-mb-44"
          @invalid.prevent="revealInvalidTime"
        ></label><label class="field-label">结束时间<input
          v-model="filters.until"
          name="until"
          type="datetime-local"
          class="field-input invalid:scroll-mb-44"
          @invalid.prevent="revealInvalidTime"
        ></label><label class="field-label">协议<select
          v-model="filters.protocol"
          class="field-input"
        >
          <option value="">全部协议</option>
          <option
            v-for="(label, key) in protocolLabels"
            :key="key"
            :value="key"
          >
            {{ label }}
          </option>
        </select></label><label class="field-label">密钥<input
          v-model="filters.key_id"
          list="request-keys"
          class="field-input"
          placeholder="选择密钥标识"
        ><datalist
          id="request-keys"
          v-memo="[options]"
        >
          <option
            v-for="item in options?.keys"
            :key="item"
            :value="item"
          >
            {{ options?.key_names?.[item] || item }}
          </option>
        </datalist></label>
      </div>
      <div class="flex flex-wrap items-center justify-between gap-3 border-t border-slate-100 pt-3">
        <div class="flex flex-wrap gap-4 items-center text-xs text-slate-600">
          <label class="flex cursor-pointer items-center gap-2 rounded-lg border border-slate-200 px-2.5 py-2 hover:bg-slate-50"><input
            v-model="retryOnly"
            type="checkbox"
            class="accent-brand-600"
          >有重试</label><label class="flex cursor-pointer items-center gap-2 rounded-lg border border-slate-200 px-2.5 py-2 hover:bg-slate-50"><input
            v-model="slowOnly"
            type="checkbox"
            class="accent-brand-600"
          >慢请求 ≥ 30s</label><button
            type="button"
            class="inline-flex min-h-8 cursor-pointer items-center gap-1.5 rounded-lg px-2 text-brand-700 hover:bg-brand-50"
            :aria-expanded="advanced"
            aria-controls="request-advanced-filters"
            @click="advanced = !advanced"
          >
            <SlidersHorizontal
              aria-hidden="true"
              class="size-3.5"
            />{{ advanced ? '收起筛选' : '更多筛选' }}
          </button>
        </div>
        <div class="flex gap-2">
          <Button type="reset">
            重置
          </Button><Button
            type="submit"
            variant="primary"
          >
            <Search class="w-3.5 h-3.5" />查询
          </Button>
        </div>
      </div>
    </form>
    <p
      v-if="error"
      role="alert"
      class="bg-rose-50 text-rose-700 rounded-lg p-3 text-sm"
    >
      {{ error }} · 请重试；现有列表可能是上次获取的数据。
    </p>
    <p
      v-if="activeError"
      role="alert"
      class="text-amber-700 text-xs"
    >
      执行中状态暂不可用：{{ activeError }}
    </p>
    <!-- Rows are immutable. A failed refresh relabels the last good rows in place. -->
    <section
      v-if="visibleActive.length"
      ref="activeSection"
      v-memo="[visibleActive, activeError]"
      tabindex="-1"
      class="space-y-3 rounded-2xl border border-brand-100 bg-brand-50/70 p-4 sm:p-5 focus:[overflow-anchor:none]"
      aria-labelledby="active-requests-title"
    >
      <h2
        id="active-requests-title"
        class="flex items-center gap-2 text-sm font-semibold text-brand-800"
      >
        <Activity
          aria-hidden="true"
          class="size-4"
        />
        {{ activeError ? '上次读取时正在执行' : '正在执行' }}
        <span class="rounded-full bg-white px-2 py-0.5 text-xs tabular-nums">{{ visibleActive.length }}</span>
      </h2>
      <button
        v-for="row in visibleActive"
        :id="activePrefix + row.request_id"
        :key="row.request_id"
        type="button"
        class="flex w-full cursor-pointer flex-wrap items-center justify-between gap-2 rounded-xl border border-brand-100 bg-white p-3 text-left hover:border-brand-300"
        @click="showDetail(row)"
      >
        <span class="text-sm font-medium break-all">{{ row.model || row.requested_model || '正在解析模型'
        }}<span class="text-slate-400 font-normal text-xs ml-2">{{
          row.account_name || row.account_id || '等待调度'
        }}</span></span><span class="flex flex-wrap items-center gap-1.5 text-xs text-brand-700">
          {{ activeError ? '上次状态：' : '' }}{{ stageLabels[row.stage || ''] || row.stage || '—' }} · {{ duration(row.elapsed_ms) }} · {{ row.attempt_count }} 次尝试
          <ChevronRight
            aria-hidden="true"
            class="size-3.5"
          />
        </span>
      </button>
    </section>
    <section
      ref="historySection"
      class="surface-card overflow-hidden rounded-2xl focus:[overflow-anchor:none]"
      tabindex="-1"
      aria-labelledby="finished-requests-title"
    >
      <RequestHistoryResults
        ref="historyResults"
        :rows="rows"
        :loading="loading && (previousResult || (!rows.length && !confirmedEmpty))"
        :confirmed-empty="confirmedEmpty"
        :showing-snapshot="previousResult"
        @show="showDetail($event, true)"
      />
      <div
        ref="pageControls"
        tabindex="-1"
        role="group"
        aria-label="请求记录翻页"
        class="flex flex-wrap items-center justify-between gap-2 border-t border-slate-100 bg-slate-50/60 p-4 text-xs text-slate-600"
      >
        <span v-if="displayed">第 {{ displayed.page }} / {{ pages }} 页 · 每页 {{ requestListPageSize }} 条<span v-if="!sameFilters">（上次筛选结果）</span></span>
        <span v-else>每页 {{ requestListPageSize }} 条</span>
        <span
          v-if="error && !loading && sameFilters && displayed?.page !== submitted.page"
          class="text-rose-700"
        >翻页失败，仍显示原页。请重试。</span>
        <div class="flex gap-2">
          <Button
            v-for="delta in directions"
            :key="delta"
            :disabled="target(delta) === null && focusedDirection !== delta"
            :aria-disabled="loading || target(delta) === null"
            :aria-busy="loading"
            class="aria-disabled:cursor-not-allowed aria-disabled:opacity-50"
            @focus="focusedDirection = delta"
            @blur="focusedDirection = undefined"
            @click="turnPage(delta)"
          >
            {{ delta === -1 ? '上一页' : '下一页' }}
          </Button>
        </div>
      </div>
    </section>
    <RequestDetail
      ref="detail"
      v-model:tab="selectedTab"
      :log-visit="logVisit"
      :request-id="selectedId"
      :focus-owner="detailFocusOwner"
      :fallback-focus="focusDetailSection"
      :key-names="options?.key_names"
      @close="closeDetail"
    />
  </div>
</template>
