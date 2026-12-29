<script setup lang="ts">
import { ref, shallowRef, computed, inject, nextTick, watch, onBeforeUnmount, onUnmounted } from 'vue'
import { RefreshCw, Trash2, Search, Archive, ArrowDownToLine, Radio, Pause, Logs, Terminal } from 'lucide-vue-next'
import HistoricalLogsPanel from '@/components/HistoricalLogsPanel.vue'
import { getTokenGeneration } from '@/api/client.ts'
import { authApi } from '@/api/auth.ts'
import { systemApi } from '@/api/system.ts'
import { useAuthStore } from '@/stores/auth.ts'
import { useToastStore } from '@/stores/toast.ts'
import type { LogEntry } from '@/types'
import { useRoute } from 'vue-router'
import {
  logReturnKey, unconfirmedArchive, type ArchivePosition, type LivePosition, type LogAnchor, type LogReturn,
} from '@/components/logs/logReturn.ts'
import { refreshSuperseded, usePageRefresh } from '@/composables/usePageRefresh.ts'
import { lastQueryValue } from '@/utils/operationalQuery.ts'
import { errorMessage } from '@/utils/errors.ts'
import SegmentedControl from '@/components/ui/SegmentedControl.vue'
import Button from '@/components/ui/Button.vue'
import LogConsoleHeader from '@/components/logs/LogConsoleHeader.vue'
import LogRow from '@/components/logs/LogRow.vue'
import { firstVisibleLog, alignLog, restoredTop } from '@/components/logs/logViewport.ts'
import { validLiveLog } from '@/components/logs/validLogPage.ts'
import { useLiveLogConnection } from '@/composables/useLiveLogConnection.ts'
import { historyEntry } from '@/composables/historyEntry.ts'
import { useResultReveal } from '@/composables/useResultReveal.ts'
import { useReadOwner } from '@/composables/useReadOwner.ts'

const route = useRoute()
// Compare the selected value, not the array. Earlier occurrences and
// unrelated navigation must not reset a local edit or replace a live stream.
const linked = computed(() => ({
  category: linkedCategory(),
  request: lastQueryValue(route.query.request_id),
  model: lastQueryValue(route.query.model),
  account: lastQueryValue(route.query.account_id),
  search: lastQueryValue(route.query.search),
}))
function linkedFilter(key: 'request' | 'model' | 'account') {
  const draft = ref(linked.value[key] ?? '')
  // Keep the original padding for a linked value. Trim only a different draft.
  const sent = computed(() => draft.value === linked.value[key] ? draft.value : draft.value.trim())
  return [draft, sent] as const
}
function linkedCategory() {
  const raw = lastQueryValue(route.query.category)
  if (raw === undefined) return undefined
  // Only built-in categories ignore case and whitespace. All other names are exact.
  const match = /^\p{White_Space}*(?:(model|system|thought_signature|all)\p{White_Space}*)?$/u.exec(raw.toLowerCase())
  return match ? match[1] ?? 'model' : raw
}
const category = ref(linked.value.category ?? 'model')
const [requestFilter, requestId] = linkedFilter('request')
const [modelFilter, model] = linkedFilter('model')
const [accountFilter, accountId] = linkedFilter('account')
const logReturn = inject(logReturnKey, null)
let resuming: (LogReturn & LivePosition) | undefined
const returned = logReturn?.take(route.fullPath, reuseLogView)
const previousPosition = returned && 'live' in returned ? returned : undefined
const archiveVisit = returned && 'page' in returned ? returned : undefined
const previousLive = archiveVisit?.standby ?? previousPosition
type Panel = InstanceType<typeof HistoricalLogsPanel>
const panel = ref<Panel>()
const previous = shallowRef<ArchivePosition | undefined>(returned === null
  ? unconfirmedArchive(linked.value.search ?? '')
  : archiveVisit ?? previousPosition?.archive)
const historical = ref(!!archiveVisit)
if (returned) applyScope(returned)
function applyScope({ category: selected, request, model, account }: LogReturn) {
  category.value = selected
  requestFilter.value = request
  modelFilter.value = model
  accountFilter.value = account
}

// Scope live positions to their ring and keep them out of the search index.
type LiveEntry = LogEntry & { ring_id?: string; ring_seq?: number; snapshot_seq?: number }
// A received row is immutable once displayed. Only whole batches need reactivity.
const entries = shallowRef<LiveEntry[]>([])
const total = ref(0)
const capacity = ref(0)
const loadError = ref('')
const snapshotState = ref<'waiting' | 'ready' | 'incomplete'>('waiting')
const level = ref(previousLive?.level ?? 'INFO')
const linkedSearchRevision = ref(0)
const searchInput = ref(previousLive?.search ?? linked.value.search ?? '')
const search = ref(searchInput.value)
const order = ref(previousLive?.order ?? 'desc')
const live = ref(returned !== null && (previousLive?.live ?? true))
const autoScroll = ref(previousLive?.autoScroll ?? false)
const connState = ref<'idle' | 'connecting' | 'open' | 'retrying'>('idle')

const emptyOutput = computed(() => {
  if (!live.value && !entries.value.length) {
    return { title: '实时订阅已暂停', hint: '点击「已暂停」恢复订阅，读取最新日志。' }
  }
  if (snapshotState.value === 'incomplete' || loadError.value) return { title: '暂时无法确认筛选结果' }
  if (snapshotState.value === 'waiting' || connState.value === 'connecting') return { title: '正在接入实时日志流…' }
  return {
    title: '当前过滤条件下暂无日志',
    hint: '尝试调整过滤条件或切换至 DEBUG+。输出级别可在「系统与协议配置 → 日志与调试」中调整。',
  }
})

const MAX_LOCAL_ENTRIES = 1000
const SNAPSHOT_LIMIT = 500
const SNAPSHOT_WAIT_MS = 15000

const liveSection = ref<HTMLElement>()
const logContainer = ref<HTMLElement | null>(null)
const logRows = ref<HTMLElement>()
const authStore = useAuthStore()
const toast = useToastStore()
if (returned === null) toast.warning('未能恢复离开前的筛选条件。请确认筛选条件后再恢复订阅。')
const ticketReads = useReadOwner()
let es: EventSource | null = null
let currentSnapshot = false
let retryTimer: ReturnType<typeof setTimeout> | null = null
type RefreshResult = boolean | typeof refreshSuperseded
let finishRefresh: ((result: RefreshResult) => void) | undefined

const levelOptions = [
  { value: 'DEBUG', label: 'DEBUG+' },
  { value: 'INFO', label: 'INFO+' },
  { value: 'WARNING', label: 'WARN+' },
  { value: 'ERROR', label: 'ERROR' },
]

const connDotClass: Record<string, string> = {
  idle: 'bg-slate-400',
  connecting: 'bg-amber-400 animate-pulse',
  open: 'bg-emerald-500 animate-pulse',
  retrying: 'bg-rose-500 animate-pulse',
}

const connLabel: Record<string, string> = {
  idle: '已暂停',
  connecting: '连接中…',
  open: 'SSE 实时流',
  retrying: '断线重连…',
}

function applyFingerprintFilter(fp: string) {
  searchInput.value = fp
  search.value = fp
  if (category.value !== 'thought_signature') category.value = 'thought_signature'
}

const categoryOptions = [
  { value: 'model', label: '模型请求', description: '仅展示模型调用及其签名、切号和网络异常' },
  {
    value: 'thought_signature', label: 'ThoughtSignature',
    description: '专项追踪 thoughtSignature 客户端回传、温/冷缓存恢复、SKIP 兜底与上游收发指纹',
  },
  { value: 'system', label: '系统日志', description: '系统操作、后台任务与服务诊断' },
  { value: 'all', label: '全部日志', description: '模型请求、思维签名与系统诊断全量日志' },
]
const categoryDescription = computed(() => categoryOptions.find(option => option.value === category.value)?.description
  ?? `按分类或日志名称精确匹配：${category.value}`)

const orderOptions = [
  { value: 'desc', label: '最新在前' },
  { value: 'asc', label: '时间正序' },
]

const keyMap = new WeakMap<LogEntry, number>()
let seqCounter = 0
function keyOf(entry: LogEntry): number {
  let key = keyMap.get(entry)
  if (key === undefined) {
    seqCounter += 1
    key = seqCounter
    keyMap.set(entry, key)
  }
  return key
}

// Entries are immutable. Cache lower-case fields across edits and the latest
// match across batches; never create matches across adjacent fields.
type SearchIndex = { message: string; fields?: string[]; metadata?: string; needle: string; found: boolean }
const searchIndex = new WeakMap<LogEntry, SearchIndex>()
function matchesSearch(entry: LogEntry, needle: string) {
  let index = searchIndex.get(entry)
  if (!index) {
    index = { message: entry.message?.toLowerCase() ?? '', needle: '', found: false }
    searchIndex.set(entry, index)
  }
  if (needle === index.needle) return index.found
  index.needle = needle
  index.found = index.message.includes(needle)
  if (!index.found) {
    index.fields ??= [entry.name, entry.level, entry.stage, entry.ts, entry.category,
      entry.request_id, entry.model, entry.account_id].map(text => text?.toLowerCase() ?? '')
    // Most ID/model searches never need a serialized copy of large metadata.
    index.found = index.fields.some(field => field.includes(needle))
      || (!!entry.sig_meta && (index.metadata ??= JSON.stringify(entry.sig_meta).toLowerCase()).includes(needle))
  }
  return index.found
}

// Match the gateway's minimum-level semantics, including legacy aliases.
// The previous snapshot stays available while paused or awaiting a reconnect.
function levelRank(value?: string) {
  switch (value?.trim().toUpperCase()) {
    case 'DEBUG': return 10
    case 'WARN':
    case 'WARNING': return 30
    case 'ERROR': return 40
    case 'FATAL':
    case 'CRITICAL': return 50
    default: return 20 // INFO
  }
}

// Track a lower bound once per received batch, not once per retained row
// on every tick. Eviction and clear can only leave this bound too low,
// in which case we filter until the next snapshot instead of skipping it.
const levelFloor = ref(10)
function batchFloor(batch: LiveEntry[], floor = 50) {
  for (const row of batch) {
    if (floor === 10) break
    floor = Math.min(floor, levelRank(row.level))
  }
  return floor
}

const searchTerm = computed(() => search.value.trim().toLowerCase())

// A batch replaces only a prefix (eviction) and appends a suffix. Remember
// a single delta, not a history of retained arrays. If rendering skips a
// batch or a filter changes, fall back to the complete, authoritative list.
let entriesVersion = 0
type Selection = { version: number; needle: string; minimum: number; descending: boolean; count: number }
let selection: Selection | undefined
let appended: { from: number; start: number; evicted?: LiveEntry[] } | undefined

function replaceEntries(rows: LiveEntry[]) {
  appended = undefined
  entriesVersion++
  entries.value = rows
}

const visibleLogs = computed<LiveEntry[]>((previous) => {
  const needle = searchTerm.value
  const minimum = levelRank(level.value)
  const list = entries.value
  const descending = order.value === 'desc'
  const checkLevel = minimum > levelFloor.value
  let matches = list
  if (needle || checkLevel) {
    const accepts = (entry: LiveEntry) =>
      (!checkLevel || levelRank(entry.level) >= minimum) && (!needle || matchesSearch(entry, needle))
    const delta = appended
    if (previous && delta && selection?.version === delta.from && selection.needle === needle
      && selection.minimum === minimum && selection.descending === descending) {
      const added = list.slice(delta.start).filter(accepts)
      if (!delta.evicted) {
        // Every old row matched. Reuse the retained prefix directly.
        matches = added.length === list.length - delta.start ? list : list.slice(0, delta.start).concat(added)
        if (descending) matches = matches.slice().reverse()
      } else {
        // Sparse results are cheaper to evict by identity than rescan the ring.
        const evicted = new Set(delta.evicted)
        const retained = evicted.size ? previous.filter(row => !evicted.has(row)) : previous
        matches = descending ? added.reverse().concat(retained) : retained.concat(added)
      }
    } else {
      matches = list.filter(accepts)
      if (descending) matches.reverse()
    }
  } else if (descending) {
    matches = list.slice().reverse()
  }
  selection = needle || checkLevel ? { version: entriesVersion, needle, minimum, descending, count: matches.length } : undefined
  appended = undefined
  // Row identity and order both matter: an unrelated arrival can evict a
  // match, and two distinct rows can have identical text.
  if (previous && previous.length === matches.length && matches.every((entry, i) => entry === previous[i])) {
    return previous
  }
  return matches
})

function parseEventData<T>(ev: Event): T | null {
  try {
    const data = (ev as MessageEvent<string>).data
    return JSON.parse(data) as T
  } catch {
    return null
  }
}

interface StreamStats {
  total?: number
  size?: number
  capacity?: number
  ring_id?: string
  ring_seq?: number
}

const clearedThrough = new Map<string, number>()
// Count only explicit overrun events. Filtered rows need not be consecutive.
// A clear always precedes any gap after its cut on the same stream.
const logGap = shallowRef<{ ring: string; through: number; count: number }>()
let statsRing: string | undefined
let statsSeq = -1
let disposed = false
onUnmounted(() => { disposed = true })

function survivesClear(row: LiveEntry) {
  const position = row.ring_seq ?? row.snapshot_seq
  return row.ring_id === undefined || position === undefined
    || position > (clearedThrough.get(row.ring_id) ?? -1)
}

type Snapshot = { logs: LiveEntry[]; count?: number; ring_seq?: number }

// count describes the filtered slice on the wire, before a concurrent
// clear or any local limits. ready.total is the unfiltered ring size.
// Legacy streams can omit counts, row positions or the level (INFO).
function snapshotRows(data: Snapshot) {
  const { logs, count, ring_seq: mark } = data
  if (!Array.isArray(logs) || (count !== undefined && count !== logs.length)
    || (mark !== undefined && (!Number.isSafeInteger(mark) || mark < 0))) return
  const rows = logs.length > MAX_LOCAL_ENTRIES ? logs.slice(-MAX_LOCAL_ENTRIES) : logs
  let previous = 0
  for (const row of rows) {
    if (!validLiveLog(row)) return
    const pos = row.ring_seq
    if (pos === undefined) continue
    if (pos <= previous || (mark !== undefined && pos > mark)) return
    previous = pos
  }
  return rows
}

// The ring is append-only. A position identifies one immutable row only
// within that process. The snapshot watermark from older servers does not.
function reconcileSnapshot(logs: LiveEntry[], ring: string | undefined, watermark?: number) {
  if (!ring) return logs
  const previous = new Map<number, LiveEntry>()
  for (const row of entries.value) {
    if (row.ring_id === ring && row.ring_seq !== undefined && Number.isSafeInteger(row.ring_seq)) {
      previous.set(row.ring_seq, row)
    }
  }
  const next: LiveEntry[] = []
  for (const row of logs) {
    row.ring_id = ring
    const pos = row.ring_seq
    if (pos === undefined) row.snapshot_seq = watermark
    if (!survivesClear(row)) continue
    next.push(pos === undefined ? row : previous.get(pos) ?? row)
    if (pos !== undefined) previous.delete(pos)
  }
  return next
}

function applyStats(data: StreamStats | null, ring: string | undefined) {
  if (!data) return
  if (statsRing !== ring) {
    // Back can mount the archive before the first stream. Discard stale
    // text as usual; a fresh archive read must still prove the writer.
    if (statsRing === undefined) expirePreview()
    else dropHandoff()
    statsRing = ring
    statsSeq = -1
  }
  const position = data.ring_seq
  if (ring !== undefined && position !== undefined
    && (position < (clearedThrough.get(ring) ?? -1) || position < statsSeq)) return
  statsSeq = position ?? -1
  if (typeof data.total === 'number') total.value = data.total
  else if (typeof data.size === 'number') total.value = data.size
  if (typeof data.capacity === 'number') capacity.value = data.capacity
}

function rowAnchor(index: number, offset: number) {
  const row = visibleLogs.value[index]
  if (typeof row?.ring_id === 'string' && row.ring_id
    && row.ring_seq !== undefined && Number.isSafeInteger(row.ring_seq))
    return { ring: row.ring_id, seq: row.ring_seq, offset }
}

function anchoredRow(anchor: LogAnchor) {
  const index = visibleLogs.value.findIndex(row => row.ring_id === anchor.ring && row.ring_seq === anchor.seq)
  return logRows.value?.children[index]
}

// The same request may have many log lines. Only a focused link with a
// stable, per-row position can identify the one to restore after navigation.
function captureAnchor(pane: HTMLElement, request: string) {
  const list = logRows.value
  const link = list?.querySelector('a:focus')
  if (!list || !link) return
  const index = Array.from(list.children).findIndex(child => child.contains(link))
  if (visibleLogs.value[index]?.request_id !== request) return
  const anchor = rowAnchor(index, link.getBoundingClientRect().top - pane.getBoundingClientRect().top)
  if (anchor) return { ...anchor, top: window.scrollY }
}

// Sample the first visible row only on departure, before closeStream
// flushes any queued rows. Neither a request ID nor a pixel count identifies it.
function captureViewport() {
  const pane = logContainer.value
  const rows = logRows.value?.children
  if (!pane || !rows || !pane.scrollTop || (order.value === 'asc' && autoScroll.value)
    || searchTerm.value !== searchInput.value.trim().toLowerCase()) return
  const hit = firstVisibleLog(pane, rows)
  if (hit) return rowAnchor(hit.index, hit.offset)
}

function alignViewport(pane: HTMLElement, target: LogAnchor) {
  const row = anchoredRow(target)
  if (!row) {
    pane.scrollTop = 0
    return false
  }
  alignLog(pane, row, target.offset)
  return true
}

// A single handoff between sibling tabs, never part of LogReturn. Expire
// from the last read, not the time spent looking at the archive.
const session = getTokenGeneration()
let handoff: {
  entry: number
  reading: ReturnType<Panel['tabReading']>
  preview: ReturnType<Panel['preview']>
} | undefined
let expiry: ReturnType<typeof setTimeout> | undefined
function dropHandoff() {
  handoff = undefined
  clearTimeout(expiry)
  expiry = undefined
}
// A bookmark needs neither the text nor the full array of row marks.
function expirePreview() {
  if (handoff?.reading) handoff.preview = undefined
  else handoff = undefined
}
function previewTTL() {
  const age = handoff?.preview ? Date.now() - handoff.preview.readAt : -1
  return age >= 0 && session === getTokenGeneration() ? 30_000 - age : 0
}
function takeHandoff() {
  if (previewTTL() <= 0) expirePreview()
  const saved = handoff
  dropHandoff()
  if (saved && session === getTokenGeneration() && saved.entry === historyEntry(route.fullPath)?.position) return saved
}
watch([() => route.fullPath, () => authStore.token, () => authStore.canAccess], dropHandoff)
onBeforeUnmount(dropHandoff)

let viewport = archiveVisit?.viewport
let pendingViewport: { target: LogAnchor; top: number } | undefined
// Show retained rows immediately, even when paused. After an archive history
// return there are no retained rows: only the normal subscription can supply them.
watch(historical, archive => {
  if (archive) return
  const target = viewport
  viewport = undefined
  const pane = logContainer.value
  if (!target || !pane || (logRows.value && !alignViewport(pane, target))) return
  if (live.value) pendingViewport = { target, top: pane.scrollTop }
}, { flush: 'post' })

function departureAnchor(pane: HTMLElement, request: string): LivePosition['anchor'] {
  if (!live.value || (autoScroll.value && order.value === 'asc')) return
  const link = request && captureAnchor(pane, request)
  if (link) return link
  const row = captureViewport()
  if (row) return { ...row, top: window.scrollY, viewport: true }
}

function readLogPosition(request = ''): LogReturn | undefined {
  const pane = logContainer.value
  const scope = {
    category: category.value, request: requestFilter.value, model: modelFilter.value, account: accountFilter.value,
  }
  const controls = {
    live: live.value, order: order.value, autoScroll: autoScroll.value, search: searchInput.value, level: level.value,
  }
  if (historical.value) {
    const archive = panel.value?.position(request)
    if (archive) return { ...scope, ...archive, standby: controls, viewport: live.value ? viewport : undefined }
  } else if (pane && liveSection.value) {
    // Before the first snapshot the empty pane has neither the original
    // link nor a meaningful height. Carry the unclaimed target forward.
    const pending = restoring.value
    if (pending) return {
      ...scope, ...controls, archive: previous.value, height: pending.height,
      anchor: finishRestore(),
    }
    return {
      ...scope, ...controls, archive: previous.value, height: liveSection.value.offsetHeight,
      anchor: departureAnchor(pane, request),
    }
  }
}

// A new visit inherits unchanged controls. Two active views without a
// focus target can also exchange controls in place. Let the connection watcher
// compare the final server scope once, without reopening for a local edit.
function reuseLogView(next: LogReturn | null | undefined): LogReturn | undefined {
  dropHandoff()
  if (next === undefined) {
    const source = readLogPosition()
    // The stream may continue, but the new entry owns neither position.
    discardPosition()
    previous.value = undefined
    return source
  }
  if (!next || !('live' in next) || !next.live || !live.value || historical.value
    || (next.anchor && !next.anchor.viewport) || (restoring.value?.anchor && !restoring.value.anchor.viewport)) return
  const source = readLogPosition()
  if (source) {
    resuming = next
    pendingViewport = undefined
  }
  return source
}

watch(linked, (next, old) => {
  if (resuming) {
    previous.value = resuming.archive
    applyScope(resuming)
    level.value = resuming.level
    order.value = resuming.order
    autoScroll.value = resuming.autoScroll
    searchInput.value = search.value = resuming.search
    return
  }
  if (next.category !== old.category) category.value = next.category ?? 'model'
  if (next.request !== old.request) requestFilter.value = next.request ?? ''
  if (next.model !== old.model) modelFilter.value = next.model ?? ''
  if (next.account !== old.account) accountFilter.value = next.account ?? ''
  if (next.search !== old.search) {
    searchInput.value = search.value = next.search ?? ''
    linkedSearchRevision.value++
  }
})

// Direct Back/Forward can keep the same subscription. Wait for the
// controls and the connection watcher before using the current rows.
watch(linked, () => {
  const target = resuming
  resuming = undefined
  const pane = logContainer.value
  if (!target || !pane || (order.value === 'asc' && autoScroll.value) || session !== getTokenGeneration()) return
  // Do not bury an active link retained by the same view.
  const active = document.activeElement
  if (active && active !== pane && pane.contains(active)) return
  if (!target.anchor) pane.scrollTop = 0
  else if (currentSnapshot) alignViewport(pane, target.anchor)
  else startRestore(target, pane)
}, { flush: 'post' })

// Read the final shared scope after linked controls settle. A simultaneous
// filter edit and tab change must not transfer a position to another query.
watch([historical, linkedSearchRevision, category, requestId, model, accountId], ([archive, ...scope], [before, ...old]) => {
  const changed = scope.some((value, i) => value !== old[i])
  if (changed) dropHandoff()
  if (archive === before) return
  finishRestore()
  if (archive) viewport = captureViewport()
  else {
    previous.value = panel.value?.position()
    const entry = !changed && previous.value && historyEntry(route.fullPath)
    if (!entry || !panel.value || session !== getTokenGeneration()) return
    handoff = { entry: entry.position, reading: panel.value.tabReading?.(), preview: panel.value.preview?.() }
    const ttl = previewTTL()
    if (ttl > 0) expiry = setTimeout(expirePreview, ttl)
    else expirePreview()
  }
})

// The live keyword seeds only the first archive visit. Changing a shared
// filter invalidates the page, not the applied query or the unsent draft.
// A new history entry brings its own bookmark and scope together.
watch([previous, linkedSearchRevision, category, requestId, model, accountId], ([saved, revision], [prior, old]) => {
  if (historical.value || !saved || saved !== prior) return
  const reset = { ...saved, page: 1, top: 0, height: 0 }
  if (revision !== old) reset.search = reset.draftSearch = searchInput.value
  previous.value = reset
})

// Capture only on a committed departure. The original row is still in the
// DOM, but the route already identifies the destination (Back or Forward).
onBeforeUnmount(() => logReturn?.displace(() =>
  readLogPosition(route.name === 'requests' && typeof route.query.request_id === 'string' ? route.query.request_id : ''),
))

// Reserve the section, including the wrapping header, for router scroll restoration.
// Restore the inner position only on the first snapshot, never on reconnect.
const restoring = shallowRef<LivePosition>()
const reserve = useResultReveal(restoring)
let claim: ReturnType<typeof reserve> | undefined
let restoreEntry: number | undefined
if (previousPosition?.live) startRestore(previousPosition)

function startRestore(position: LivePosition, pane?: HTMLElement) {
  restoring.value = position
  const saved = position.anchor
  if (!saved) return
  restoreEntry = window.history.state?.position
  claim = reserve({ pane, top: () => restoredTop(saved.top) })
}

function finishRestore() {
  const anchor = restoring.value?.anchor
  restoring.value = undefined
  const accepted = claim?.()
  claim = undefined
  // A sidebar link or drawer trigger can still own focus on Back.
  if (accepted && (anchor?.viewport || document.activeElement === document.body)) return anchor
}

// A gesture cancels just the pending target. Collapsing the placeholder on
// pointerdown can move the pause button out from under the pointer before click.
function skipAnchor() {
  if (restoring.value) restoring.value.anchor = undefined
  pendingViewport = undefined
}
function discardPosition() {
  finishRestore()
  viewport = pendingViewport = undefined
}
watch([live, order, autoScroll, searchInput, level, category, requestId, model, accountId], discardPosition)
watch(loadError, error => { if (error) discardPosition() })

function restorePosition(seq: number) {
  const anchor = finishRestore()
  if (!anchor) return
  const entry = restoreEntry
  void nextTick(() => {
    const pane = logContainer.value
    if (!pane || !isCurrent(seq) || document.hidden || session !== getTokenGeneration()
      || window.history.state?.position !== entry) return
    if (anchor.viewport) {
      alignViewport(pane, anchor)
      return
    }
    if (document.activeElement !== document.body) return
    const link = anchoredRow(anchor)?.querySelector('a')
    if (!link) return
    pane.scrollTop += link.getBoundingClientRect().top - pane.getBoundingClientRect().top - anchor.offset
    link.focus({ preventScroll: true })
    // A shorter viewport may put that old offset outside the pane or screen.
    link.scrollIntoView({ block: 'nearest', inline: 'nearest' })
  })
}

// Follow the displayed list, even if no more events arrive after a search
// or after the user checks the box. Don't apply an obsolete scroll later.
const followedLogs = computed(() =>
  autoScroll.value && order.value === 'asc' && !historical.value ? visibleLogs.value : undefined)
watch([followedLogs, search], ([rows], _, onCleanup) => {
  if (!rows) return
  const frame = requestAnimationFrame(() => {
    const el = logContainer.value
    if (el) el.scrollTop = el.scrollHeight
  })
  onCleanup(() => cancelAnimationFrame(frame))
})

function appendEntries(incoming: LiveEntry[]) {
  if (!incoming.length) return
  levelFloor.value = batchFloor(incoming, levelFloor.value)
  const prior = entries.value
  const merged = prior.concat(incoming)
  const drop = Math.max(0, merged.length - MAX_LOCAL_ENTRIES)
  // Dense partial matches are cheaper with one full filter than a keyed
  // eviction pass. The all-match and sparse cases need only the new rows.
  const all = selection?.count === prior.length
  appended = selection?.version === entriesVersion && (all || selection.count * 2 < prior.length)
    ? { from: entriesVersion, start: Math.max(0, prior.length - drop), evicted: all ? undefined : prior.slice(0, drop) }
    : undefined
  entriesVersion++
  entries.value = drop ? merged.slice(drop) : merged
}

// SSE log 事件批量缓冲：逐条 appendEntries 会让 visibleLogs computed 每条都
// 重算（全量 filter+reverse）并触发上千行 v-for 重新 diff，高频日志下主线程
// 会被渲染打爆。这里攒批 ~100ms 后一次性 appendEntries；断流/卸载前先冲刷
// 余量，保证日志不丢且与后续 snapshot 顺序不乱。
const FLUSH_INTERVAL_MS = 100
// 手动滚动时合并更多批次，避免每 100ms 都改动长列表。单批从首条开始
// 最多等 500ms；跟随末尾和满屏突发日志不加等。
const MAX_SCROLL_BATCH_MS = 500
let lastGesture = -Infinity
let batchStarted = 0
let pendingEntries: LiveEntry[] = []
let flushTimer: ReturnType<typeof setTimeout> | null = null

function flushPendingEntries() {
  if (flushTimer) {
    clearTimeout(flushTimer)
    flushTimer = null
  }
  if (!pendingEntries.length) return
  const batch = pendingEntries
  pendingEntries = []
  appendEntries(batch)
}

function onLogGesture() {
  lastGesture = performance.now()
}

function commitLogBatch() {
  const now = performance.now()
  const wait = Math.min(lastGesture + FLUSH_INTERVAL_MS, batchStarted + MAX_SCROLL_BATCH_MS) - now
  if (wait > 0 && pendingEntries.length < MAX_LOCAL_ENTRIES && !(autoScroll.value && order.value === 'asc')) {
    flushTimer = setTimeout(commitLogBatch, Math.ceil(wait))
    return
  }
  flushPendingEntries()
}

function queueLogEntry(entry: LiveEntry) {
  pendingEntries.push(entry)
  // A poll can deliver a full ring before the timer fires. No old prefix
  // beyond the view limit can survive the flush; trim only once per window.
  if (pendingEntries.length === 2 * MAX_LOCAL_ENTRIES) {
    pendingEntries = pendingEntries.slice(-MAX_LOCAL_ENTRIES)
  }
  if (flushTimer === null) {
    batchStarted = performance.now()
    flushTimer = setTimeout(commitLogBatch, FLUSH_INTERVAL_MS)
  }
}

function closeStream() {
  currentSnapshot = false
  pendingViewport = undefined
  lastGesture = -Infinity
  ticketReads.cancel()
  finishRefresh?.(refreshSuperseded)
  // 先冲刷缓冲余量：重连 snapshot 会整体替换 entries，未提交的旧流日志
  // 必须先落地，否则会在 snapshot 之后被追加造成乱序。
  flushPendingEntries()
  if (es) {
    es.close()
    es = null
  }
  if (retryTimer) {
    clearTimeout(retryTimer)
    retryTimer = null
  }
}

async function openStream(seq: number) {
  connState.value = 'connecting'
  loadError.value = ''
  const params = new URLSearchParams()
  params.set('level', level.value)
  params.set('with_cursor', '1')
  params.set('snapshot_positions', '1')
  params.set('limit', String(SNAPSHOT_LIMIT))
  params.set('category', category.value)
  if (requestId.value) params.set('request_id', requestId.value)
  if (model.value) params.set('model', model.value)
  if (accountId.value) params.set('account_id', accountId.value)

  const authRequired = authStore.authEnabled
  if (authRequired) {
    const signal = ticketReads.begin()
    if (!signal) return
    try {
      const res = await systemApi.createLogStreamTicket(signal)
      if (!isCurrent(seq)) return
      if (!res.ticket) {
        loadError.value = '无法获取日志流访问票据'
        scheduleReconnect(seq)
        return
      }
      params.set('ticket', res.ticket)
    } catch {
      if (!isCurrent(seq)) return
      // 后端重启窗口内票据端点不可达：与 SSE 断开同款退避重连，
      // 原先直接放弃会让「实时」开关显示已暂停且不再自愈。
      loadError.value = '无法获取日志流访问票据，5 秒后自动重试'
      scheduleReconnect(seq)
      return
    } finally {
      ticketReads.finish(signal)
    }
  }

  if (!canOpen(seq)) return
  const source = new EventSource(`/api/logs/stream?${params.toString()}`)
  es = source
  let ring: string | undefined

  source.onopen = () => {
    if (!isCurrent(seq)) return
    connState.value = 'open'
  }
  source.addEventListener('ready', (ev) => {
    if (!isCurrent(seq)) return
    connState.value = 'open'
    // Native EventSource can reopen without closeStream(); finish the old
    // connection's batch before the new connection replaces it with a snapshot.
    flushPendingEntries()
    const data = parseEventData<StreamStats>(ev)
    currentSnapshot = false
    ring = data?.ring_id
    applyStats(data, ring)
  })
  source.addEventListener('snapshot', (ev) => {
    if (!isCurrent(seq)) return
    const data = parseEventData<Snapshot>(ev)
    const logs = data && snapshotRows(data)
    currentSnapshot = !!logs
    if (!logs) {
      // Keep the last view and any arriving events, but never merge rows
      // or overrun counts across processes after a restart.
      if (entries.value.length && entries.value[0]!.ring_id !== ring) replaceEntries([])
      if (logGap.value?.ring !== ring) logGap.value = undefined
      discardPosition()
      snapshotState.value = 'incomplete'
      finishRefresh?.(false)
      return
    }
    snapshotState.value = 'ready'
    // Check actual scroll before patching the DOM. A scrollbar drag may
    // have moved the viewport without any wheel or key event.
    if (pendingViewport && logContainer.value?.scrollTop !== pendingViewport.top) pendingViewport = undefined
    replaceEntries(reconcileSnapshot(logs, ring, data.ring_seq))
    levelFloor.value = batchFloor(entries.value)
    if (restoring.value) restorePosition(seq)
    if (pendingViewport) void nextTick(() => {
      if (!isCurrent(seq) || !pendingViewport) return
      if (!document.hidden && logContainer.value) alignViewport(logContainer.value, pendingViewport.target)
      pendingViewport = undefined
    })
    logGap.value = undefined
    loadError.value = ''
    finishRefresh?.(true)
  })
  source.addEventListener('log', (ev) => {
    if (!isCurrent(seq)) return
    const entry = parseEventData<LiveEntry>(ev)
    if (!entry || !validLiveLog(entry)) return
    entry.ring_id = ring
    if (survivesClear(entry)) queueLogEntry(entry)
  })
  source.addEventListener('gap', (ev) => {
    if (!isCurrent(seq) || !ring) return
    const data = parseEventData<StreamStats & { from_seq: number; through_seq: number }>(ev)
    if (data?.ring_id !== ring) return
    const { from_seq: from, through_seq: through } = data
    const prior = logGap.value
    if (!Number.isSafeInteger(from) || !Number.isSafeInteger(through) || through < from
      || from <= Math.max(clearedThrough.get(ring) ?? 0, prior?.through ?? 0)) return
    logGap.value = { ring, through, count: (prior?.count ?? 0) + (through - from + 1) }
    applyStats(data, ring)
  })
  source.addEventListener('clear', (ev) => {
    if (!isCurrent(seq)) return
    const data = parseEventData<StreamStats & { cleared_through?: number }>(ev)
    const cutRing = data?.ring_id ?? ring
    const cut = data?.cleared_through
    applyClear(data, cutRing !== undefined && cut !== undefined && Number.isSafeInteger(cut) && cut >= 0
      ? { ring: cutRing, cut }
      : undefined)
  })
  source.addEventListener('ping', (ev) => {
    if (!isCurrent(seq)) return
    applyStats(parseEventData<StreamStats>(ev), ring)
  })
  source.onerror = () => {
    if (!isCurrent(seq)) return
    currentSnapshot = false
    discardPosition()
    if (finishRefresh) {
      loadError.value = '获取初始日志快照时连接中断'
      finishRefresh(false)
    }
    const closed = source.readyState === EventSource.CLOSED
    if (closed || authRequired) {
      // Authenticated streams need a fresh one-use ticket instead of native retry.
      if (live.value && !closed) source.close()
      scheduleReconnect(seq, closed)
    } else {
      connState.value = 'retrying'
    }
  }
}

function scheduleReconnect(seq: number, probeSession = false) {
  if (!isCurrent(seq)) return
  if (!live.value) {
    connState.value = 'idle'
    return
  }
  connState.value = 'retrying'
  if (retryTimer) clearTimeout(retryTimer)
  retryTimer = setTimeout(() => {
    retryTimer = null
    if (!isCurrent(seq)) return
    if (probeSession) void authApi.probeSession().catch(() => {})
    void connectStream()
  }, 5000)
}

function applyClear(data: StreamStats | null, position?: { ring: string; cut: number }) {
  dropHandoff()
  if (position) {
    const { ring, cut } = position
    // The server cut owns both rendered and queued rows, even for out-of-order receipts.
    clearedThrough.set(ring, Math.max(clearedThrough.get(ring) ?? -1, cut))
    if (logGap.value?.ring === ring && logGap.value.through <= cut) logGap.value = undefined
    replaceEntries(entries.value.filter(survivesClear))
    pendingEntries = pendingEntries.filter(survivesClear)
    if (statsRing === undefined || statsRing === ring) applyStats(data, ring)
  } else {
    replaceEntries([])
    logGap.value = undefined
    pendingEntries.length = 0
    total.value = data?.total ?? 0
  }
  if (!pendingEntries.length && flushTimer !== null) {
    clearTimeout(flushTimer)
    flushTimer = null
  }
}

async function handleClear() {
  dropHandoff()
  try {
    const res = await systemApi.clearLogs()
    if (disposed) return
    if (!res?.ok) throw new Error('清空日志的服务器回执无效')
    const ring = res.ring_id
    const cut = res.cleared_through
    const pos = res.ring_seq
    if (ring !== undefined || cut !== undefined || pos !== undefined) {
      if (typeof ring !== 'string' || !ring || cut === undefined || !Number.isSafeInteger(cut) || cut < 0
        || pos === undefined || !Number.isSafeInteger(pos) || pos < cut) {
        throw new Error('清空日志的服务器回执无效')
      }
      applyClear(res, { ring, cut })
    } else if (statsRing === undefined) {
      // A console served alongside an older API keeps its original clear behavior.
      applyClear(res)
    }
    toast.success('环形日志缓冲区已清空')
  } catch (err: unknown) {
    if (disposed) return
    const msg = errorMessage(err, '清空日志失败')
    toast.error(msg)
  }
}

const { reconnect: connectStream, isCurrent, canOpen } = useLiveLogConnection({
  enabled: () => live.value && !historical.value,
  level,
  scope: [category, requestId, model, accountId],
  open: openStream,
  close: closeStream,
  idle: () => { connState.value = 'idle' },
  clearScope: () => {
    replaceEntries([])
    logGap.value = undefined
    loadError.value = ''
    snapshotState.value = 'waiting'
  },
})

watch([searchInput, historical], ([text, archive], _, onCleanup) => {
  // Seed the archive before it mounts. A later live timer must not replace an archive draft.
  if (archive) {
    search.value = text
    return
  }
  if (text === search.value) return
  const timer = setTimeout(() => { search.value = text }, 300)
  onCleanup(() => clearTimeout(timer))
})

usePageRefresh(() => {
  if (historical.value) return // The archive panel owns refresh feedback.
  if (!live.value || document.hidden) return refreshSuperseded
  const attempt = connectStream()
  if (!attempt) return refreshSuperseded
  // Opening a socket is not a refresh. Wait for this connection's snapshot
  // without blocking native recovery or allowing a superseded stream to report.
  return new Promise<RefreshResult>(resolve => {
    const finish = (result: RefreshResult) => {
      if (finishRefresh !== finish) return
      finishRefresh = undefined
      clearTimeout(timer)
      resolve(result)
    }
    const timer = setTimeout(() => {
      loadError.value = '等待初始日志快照超时'
      finish(false)
    }, SNAPSHOT_WAIT_MS)
    finishRefresh = finish
    void attempt.then(() => {
      if (loadError.value) finish(false)
    }, err => {
      if (finishRefresh !== finish) return
      loadError.value = errorMessage(err, '日志流连接失败')
      finish(false)
    })
  })
})

</script>

<template>
  <div
    class="min-w-0 space-y-4"
    @pointerdown.capture="skipAnchor"
    @keydown.capture="skipAnchor"
    @wheel.capture.passive="skipAnchor"
  >
    <section
      class="surface-card space-y-4 rounded-2xl p-4 sm:p-5"
      aria-labelledby="log-source-title"
    >
      <header class="flex flex-wrap items-center justify-between gap-3">
        <div class="min-w-0">
          <h2
            id="log-source-title"
            class="flex items-center gap-2 text-base font-semibold tracking-tight"
          >
            <Logs
              aria-hidden="true"
              class="size-4 text-brand-600"
            />
            日志来源
          </h2>
          <p class="mt-1.5 text-xs leading-relaxed text-slate-600">
            实时查看当前进程的日志，或按条件查询历史日志。
          </p>
        </div>
        <div
          class="flex flex-wrap items-center gap-1 rounded-xl bg-slate-100 p-1"
          role="group"
          aria-label="日志来源"
        >
          <button
            type="button"
            class="inline-flex min-h-8 cursor-pointer items-center gap-1.5 rounded-lg px-3 text-xs font-semibold"
            :class="!historical ? 'bg-white text-brand-700 shadow-xs' : 'text-slate-600 hover:text-slate-900'"
            :aria-pressed="!historical"
            @click="historical = false"
          >
            <Radio
              aria-hidden="true"
              class="size-3.5"
            />
            实时日志
          </button>
          <button
            type="button"
            class="inline-flex min-h-8 cursor-pointer items-center gap-1.5 rounded-lg px-3 text-xs font-semibold"
            :class="historical ? 'bg-white text-brand-700 shadow-xs' : 'text-slate-600 hover:text-slate-900'"
            :aria-pressed="historical"
            @click="historical = true"
          >
            <Archive
              aria-hidden="true"
              class="size-3.5"
            />
            历史归档
          </button>
        </div>
      </header>
      <div class="space-y-3 border-t border-slate-100 pt-4">
        <div>
          <SegmentedControl
            :model-value="category"
            :options="categoryOptions"
            role="group"
            aria-label="日志分类"
            container-class="flex w-fit flex-wrap gap-1 rounded-xl bg-slate-100 p-1"
            item-class="min-h-8 rounded-lg px-3 py-1.5 text-xs cursor-pointer"
            active-class="bg-white text-brand-700 shadow-xs font-semibold"
            idle-class="text-slate-600 hover:text-slate-900"
            @update:model-value="category = $event"
          />
          <p class="mt-2 text-xs leading-relaxed text-slate-600 [overflow-wrap:anywhere]">
            {{ categoryDescription }}
          </p>
        </div>
        <div class="grid grid-cols-1 gap-3 sm:grid-cols-3">
          <label class="field-label">
            请求 ID
            <input
              v-model="requestFilter"
              class="field-input font-mono"
              placeholder="完整 Request ID"
            >
          </label>
          <label class="field-label">
            模型
            <input
              v-model="modelFilter"
              class="field-input"
              placeholder="全部模型"
            >
          </label>
          <label class="field-label">
            账号
            <input
              v-model="accountFilter"
              class="field-input"
              placeholder="账号 ID"
            >
          </label>
        </div>
      </div>
    </section>
    <HistoricalLogsPanel
      v-if="historical"
      ref="panel"
      :previous="previous"
      :take-handoff="takeHandoff"
      :category="category"
      :request-id="requestId"
      :model="model"
      :account-id="accountId"
      :initial-search="search"
      :linked-search-revision="linkedSearchRevision"
    />
    <template v-else>
      <section
        class="surface-card space-y-3 rounded-2xl p-4 sm:p-5"
        aria-label="实时日志操作"
      >
        <div class="flex flex-wrap items-center justify-between gap-3">
          <SegmentedControl
            :model-value="level"
            :options="levelOptions"
            role="group"
            aria-label="最低日志级别"
            container-class="flex flex-wrap items-center gap-1 rounded-xl bg-slate-100 p-1 text-xs font-medium"
            item-class="min-h-8 rounded-lg px-2.5 cursor-pointer"
            active-class="bg-white text-brand-700 shadow-xs font-semibold"
            @update:model-value="level = $event"
          />
          <div class="flex flex-wrap items-center gap-1.5">
            <Button
              :variant="live ? 'brand' : 'secondary'"
              :aria-pressed="live"
              aria-label="实时订阅"
              @click="live = !live"
            >
              <Radio
                v-if="live"
                aria-hidden="true"
                class="size-3.5"
              />
              <Pause
                v-else
                aria-hidden="true"
                class="size-3.5"
              />
              {{ live ? '实时订阅中' : '已暂停' }}
            </Button>
            <Button
              :disabled="!live || connState === 'connecting'"
              @click="connectStream()"
            >
              <RefreshCw
                aria-hidden="true"
                class="size-3.5"
                :class="{ 'animate-spin': connState === 'connecting' }"
              />重连
            </Button>
            <Button
              variant="ghost"
              class="text-rose-700"
              @click="handleClear"
            >
              <Trash2
                aria-hidden="true"
                class="size-3.5"
              />清空
            </Button>
          </div>
        </div>
        <div class="flex flex-wrap items-center gap-2.5 border-t border-slate-100 pt-3">
          <div class="relative min-w-0 basis-full sm:flex-1 sm:basis-56">
            <Search
              aria-hidden="true"
              class="pointer-events-none absolute top-1/2 left-3 size-4 -translate-y-1/2 text-slate-500"
            />
            <input
              v-model="searchInput"
              type="search"
              aria-label="筛选实时日志"
              :placeholder="
                category === 'thought_signature'
                  ? '指纹 (fp)、载体、协议、模型、请求 ID…'
                  : '搜索内容、模型、账号、请求 ID…'
              "
              class="field-input w-full pl-9"
            >
          </div>
          <SegmentedControl
            :model-value="order"
            :options="orderOptions"
            role="group"
            aria-label="日志排序"
            container-class="flex flex-wrap items-center gap-1 rounded-xl bg-slate-100 p-1 text-xs font-medium"
            item-class="min-h-8 rounded-lg px-2.5 cursor-pointer"
            active-class="bg-white text-brand-700 shadow-xs font-semibold"
            @update:model-value="order = $event as 'desc' | 'asc'"
          />
          <label
            v-if="order === 'asc'"
            class="flex min-h-8 cursor-pointer items-center gap-1.5 rounded-lg px-2 text-xs text-slate-600 hover:bg-slate-50"
          >
            <ArrowDownToLine
              aria-hidden="true"
              class="size-3.5 text-brand-600"
            />
            <input
              v-model="autoScroll"
              type="checkbox"
              class="size-3.5 cursor-pointer accent-brand-600"
            >
            跟随底部
          </label>
        </div>
      </section>

      <p
        v-if="loadError"
        role="alert"
        class="rounded-xl border border-rose-200 bg-rose-50 px-4 py-3 text-sm text-rose-800 [overflow-wrap:anywhere]"
      >
        日志流连接失败：{{ loadError }}（请确认控制台登录状态与后端网关服务在线）
      </p>

      <p
        v-if="logGap"
        role="status"
        class="rounded-xl border border-amber-200 bg-amber-50 px-4 py-3 text-sm text-amber-950"
      >
        实时缓冲区有 {{ logGap.count }} 条日志在读取前被覆盖。此数字是筛选前的总数，可尝试在「历史归档」中查找。
      </p>

      <section
        ref="liveSection"
        class="min-w-0 rounded-2xl border border-slate-800 bg-[#11182a] text-slate-200 shadow-sm"
        :style="{ minHeight: restoring ? restoring.height + 'px' : undefined }"
        aria-labelledby="live-log-title"
      >
        <LogConsoleHeader
          id="live-log-title"
          title="实时输出"
        >
          <span
            class="inline-flex items-center gap-1.5 rounded-full border border-slate-600 px-2 py-1 font-medium text-slate-200"
            role="status"
          >
            <span
              aria-hidden="true"
              class="size-1.5 rounded-full"
              :class="connDotClass[connState]"
            />
            {{ connLabel[connState] }}
          </span>
          <span class="text-slate-400 tabular-nums">
            <span
              v-if="snapshotState === 'incomplete'"
              role="alert"
              class="text-amber-300"
            >快照不完整{{ live && connState === 'open' ? '，可重连' : '' }}</span>
            <template v-else>缓冲 {{ total }} / {{ capacity }}</template>
            · 视图 <span class="font-semibold text-slate-200">{{ visibleLogs.length }}</span> 条
          </span>
        </LogConsoleHeader>
        <div
          ref="logContainer"
          class="min-h-64 max-h-[min(65vh,640px)] overflow-y-auto rounded-b-2xl px-3 py-2 text-xs leading-relaxed outline-offset-[-3px] sm:px-4"
          tabindex="0"
          role="region"
          aria-label="实时日志内容"
          @wheel.passive="onLogGesture"
          @touchmove.passive="onLogGesture"
        >
          <div
            v-if="visibleLogs.length === 0"
            class="flex min-h-56 flex-col items-center justify-center gap-2 px-3 py-7 text-center"
          >
            <span class="mb-1 grid size-10 place-items-center rounded-xl border border-slate-700 bg-slate-800/80 text-brand-300">
              <Terminal
                aria-hidden="true"
                class="size-5"
              />
            </span>
            <p class="text-sm font-semibold text-slate-200">
              {{ emptyOutput.title }}
            </p>
            <p
              v-if="emptyOutput.hint"
              class="max-w-md text-xs leading-relaxed text-slate-400"
            >
              {{ emptyOutput.hint }}
            </p>
          </div>

          <div
            v-else
            ref="logRows"
            class="divide-y divide-slate-800 font-mono"
          >
            <LogRow
              v-for="entry in visibleLogs"
              :key="keyOf(entry)"
              :entry="entry"
              @filter-fp="applyFingerprintFilter"
            />
          </div>
        </div>
      </section>
    </template>
  </div>
</template>
