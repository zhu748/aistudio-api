<script setup lang="ts">
import { computed, nextTick, ref, shallowRef, watch, type Ref } from 'vue'
import { Copy, Download, ExternalLink, RefreshCw } from 'lucide-vue-next'
import { getTokenGeneration } from '@/api/client.ts'
import { operationsApi } from '@/api/operations.ts'
import Modal from '@/components/ui/Modal.vue'
import Button from '@/components/ui/Button.vue'
import RequestJsonPreview from '@/components/RequestJsonPreview.vue'
import ThoughtSignaturePanel from '@/components/ThoughtSignaturePanel.vue'
import ArchiveNotice from '@/components/logs/ArchiveNotice.vue'
import LogRow from '@/components/logs/LogRow.vue'
import { linkHit } from '@/composables/accountLink.ts'
import { useClipboard } from '@/composables/useClipboard.ts'
import { usePolling } from '@/composables/usePolling.ts'
import {
  duration,
  requestDeliveryPending,
  requestResultClass,
  requestResultLabel,
  protocolLabels,
  stageLabels,
  cacheHitRate,
  downloadJson,
} from '@/utils/requests.ts'
import { errorMessage } from '@/utils/errors.ts'
import type { RequestHistoryRow } from '@/composables/requestHistorySnapshot.ts'
import type { LogPosition } from '@/composables/requestReturn.ts'
import { useReadOwner } from '@/composables/useReadOwner.ts'
import { useHistoryExport } from '@/stores/historyExport.ts'
import { useSystemStore } from '@/stores/system.ts'
import { useRequestPreviewPosition } from './useRequestPreviewPosition.ts'
import { useRequestDetailLogs } from './useRequestDetailLogs.ts'
import { useRequestDetailRecord } from './useRequestDetailRecord.ts'

const props = defineProps<{
  requestId: string
  keyNames?: Record<string, string>
  focusOwner?: number
  fallbackFocus?: () => void
  logVisit?: LogPosition
}>()
const emit = defineEmits<{ close: [] }>()
const { copy } = useClipboard()
const { record, loading, error, load, resetAndLoad, initialRead } = useRequestDetailRecord(
  () => props.requestId,
  operationsApi.detail,
)
const systemStore = useSystemStore()
const requireFreshRecord = ref(false)
watch(() => props.requestId, () => { requireFreshRecord.value = false }, { flush: 'sync' })
watch(() => systemStore.historyGeneration, () => {
  if (!props.requestId) return
  // 已读快照可能已删除；先撤销旧读，确认本次详情仍存在后再取当前标签。
  requireFreshRecord.value = true
  resetAndLoad()
}, { flush: 'sync' })
const tabs = [
  { id: 'overview', label: '调用概览' },
  { id: 'signature', label: '思维签名' },
  { id: 'timeline', label: '执行过程' },
  { id: 'payload', label: '请求与响应' },
  { id: 'logs', label: '关联日志' },
]
const validTabIds = new Set(tabs.map(item => item.id))
const tab = defineModel<string>('tab', {
  required: true,
  get: value => validTabIds.has(value) ? value : 'overview',
})
const tabRequestId = computed(() => requireFreshRecord.value && !record.value ? '' : props.requestId)
const logDirections = [-1, 1] as const
const focusedLogDirection = ref<-1 | 1>()
const {
  region: logRegion, position: logPosition, enter: enterLogs,
  displayed: logPage, ready: logsReady, pages: logPages, loading: logsLoading, error: logsError,
  load: loadLogs, canTurn: canTurnLogs, turn: turnLogs,
} = useRequestDetailLogs(
  () => tabRequestId.value,
  () => tab.value === 'logs',
  operationsApi.logs,
  () => !!record.value?.result && record.value.request_id === tabRequestId.value && record.value.result !== 'running',
)
// The footer can unmount without firing blur.
watch([logRegion, logsReady], () => { focusedLogDirection.value = undefined })
// On a narrow screen the new alert can push the pager out of the dialog.
// Only keep an already visible button in view; never follow a reader who moved away.
watch(logsError, async message => {
  if (!message || !focusedLogDirection.value) return
  const button = document.activeElement
  if (!(button instanceof HTMLButtonElement) || !linkHit(button)) return
  await nextTick()
  if (button === document.activeElement) button.scrollIntoView({ block: 'nearest' })
})
// The account dialog can reuse a recent-calls prefix only when the
// independently fetched detail still agrees with that list item.
function matchesRecent(row: RequestHistoryRow) {
  const current = record.value
  return !loading.value && !error.value && current?.request_id === row.request_id &&
    current.account_id === row.account_id && current.started_at === row.started_at &&
    current.model === row.model && current.elapsed_ms === row.elapsed_ms &&
    current.result === row.result && current.status_code === row.status_code &&
    (current.delivery_state ?? null) === (row.delivery_state ?? null)
}
defineExpose({ logPosition, matchesRecent })
const payloadError = ref('')
const payload = shallowRef<Awaited<ReturnType<typeof operationsApi.payload>> | null>(null)
const clientRequest = computed(() => payload.value?.payload?.client_request)
const upstream = shallowRef<Awaited<ReturnType<typeof operationsApi.upstream>> | null>(null)
const upstreamError = ref('')
const downloads = useHistoryExport()
const detailUrl = computed(() => {
  const url = `${window.location.origin}/requests?request_id=${encodeURIComponent(props.requestId)}`
  return tab.value === 'overview' ? url : `${url}&tab=${tab.value}`
})
const thinkingRequested = computed(() => {
  const parameters = record.value?.request_parameters
  if (!parameters) return '未记录（旧请求）'
  const effort = parameters.reasoning_effort || parameters.reasoningEffort
  if (effort) return String(effort)
  const config = parameters.thinkingConfig || parameters.thinking
  return config ? JSON.stringify(config) : '未指定，使用服务配置'
})
const effectiveThinking = computed(() => {
  const parameters = record.value?.effective_parameters
  if (!parameters || !Object.keys(parameters).length) return '尚未解析或旧请求未记录'
  const parts = []
  if (parameters.thinking_level != null) parts.push(`强度 ${parameters.thinking_level}`)
  if (parameters.thinking_budget != null)
    parts.push(`预算 ${parameters.thinking_budget === -1 ? '自动' : parameters.thinking_budget}`)
  return (
    parts.join(' · ') ||
    (parameters.thinking_mode != null ? `思考模式 ${parameters.thinking_mode}` : '未注入思考配置')
  )
})
const sigTrace = computed(() => record.value?.thought_signature ?? null)
const signatureRejected = computed(() =>
  /corrupted thought signature/i.test(record.value?.error ?? ''),
)
const bareLeadTurns = computed(() => {
  const t = sigTrace.value
  if (!t) return 0
  return t.upstream_out.fc_unsigned_lead_turns ?? 0
})
const signatureHasRisk = computed(() => {
  const t = sigTrace.value
  if (!t) return false
  // 风险口径是「首 FC 裸发的轮次」：每轮只有第一个 functionCall 需要签名，
  // 兄弟 FC 不带签名是上游正常形态，用 fc_unsigned 会误报。
  return signatureRejected.value || bareLeadTurns.value > 0 || t.replay.conflicts > 0 || t.client_in.dropped > 0
})
const preview = useRequestPreviewPosition(
  () => record.value?.request_id,
  () => tab.value === 'payload',
  // The parent replaces this marker on every history entry, not on tab clicks.
  () => props.logVisit,
)
const previewReads = useReadOwner()
const previewSession = getTokenGeneration()
let pendingPreviews: Promise<void> | undefined

function cancelPreviews() {
  previewReads.cancel()
  pendingPreviews = undefined
}

function clearPreviews(keepVisible = false) {
  if (!keepVisible || !payload.value?.available) payload.value = null
  if (!keepVisible || !upstream.value?.upstream) upstream.value = null
  payloadError.value = ''
  upstreamError.value = ''
}

watch([tabRequestId, () => tab.value === 'payload'], ([id], [previousId]) => {
  cancelPreviews()
  if (id !== previousId) clearPreviews()
}, { flush: 'sync' })

// Parallel reads (even the ones started by this refresh) may have sampled the
// running request. Recheck once after producer completion, not on later receipts.
watch(record, (next, previous) => {
  if (previous?.result !== 'running' || !next?.result || next.result === 'running'
    || previous.request_id !== next.request_id || next.request_id !== tabRequestId.value) return
  const visible = tab.value === 'payload'
  cancelPreviews()
  clearPreviews(visible)
  if (visible) void loadCurrentTab()
}, { flush: 'sync' })

async function updatePreview<T extends { available?: boolean; sampled_running?: boolean }>(
  signal: AbortSignal, read: () => Promise<T>, value: Ref<T | null>, error: Ref<string>, fallback: string,
) {
  const current = () => previewReads.owns(signal) && previewSession === getTokenGeneration()
  // Direct links start all three reads together. Arrival order doesn't reveal
  // which record each preview sampled, and the first detail may already be final.
  const initial = initialRead()
  try {
    let next = await read()
    if (!current()) return
    if (initial && next.sampled_running === true) {
      await initial
      if (!current() || record.value?.request_id !== tabRequestId.value) return
      if (record.value.result && record.value.result !== 'running') {
        if (next.available) value.value = next
        next = await read()
        if (!current()) return
        if (next.sampled_running === true) {
          error.value = '仍是执行中的预览，请刷新重试'
          return
        }
      }
    }
    value.value = next
    error.value = ''
  } catch (err) {
    if (current()) error.value = errorMessage(err, fallback)
  }
}

function loadCurrentTab() {
  const id = tabRequestId.value
  if (!id) return
  // The active log read already targets this visit and page. Don't abort a
  // slow archive scan on every refresh; completion samples recheck themselves.
  if (tab.value === 'logs') return logsLoading.value ? undefined : loadLogs()
  if (tab.value !== 'payload' || previewSession !== getTokenGeneration()) return
  if (pendingPreviews) return pendingPreviews
  const signal = previewReads.begin()
  if (!signal) return
  // Render each preview as it arrives and share reads between polling and refresh.
  pendingPreviews = Promise.all([
    updatePreview(signal, () => operationsApi.payload(id, signal), payload, payloadError, '正文加载失败'),
    updatePreview(signal, () => operationsApi.upstream(id, signal), upstream, upstreamError, '上游快照加载失败'),
  ]).then(() => {
    if (!previewReads.owns(signal)) return
    previewReads.finish(signal)
    pendingPreviews = undefined
  })
  return pendingPreviews
}

async function refresh() {
  // Keep the tab stop during polling. aria-disabled alone doesn't block activation.
  if (loading.value) return
  // A retry must not join previews bound to a failed detail read.
  if (!record.value) {
    cancelPreviews()
    clearPreviews()
  }
  await Promise.all([load(), loadCurrentTab()])
}

// 同一轮更新中离开日志又切回，也需要接替已经作废的读取。
watch(
  () => ({ id: tabRequestId.value, tab: tab.value, visit: props.logVisit }),
  ({ id, tab, visit }, previous) => {
    if (visit !== previous?.visit) {
      enterLogs(visit)
      // A direct history jump can reuse this dialog. Don't re-read an
      // unchanged preview just because its hidden log position changed.
      if (tab !== 'logs' && previous?.id === id && previous.tab === tab) return
    }
    return loadCurrentTab()
  },
  { immediate: true },
)
usePolling(
  async () => {
    if (!props.requestId || loading.value) return
    if (record.value?.result === 'running') await refresh()
    // A finished producer can still be waiting for client delivery. Reload
    // the record without repeating the independent preview and log queries.
    else if (record.value && requestDeliveryPending(record.value)) await load()
  },
  5000,
  { immediate: false },
)
const usage = computed(() => {
  const raw = record.value?.usage || {}
  const details = raw.completion_tokens_details as Record<string, unknown> | undefined
  return {
    输入: raw.prompt_tokens,
    输出: raw.completion_tokens,
    思考: details?.reasoning_tokens,
    缓存: raw.cached_tokens,
    总计: raw.total_tokens,
  }
})
const cachedHitRateLabel = computed(() => {
  const raw = record.value?.usage || {}
  return cacheHitRate(raw.cached_tokens, raw.prompt_tokens)
})
const cacheReplayHit = computed(() => {
  return !!record.value?.events?.some(event => event.stage === 'cache_replay_hit')
})
function value(number: unknown) {
  return typeof number === 'number' ? number.toLocaleString() : '—'
}
</script>

<template>
  <Modal
    :model-value="!!requestId"
    :focus-owner="focusOwner"
    :fallback-focus="fallbackFocus"
    title="请求详情"
    :subtitle="requestId"
    max-width="4xl"
    @update:model-value="emit('close')"
  >
    <!-- Keep this sibling in place: moving the action row on a 404 drops focus. -->
    <p
      :hidden="!error"
      role="alert"
      class="rounded-lg bg-rose-50 text-rose-700 p-3 text-sm"
    >
      {{ error }}{{ error && record ? '（仍显示上次读取的请求详情）' : '' }}
    </p>
    <!-- Keep the same button when a missing record turns refresh into retry and back. -->
    <div
      v-if="record || error"
      class="flex flex-wrap items-center justify-between gap-3"
      :class="record ? 'mb-5 rounded-xl border border-slate-200 bg-slate-50/65 p-3' : 'mt-2'"
    >
      <span
        v-if="record"
        class="status-pill"
        :class="requestResultClass(record)"
      >{{ requestResultLabel(record, true)
      }}<span
        v-if="record.result === 'running'"
        class="ml-2"
      >{{ stageLabels[record.stage || ''] || record.stage }}</span></span>
      <span
        v-if="record && cacheReplayHit"
        class="status-pill bg-emerald-50 text-emerald-700 border border-emerald-200/80"
      >缓存回放命中</span>
      <div class="flex flex-wrap gap-2">
        <template v-if="record">
          <Button
            size="xs"
            @click="copy(requestId, 'id')"
          >
            <Copy class="w-3.5 h-3.5" />请求 ID
          </Button><Button
            size="xs"
            @click="copy(detailUrl, 'link')"
          >
            <ExternalLink class="w-3.5 h-3.5" />详情链接
          </Button><Button
            size="xs"
            @click="downloadJson(record, `${requestId}.json`)"
          >
            <Download class="w-3.5 h-3.5" />导出记录
          </Button>
        </template>
        <Button
          size="xs"
          :aria-disabled="loading"
          :aria-busy="loading"
          class="aria-disabled:cursor-wait aria-disabled:opacity-50"
          @click="refresh"
        >
          <RefreshCw
            class="w-3.5 h-3.5"
            :class="{ 'animate-spin': loading }"
          />{{ record ? '刷新' : '重试' }}
        </Button>
      </div>
    </div>
    <p
      v-if="!record && loading"
      class="py-12 text-center text-slate-500 text-sm"
    >
      正在加载调用详情…
    </p>
    <div
      v-if="record"
      class="space-y-5"
    >
      <div
        v-if="record.error"
        class="rounded-lg bg-rose-50 border border-rose-100 p-3 text-sm text-rose-700 break-words"
      >
        {{ record.error }}
      </div>
      <div
        class="flex flex-wrap gap-1 rounded-xl bg-slate-100 p-1"
        role="group"
        aria-label="请求详情视图"
      >
        <button
          v-for="item in tabs"
          :key="item.id"
          type="button"
          class="min-h-9 cursor-pointer rounded-lg px-2.5 py-2 text-xs whitespace-nowrap sm:px-3"
          :class="tab === item.id ? 'bg-white font-semibold text-brand-700 shadow-xs' : 'text-slate-600 hover:text-slate-900'"
          :aria-pressed="tab === item.id"
          @click="tab = item.id"
        >
          <span>{{ item.label }}</span>
          <span
            v-if="item.id === 'signature' && signatureHasRisk"
            class="inline-block w-1.5 h-1.5 rounded-full bg-rose-500 ml-1 align-middle"
          />
        </button>
      </div>
      <div
        v-if="tab === 'overview'"
        class="space-y-5"
      >
        <div
          class="rounded-xl border border-brand-100 bg-brand-50/40 p-4 grid grid-cols-1 sm:grid-cols-2 gap-4 text-sm"
        >
          <div>
            <p class="text-xs text-slate-500 mb-1">
              客户端指定的思考配置
            </p>
            <p class="break-all font-medium">
              {{ thinkingRequested }}
            </p>
          </div>
          <div>
            <p class="text-xs text-slate-500 mb-1">
              实际发送的思考配置
            </p>
            <p class="font-medium">
              {{ effectiveThinking }}
            </p>
          </div>
          <div class="sm:col-span-2 flex flex-wrap gap-x-5 gap-y-2 text-xs text-slate-600">
            <span
              v-for="(key, label) in {
                Temperature: 'temperature',
                'Top P': 'top_p',
                'Top K': 'top_k',
                '输出 Token 上限': 'max_tokens',
              }"
              :key="key"
            >{{ label }}：{{ record.effective_parameters?.[key] ?? '上游默认 / 未记录' }}</span>
          </div>
        </div>
        <!-- Compact ThoughtSignature Summary Strip -->
        <div
          v-if="sigTrace"
          class="rounded-xl border p-3.5 flex flex-wrap items-center justify-between gap-3 text-xs"
          :class="
            signatureHasRisk
              ? 'border-rose-200 bg-rose-50/60 text-rose-900'
              : sigTrace.replay.skip_fills > 0 || sigTrace.client_out.dropped > 0
                ? 'border-amber-200 bg-amber-50/60 text-amber-900'
                : 'border-slate-200 bg-slate-50/70 text-slate-700'
          "
        >
          <div class="flex flex-wrap items-center gap-x-4 gap-y-1">
            <span class="font-semibold">思维签名</span>
            <span class="font-mono">
              工具调用带签名 {{ sigTrace.client_in.fc_signed }}/{{ sigTrace.client_in.fc_total }}
              · 摘要带签名 {{ sigTrace.client_in.thought_signed }}/{{ sigTrace.client_in.thought_total }}
            </span>
            <span class="font-mono">
              回放 温{{ sigTrace.replay.warm_hits }}/冷{{ sigTrace.replay.cold_hits }}/SKIP{{ sigTrace.replay.skip_fills }}
            </span>
            <span class="font-mono">
              收发 上行{{ sigTrace.upstream_out.real_sigs }} → 返回{{ sigTrace.upstream_in.total_sigs }} → 下发{{ sigTrace.client_out.total_sigs }}
            </span>
            <span
              v-if="bareLeadTurns > 0"
              class="font-semibold text-rose-700"
              title="首 FC 裸发的轮次数（兄弟 FC 不计）"
            >
              首FC裸发 ×{{ bareLeadTurns }}
            </span>
          </div>
          <button
            type="button"
            class="text-brand-700 hover:underline font-medium cursor-pointer shrink-0"
            @click="tab = 'signature'"
          >
            查看签名详情 →
          </button>
        </div>
        <div
          class="grid grid-cols-2 gap-2 sm:grid-cols-4"
          aria-label="调用耗时"
        >
          <div
            v-for="(amount, label) in {
              首包时间: record.first_byte_ms,
              首次思考输出: record.first_thought_ms,
              首段回复时间: record.first_content_ms,
              总回复耗时: record.elapsed_ms,
            }"
            :key="label"
            class="min-w-0 rounded-xl border border-slate-200 bg-slate-50/70 p-3"
          >
            <p class="text-xs text-slate-500">
              {{ label }}
            </p>
            <p class="font-semibold tabular-nums mt-1">
              {{ duration(amount) }}
            </p>
          </div>
        </div>
        <dl class="grid grid-cols-1 gap-x-6 gap-y-4 rounded-xl border border-slate-200 p-4 text-sm sm:grid-cols-2">
          <div>
            <dt class="text-xs text-slate-500 mb-1">
              客户端模型 → 实际模型
            </dt>
            <dd class="font-mono text-xs break-all">
              {{ record.requested_model || record.model || '未解析' }} → {{ record.model || '未解析' }}
            </dd>
          </div>
          <div>
            <dt class="text-xs text-slate-500 mb-1">
              账号
            </dt>
            <dd class="break-all">
              <router-link
                v-if="record.account_id"
                :to="{ path: '/accounts', query: { account_id: record.account_id } }"
                class="text-brand-700 hover:underline"
              >
                {{ record.account_name || record.account_id }}
              </router-link><span v-else>尚未调度</span>
            </dd>
          </div>
          <div
            v-for="(item, label) in {
              开始时间: new Date(record.started_at * 1000).toLocaleString(),
              '协议 / 传输': `${protocolLabels[record.protocol || ''] || record.protocol || '未知'} / ${record.is_stream ? '流式' : '非流式'}`,
              'HTTP 状态':
                record.status_code || (record.result === 'running' ? '等待响应' : '未取得响应状态'),
              '首包 / 总耗时': `${duration(record.first_byte_ms)} / ${duration(record.elapsed_ms)}`,
              上游尝试: `${record.attempts.length} 次`,
              密钥: keyNames?.[record.key_id] || record.key_id || '匿名',
              结束原因: record.finish_reason || '—',
              代理出口: record.proxy || '直连',
              签名节点: record.signer || '—',
              接口: record.path,
            }"
            :key="label"
          >
            <dt class="text-xs text-slate-500 mb-1">
              {{ label }}
            </dt>
            <dd class="break-all">
              {{ item }}
            </dd>
          </div>
        </dl>
        <div class="grid grid-cols-2 sm:grid-cols-5 gap-2">
          <div
            v-for="(amount, label) in usage"
            :key="label"
            class="min-w-0 rounded-xl border border-slate-200 bg-slate-50/70 p-3"
          >
            <p class="text-xs text-slate-500">
              {{ label }} Token
            </p>
            <p class="font-semibold tabular-nums mt-1 text-sm">
              {{ value(amount) }}<span
                v-if="label === '缓存' && cachedHitRateLabel"
                class="ml-1 text-xs font-normal text-sky-700"
              >{{ cachedHitRateLabel }}</span>
            </p>
          </div>
        </div>
        <p class="text-xs text-slate-500">
          流式响应的 HTTP 200 表示连接已建立，最终结果以本条记录的状态为准。
        </p>
        <p class="text-xs text-slate-500">
          首包为发送给客户端的首个响应数据；首段回复为应用首次收到正文、图片或工具调用的时间。思考输出单独计时，非流式请求需等待完整响应。未提供的
          Token 显示为「—」。
        </p>
      </div>
      <ThoughtSignaturePanel
        v-else-if="tab === 'signature'"
        :trace="sigTrace"
        :request-id="requestId"
        :rejected="signatureRejected"
      />
      <div
        v-else-if="tab === 'timeline'"
        class="space-y-5"
      >
        <ol
          v-if="record.events?.length"
          class="border-l-2 border-slate-200 ml-2 space-y-4"
        >
          <li
            v-for="(event, index) in record.events"
            :key="index"
            class="relative pl-5 text-sm"
          >
            <span class="absolute w-2.5 h-2.5 rounded-full bg-brand-500 -left-1.5 top-1" />
            <div class="flex justify-between gap-3">
              <strong class="font-medium">{{ stageLabels[event.stage] || event.stage }}</strong><span
                class="text-xs text-slate-500 tabular-nums"
              >+{{ duration(event.elapsed_ms) }}</span>
            </div>
            <p class="text-slate-500 text-xs mt-1 break-words">
              {{ event.message }}<span v-if="event.account_id"> · {{ event.account_id }}</span>
            </p>
          </li>
        </ol>
        <p
          v-else
          class="text-sm text-slate-500"
        >
          此记录生成于执行时间线启用前。
        </p>
        <h3 class="text-sm font-semibold">
          上游尝试 · {{ record.attempts.length }}
        </h3>
        <div
          v-for="(attempt, index) in record.attempts"
          :key="index"
          class="p-3 border border-slate-200 rounded-lg text-sm space-y-1"
        >
          <p>
            #{{ index + 1 }} · {{ attempt.account_id || '未知账号' }} · HTTP
            {{ attempt.status_code || '未取得响应' }} · {{ duration(attempt.elapsed_ms)
            }}<span
              v-if="attempt.error_code"
              class="ml-2 text-rose-600"
            >业务错误码 {{ attempt.error_code }}</span>
          </p>
          <p class="text-xs text-slate-500 break-all">
            {{ attempt.proxy || '直连' }}
          </p>
          <p
            v-if="attempt.error"
            class="text-rose-600 text-xs break-words"
          >
            {{ attempt.error }}
          </p>
        </div>
        <p
          v-if="!record.attempts.length"
          class="text-sm text-slate-500"
        >
          尚未向上游发送请求；可结合执行阶段判断是否停在校验、选号或签名阶段。
        </p>
      </div>
      <div
        v-else-if="tab === 'payload'"
        class="space-y-4 text-sm"
      >
        <section class="rounded-xl border border-brand-200 bg-brand-50/40 p-4 space-y-3">
          <div class="flex flex-wrap items-center justify-between gap-2">
            <h3 class="font-semibold">
              客户端原始请求（酒馆 → 本程序）
            </h3>
            <div
              v-if="clientRequest"
              class="flex gap-2"
            >
              <Button
                v-if="clientRequest.body != null"
                size="xs"
                @click="copy(clientRequest.body, 'client-body')"
              >
                <Copy class="w-3.5 h-3.5" />{{ clientRequest.preview_truncated ? '复制预览' : '复制正文' }}
              </Button>
              <Button
                size="xs"
                :loading="downloads.clientId === requestId"
                :disabled="!!downloads.clientId"
                @click="downloads.downloadClient(requestId)"
              >
                <Download class="w-3.5 h-3.5" />{{ downloads.clientId && downloads.clientId !== requestId ? '其他记录下载中' : '下载客户端请求' }}
              </Button>
            </div>
          </div>
          <p
            v-if="payloadError"
            class="text-rose-600"
          >
            {{ payloadError }}
          </p>
          <p
            v-if="payload || !payloadError"
            class="text-slate-500 text-xs"
          >
            {{ payload?.note || '正在查询客户端原始请求…' }}
          </p>
          <template v-if="clientRequest">
            <p class="font-mono text-xs break-all">
              {{ clientRequest.method }} {{ clientRequest.target }} · {{ clientRequest.body_bytes.toLocaleString() }} 字节
            </p>
            <details :ref="preview.client">
              <summary class="cursor-pointer text-slate-500 text-xs">
                客户端请求头（鉴权凭据已打码）
              </summary>
              <RequestJsonPreview
                :ref="preview.clientHeaders"
                class="mt-2 rounded-lg bg-slate-950 text-slate-200 p-3 text-xs overflow-auto max-h-48 whitespace-pre-wrap break-all"
                :value="clientRequest.headers"
              />
            </details>
            <p
              v-if="!clientRequest.complete"
              class="text-amber-700 text-xs"
            >
              {{ clientRequest.truncated ? '此记录未保存完整原文，页面和下载仅包含已采集的内容。' : '请求正文未接收完整，以下仅为已收到的内容。' }}
            </p>
            <p
              v-if="clientRequest.body_encoding === 'base64'"
              class="text-amber-700 text-xs"
            >
              正文不是有效 UTF-8，已用 Base64 无损保存。
            </p>
            <p
              v-if="clientRequest.preview_truncated"
              class="text-amber-700"
            >
              页面仅显示正文开头，下载可获取完整的已采集内容。
            </p>
            <pre
              :ref="preview.body"
              class="rounded-lg bg-slate-950 text-slate-200 p-4 text-xs overflow-auto max-h-96 whitespace-pre-wrap break-all"
            >{{ clientRequest.body ?? '（正文已省略）' }}</pre>
          </template>
          <template v-else-if="payload?.available">
            <p class="text-amber-700 text-xs">
              此记录只有旧版脱敏正文，没有保留原始格式。
            </p>
            <RequestJsonPreview
              :ref="preview.legacy"
              class="rounded-lg bg-slate-950 text-slate-200 p-4 text-xs overflow-auto max-h-80 whitespace-pre-wrap break-all"
              :value="payload.payload?.body"
            />
          </template>
          <router-link
            v-else-if="payload && !payload.available"
            to="/settings"
            class="text-brand-700 hover:underline"
          >
            开启「保存客户端原始请求」以采集后续请求
          </router-link>
        </section>
        <details
          :ref="preview.snapshot"
          class="rounded-xl border border-amber-200 bg-amber-50/50 p-4 space-y-3"
        >
          <summary class="cursor-pointer font-semibold text-amber-900">
            转换后的上游请求快照（本程序 → Google）
          </summary>
          <div class="flex flex-wrap items-center justify-between gap-2">
            <h3 class="font-semibold text-amber-900">
              上游请求快照
              <span
                v-if="upstream?.captured_at"
                class="ml-2 text-xs font-normal text-amber-700"
              >{{ upstream.captured_at }}</span>
            </h3>
            <Button
              v-if="upstream?.upstream"
              size="xs"
              :loading="downloads.upstreamId === requestId"
              :disabled="!!downloads.upstreamId"
              @click="downloads.downloadUpstream(requestId)"
            >
              <Download class="w-3.5 h-3.5" />{{ downloads.upstreamId && downloads.upstreamId !== requestId ? '其他记录下载中' : '下载快照' }}
            </Button>
          </div>
          <p
            v-if="upstreamError"
            class="text-rose-600"
          >
            {{ upstreamError }}
          </p>
          <p
            v-if="upstream || !upstreamError"
            class="text-slate-500 text-xs"
          >
            {{ upstream?.note || (upstream?.upstream ? '快照包含脱敏的请求头、wire 请求体预览和上游响应样本。' : '正在查询上游交换快照…') }}
          </p>
          <template v-if="upstream?.upstream">
            <dl class="grid grid-cols-1 sm:grid-cols-2 gap-x-6 gap-y-2 text-xs">
              <div>
                <dt class="text-slate-500 mb-0.5">
                  上游端点
                </dt>
                <dd class="font-mono break-all">
                  {{ upstream.upstream.url }}
                </dd>
              </div>
              <div>
                <dt class="text-slate-500 mb-0.5">
                  响应状态 / 代理出口
                </dt>
                <dd class="font-mono break-all">
                  HTTP {{ upstream.response?.status }} / {{ upstream.proxy || '直连' }}
                </dd>
              </div>
            </dl>
            <div>
              <p class="text-slate-500 mb-1 text-xs">
                请求头（{{ Object.keys(upstream.upstream.headers).length }} 个，凭据仅保留长度）
              </p>
              <RequestJsonPreview
                :ref="preview.headers"
                class="rounded-lg bg-slate-950 text-slate-200 p-3 text-xs overflow-auto max-h-48 whitespace-pre-wrap break-all"
                :value="upstream.upstream.headers"
              />
            </div>
            <div>
              <p class="text-slate-500 mb-1 text-xs">
                wire 请求体（{{ upstream.upstream.body_bytes.toLocaleString() }} 字节，证明字段已脱敏）
              </p>
              <RequestJsonPreview
                :ref="preview.wire"
                class="rounded-lg bg-slate-950 text-slate-200 p-3 text-xs overflow-auto max-h-96 whitespace-pre-wrap break-all"
                :value="upstream.upstream.wire_body"
                :indent="1"
              />
            </div>
            <div>
              <p class="text-slate-500 mb-1 text-xs">
                上游响应样本（最多 64 KiB）
              </p>
              <pre
                :ref="preview.sample"
                class="rounded-lg bg-slate-950 p-3 text-xs overflow-auto max-h-48 whitespace-pre-wrap break-all"
                :class="
                  (upstream.success ?? ((upstream.response?.status ?? 0) >= 200 && (upstream.response?.status ?? 0) < 300))
                    ? 'text-emerald-300'
                    : 'text-rose-300'
                "
              >{{ upstream.response?.body || '（空）' }}</pre>
              <p v-if="upstream.response?.body_complete">
                下载的快照包含完整脱敏响应（Base64）。
              </p>
              <p v-else-if="upstream.response?.body_capture_reason">
                {{ upstream.response.body_encoding === 'base64'
                  ? '下载的快照包含已采集的脱敏响应前缀（Base64）。'
                  : '下载的快照包含响应样本。' }}
              </p>
            </div>
          </template>
        </details>
        <template v-if="payload?.available">
          <div>
            <h3 class="font-medium mb-2">
              返回客户端的响应正文（已脱敏）
            </h3>
            <RequestJsonPreview
              :ref="preview.response"
              class="rounded-lg bg-slate-950 text-slate-200 p-4 text-xs overflow-auto max-h-80 whitespace-pre-wrap break-all"
              :value="payload.payload?.response_body"
              missing="未采集或已省略"
            />
          </div>
          <p
            v-if="payload.payload?.response_body_truncated"
            class="text-amber-700"
          >
            响应正文超过采集上限，已省略。
          </p>
        </template>
        <details :ref="preview.usage">
          <summary class="cursor-pointer text-slate-500">
            原始用量元数据
          </summary>
          <RequestJsonPreview
            class="mt-2 p-3 bg-slate-50 rounded-lg text-xs whitespace-pre-wrap"
            :value="record.usage"
          />
        </details>
      </div>
      <div
        v-else
        class="space-y-3"
      >
        <div class="flex flex-wrap justify-between gap-2 text-xs text-slate-500">
          <span>按时间正序<template v-if="logsReady"> · {{ logPage.total }} 条</template></span><router-link
            :to="{ path: '/logs', query: { request_id: requestId } }"
            class="text-brand-700"
          >
            在运行日志中打开
          </router-link>
        </div>
        <p
          v-if="logsError"
          role="alert"
          class="text-sm text-rose-600"
        >
          {{ logsError }}{{ logsReady ? `（仍显示上次读取的第 ${logPage.page} 页）` : '' }}
        </p>
        <ArchiveNotice :page="logPage" />
        <div
          ref="logRegion"
          class="max-h-96 overflow-auto rounded-xl bg-[#11182a] px-4 py-2 font-mono text-xs whitespace-pre-wrap text-slate-200"
          tabindex="0"
          role="region"
          aria-label="关联日志内容"
          :aria-busy="logsLoading"
        >
          <LogRow
            v-for="(log, logIndex) in logPage.items"
            :key="logIndex"
            :entry="log"
            compact
          />
          <p
            v-if="!logPage.items.length"
            class="text-slate-400 py-8 text-center"
          >
            <template v-if="logsLoading">
              加载中…
            </template>
            <template v-else-if="logsError || !logsReady">
              暂时无法确认关联日志。
            </template>
            <template v-else>
              {{ logPage.partial ? '可读的归档中没有关联日志。' : '暂无关联日志。' }}
            </template>
          </p>
        </div>
        <div
          v-if="logsReady"
          class="flex justify-between items-center text-xs text-slate-500"
        >
          <span>第 {{ logPage.page }} / {{ logPages }} 页</span>
          <div class="flex gap-2">
            <!-- Native disabling would drop keyboard focus during a slow or failed turn. -->
            <Button
              v-for="delta in logDirections"
              :key="delta"
              size="xs"
              :disabled="!canTurnLogs(delta) && focusedLogDirection !== delta"
              :aria-disabled="logsLoading || !canTurnLogs(delta)"
              :aria-busy="logsLoading"
              class="aria-disabled:cursor-not-allowed aria-disabled:opacity-50"
              @focus="focusedLogDirection = delta"
              @blur="focusedLogDirection = undefined"
              @click="turnLogs(delta)"
            >
              {{ delta === -1 ? '上一页' : '下一页' }}
            </Button>
          </div>
        </div>
      </div>
    </div>
  </Modal>
</template>
