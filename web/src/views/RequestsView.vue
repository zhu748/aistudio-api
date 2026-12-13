<script setup lang="ts">
import { computed, onMounted, onUnmounted, ref, watch } from 'vue'
import { useRoute, useRouter } from 'vue-router'
import { Download, RefreshCw, Search, Trash2, Pause, Play, SlidersHorizontal } from 'lucide-vue-next'
import { operationsApi, type RequestSummary } from '@/api/operations.ts'
import RequestDetail from '@/components/RequestDetail.vue'
import Button from '@/components/ui/Button.vue'
import { usePolling } from '@/composables/usePolling.ts'
import { refreshSuperseded, usePageRefresh } from '@/composables/usePageRefresh.ts'
import { useConfirm } from '@/composables/useConfirm.ts'
import { useToastStore } from '@/stores/toast.ts'
import {
  duration,
  resultClass,
  resultLabels,
  protocolLabels,
  stageLabels,
  downloadBlob,
} from '@/utils/requests.ts'
import { historyTimeBound, localHistoryMinute } from '@/utils/requestTimeBounds.ts'
import { errorMessage } from '@/utils/errors.ts'
import { useReadOwner } from '@/composables/useReadOwner.ts'
import { requestListPageSize, useRequestListPager } from './useRequestListPager.ts'

const route = useRoute()
const router = useRouter()
const toast = useToastStore()
const { confirm } = useConfirm()
const active = ref<RequestSummary[]>([])
const loading = ref(false)
const exporting = ref(false)
const error = ref('')
const activeError = ref('')
const autoRefresh = ref(true)
const advanced = ref(false)
const updatedAt = ref('')
const options = ref<Awaited<ReturnType<typeof operationsApi.options>> | null>(null)
const filters = ref({
  search: '',
  model: '',
  account_id: '',
  key_id: '',
  result: '',
  protocol: '',
  since: '',
  until: '',
  retried: '',
  min_elapsed_ms: '',
})
const filterKeys = Object.keys(filters.value) as (keyof typeof filters.value)[]
const appliedFilters = computed(() => {
  const result: Record<string, string> = {}
  for (const key of filterKeys) {
    const value = route.query[key]
    if (typeof value === 'string' && value) result[key] = value
  }
  return result
})
const submitted = computed(() => ({
  page: Math.max(1, Math.floor(Number(route.query.page) || 1)),
  scope: JSON.stringify(appliedFilters.value),
}))
const { displayed, pages, sameFilters, accept, target, turn, loadRoute } = useRequestListPager<RequestSummary>(
  () => submitted.value,
  (page) => router.replace({ query: { ...route.query, page: String(page) } }),
  load,
)
const rows = computed(() => displayed.value?.items ?? [])
const total = computed(() => displayed.value?.total ?? 0)
const selectedId = computed(() => (typeof route.query.request_id === 'string' ? route.query.request_id : ''))
const selectedTab = computed(() => (typeof route.query.tab === 'string' ? route.query.tab : ''))
const historyReads = useReadOwner()
const optionReads = useReadOwner()
const activeReads = useReadOwner()
let pendingActive: Promise<boolean> | undefined

// Active rows are filtered locally, so changing the history URL does not require another GET.
async function readActive(): Promise<boolean> {
  if (pendingActive) return pendingActive
  const signal = activeReads.begin()
  if (!signal) return false
  pendingActive = operationsApi.active(signal)
    .then(response => {
      if (!activeReads.owns(signal)) return false
      active.value = response.items
      activeError.value = ''
      return true
    }, err => {
      if (activeReads.owns(signal)) activeError.value = errorMessage(err, '执行状态加载失败')
      return false
    })
    .finally(() => {
      activeReads.finish(signal)
      pendingActive = undefined
    })
  return pendingActive
}

function params() {
  return new URLSearchParams({
    page: String(submitted.value.page), page_size: String(requestListPageSize), ...appliedFilters.value,
  })
}
// 这个信号只决定是否反馈本次刷新，不取消共享数据的独立读取。
let currentRefresh: AbortController | null = null
function abandonRefresh() {
  currentRefresh?.abort()
  currentRefresh = null
}

async function load(feedback?: AbortSignal): Promise<boolean> {
  if (feedback?.aborted) return false
  if (feedback !== currentRefresh?.signal) abandonRefresh()
  const signal = historyReads.begin()
  if (!signal) return false
  const isLatest = () => historyReads.owns(signal)
  const { scope } = submitted.value
  loading.value = true
  const [historyOk, activeOk] = await Promise.all([readHistory(), readActive()])
  if (isLatest()) {
    historyReads.finish(signal)
    loading.value = false
  }
  return historyOk && activeOk

  async function readHistory() {
    try {
      const response = await operationsApi.requests(params(), signal)
      if (!isLatest()) return false
      const ok = await accept(response, scope, feedback)
      if (ok && isLatest()) {
        error.value = ''
        updatedAt.value = new Date().toLocaleTimeString()
      }
      return ok
    } catch (err) {
      if (isLatest()) error.value = errorMessage(err, '请求历史加载失败')
      return false
    }
  }
}

async function apply() {
  const query: Record<string, string> = {}
  for (const key of filterKeys) {
    const draft = filters.value[key].trim()
    const value = key === 'since' || key === 'until' ? historyTimeBound(draft, route.query[key]) : draft
    if (value) query[key] = value
  }
  if (query.since && query.until && Number(query.since) > Number(query.until)) {
    toast.error('开始时间不能晚于结束时间')
    return
  }
  const previous = route.fullPath
  await router.replace({ path: '/requests', query })
  if (route.fullPath === previous) await load()
}
async function reset() {
  const previous = route.fullPath
  await router.replace({ path: '/requests', query: {} })
  if (route.fullPath === previous) await load()
}
function showDetail(row: RequestSummary) {
  void router.replace({ query: { ...route.query, request_id: row.request_id } })
}
function closeDetail() {
  const query = { ...route.query }
  delete query.request_id
  delete query.tab
  void router.replace({ query })
}
async function exportRows() {
  exporting.value = true
  try {
    const response = await operationsApi.exportRequests(params())
    downloadBlob(response.blob, `requests-${new Date().toISOString().slice(0, 10)}.json`)
    if (response.truncated) {
      toast.warning(`导出不完整，已下载 ${response.count} / ${response.total} 条记录`)
    } else {
      toast.success(`已导出 ${response.count} / ${response.total} 条记录`)
    }
  } catch (err) {
    toast.error(errorMessage(err, '导出失败'))
  } finally {
    exporting.value = false
  }
}
async function clear() {
  if (!(await confirm('清空全部已完成请求历史和对应统计？执行中的调用会保留。此操作无法恢复。'))) return
  try {
    await operationsApi.clearRequests()
    await load()
    toast.success('已清空已完成请求历史')
  } catch (err) {
    toast.error(errorMessage(err, '清空失败'))
  }
}
const visibleActive = computed(() =>
  active.value.filter((row) => {
    if (route.query.result) return false
    const model = row.model || row.requested_model || ''
    if (
      route.query.model &&
      model.replace(/^models\//, '') !==
        (route.query.model === '__unknown__' ? '' : String(route.query.model).replace(/^models\//, ''))
    )
      return false
    if (
      route.query.account_id &&
      row.account_id !== (route.query.account_id === '__unassigned__' ? '' : route.query.account_id)
    ) return false
    if (
      route.query.key_id &&
      row.key_id !== (route.query.key_id === '__anonymous__' ? '' : route.query.key_id)
    ) return false
    if (route.query.protocol && row.protocol !== route.query.protocol) return false
    if (route.query.since && row.started_at < Number(route.query.since)) return false
    if (route.query.until && row.started_at > Number(route.query.until)) return false
    if (route.query.retried === 'true' && row.attempt_count < 2) return false
    if (route.query.min_elapsed_ms && (row.elapsed_ms || 0) < Number(route.query.min_elapsed_ms)) return false
    return (
      !route.query.search ||
      `${row.request_id} ${row.model} ${row.account_id} ${row.account_name || ''} ${row.key_id}`
        .toLowerCase()
        .includes(String(route.query.search).toLowerCase())
    )
  }),
)
watch(
  () => JSON.stringify([...filterKeys, 'page'].map((key) => route.query[key] || '')),
  () => {
    for (const key of filterKeys) {
      const value = typeof route.query[key] === 'string' ? String(route.query[key]) : ''
      filters.value[key] = (key === 'since' || key === 'until') && value ? localHistoryMinute(value) : value
    }
    if (filters.value.since || filters.value.until || filters.value.protocol || filters.value.key_id)
      advanced.value = true
    void loadRoute()
  },
  { immediate: true },
)
async function loadOptions(feedback?: AbortSignal): Promise<boolean> {
  const signal = optionReads.begin()
  if (!signal) return false
  try {
    const response = await operationsApi.options(signal)
    if (!optionReads.owns(signal)) return false
    options.value = response
    return true
  } catch {
    if (optionReads.owns(signal) && !feedback?.aborted) toast.error('筛选选项加载失败，可继续输入 ID 查询')
    return false
  } finally {
    optionReads.finish(signal)
  }
}

async function refresh(): Promise<boolean | typeof refreshSuperseded> {
  abandonRefresh()
  const owner = new AbortController()
  currentRefresh = owner
  const { signal } = owner
  const abandoned = new Promise<typeof refreshSuperseded>(resolve =>
    signal.addEventListener('abort', () => resolve(refreshSuperseded), { once: true }),
  )
  try {
    return await Promise.race([
      abandoned,
      Promise.all([load(signal), loadOptions(signal)]).then(([requestsOk, optionsOk]) => requestsOk && optionsOk),
    ])
  } finally {
    if (currentRefresh === owner) currentRefresh = null
  }
}

onMounted(() => {
  void loadOptions()
})
onUnmounted(abandonRefresh)
usePolling(
  () => {
    if (autoRefresh.value && !loading.value && !currentRefresh) return load()
  },
  10000,
  { immediate: false },
)
usePageRefresh(refresh)
</script>

<template>
  <div class="space-y-4">
    <div class="surface-card rounded-xl p-5 flex flex-wrap justify-between gap-3">
      <div>
        <h2 class="text-base font-semibold">
          请求记录 <span class="text-brand-700 tabular-nums ml-2">{{ total.toLocaleString() }}</span>
        </h2>
        <p class="text-xs text-slate-500 mt-1">
          每次调用保留一条最终记录 · {{ options?.history_days || 14 }} 天保留期<span v-if="updatedAt">
            · 更新于 {{ updatedAt }}</span>
        </p>
      </div>
      <div class="flex flex-wrap items-center gap-2">
        <Button
          :loading="loading"
          @click="refresh"
        >
          <RefreshCw class="w-3.5 h-3.5" />刷新
        </Button><Button
          :loading="exporting"
          @click="exportRows"
        >
          <Download class="w-3.5 h-3.5" />导出
        </Button><Button @click="autoRefresh = !autoRefresh">
          <Pause
            v-if="autoRefresh"
            class="w-3.5 h-3.5"
          /><Play
            v-else
            class="w-3.5 h-3.5"
          />{{ autoRefresh ? '自动刷新' : '已暂停' }}
        </Button>
        <details class="relative">
          <summary class="text-sm px-2 cursor-pointer text-slate-500">
            更多
          </summary>
          <div
            class="absolute right-0 top-8 z-10 p-2 rounded-lg bg-white shadow-lg border border-slate-200 whitespace-nowrap"
          >
            <Button
              variant="danger"
              @click="clear"
            >
              <Trash2 class="w-3.5 h-3.5" />清空已完成记录
            </Button>
          </div>
        </details>
      </div>
    </div>
    <p
      v-if="options && !options.enabled"
      class="bg-amber-50 text-amber-800 rounded-lg p-3 text-sm"
    >
      请求历史采集已关闭，新的调用结束后不会保存。执行中状态仍可查看。
    </p>
    <form
      class="surface-card rounded-xl p-4 space-y-4"
      @submit.prevent="apply"
    >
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
        ><datalist id="request-models">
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
        ><datalist id="request-accounts">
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
        v-if="advanced"
        class="grid grid-cols-1 sm:grid-cols-2 xl:grid-cols-4 gap-3 pt-3 border-t border-slate-100"
      >
        <label class="field-label">开始时间<input
          v-model="filters.since"
          type="datetime-local"
          class="field-input"
        ></label><label class="field-label">结束时间<input
          v-model="filters.until"
          type="datetime-local"
          class="field-input"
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
        ><datalist id="request-keys">
          <option
            v-for="item in options?.keys"
            :key="item"
            :value="item"
          >
            {{ options?.key_names[item] || item }}
          </option>
        </datalist></label>
      </div>
      <div class="flex flex-wrap items-center justify-between gap-3">
        <div class="flex flex-wrap gap-4 items-center text-xs text-slate-600">
          <label class="flex gap-1.5 items-center"><input
            v-model="filters.retried"
            type="checkbox"
            true-value="true"
            false-value=""
            class="accent-brand-600"
          >有重试</label><label class="flex gap-1.5 items-center"><input
            v-model="filters.min_elapsed_ms"
            type="checkbox"
            true-value="30000"
            false-value=""
            class="accent-brand-600"
          >慢请求 ≥ 30s</label><button
            type="button"
            class="inline-flex gap-1 items-center text-slate-500 cursor-pointer"
            @click="advanced = !advanced"
          >
            <SlidersHorizontal class="w-3.5 h-3.5" />{{ advanced ? '收起筛选' : '更多筛选' }}
          </button>
        </div>
        <div class="flex gap-2">
          <Button @click="reset">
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
    <section
      v-if="visibleActive.length"
      class="rounded-xl border border-sky-200 bg-sky-50/60 p-4 space-y-3"
    >
      <h3 class="font-semibold text-sm text-sky-800">
        正在执行 · {{ visibleActive.length }}
      </h3>
      <button
        v-for="row in visibleActive"
        :key="row.request_id"
        class="w-full text-left rounded-lg bg-white border border-sky-100 p-3 flex flex-wrap items-center justify-between gap-2 cursor-pointer"
        @click="showDetail(row)"
      >
        <span class="text-sm font-medium break-all">{{ row.model || row.requested_model || '正在解析模型'
        }}<span class="text-slate-400 font-normal text-xs ml-2">{{
          row.account_name || row.account_id || '等待调度'
        }}</span></span><span class="text-xs text-sky-700">{{ stageLabels[row.stage || ''] || row.stage }} · {{ duration(row.elapsed_ms) }} ·
          {{ row.attempt_count }} 次尝试</span>
      </button>
    </section>
    <div class="surface-card rounded-xl overflow-hidden">
      <div class="hidden md:block overflow-x-auto">
        <table class="w-full text-sm text-left whitespace-nowrap">
          <thead class="bg-slate-50 text-xs text-slate-500">
            <tr>
              <th class="p-4">
                时间 / 请求 ID
              </th>
              <th class="p-3">
                模型 / 协议
              </th>
              <th class="p-3">
                账号
              </th>
              <th class="p-3">
                结果 / HTTP
              </th>
              <th class="p-3 text-right">
                首包 / 总耗时
              </th>
              <th class="p-3 text-right">
                尝试 / Token
              </th>
              <th class="p-4" />
            </tr>
          </thead>
          <tbody class="divide-y divide-slate-100">
            <tr
              v-for="row in rows"
              :key="row.request_id"
              class="hover:bg-slate-50/70"
            >
              <td class="p-4 text-xs">
                {{ new Date(row.started_at * 1000).toLocaleString() }}
                <div
                  class="text-slate-400 font-mono mt-1"
                  :title="row.request_id"
                >
                  {{ row.request_id.slice(0, 16) }}…
                </div>
              </td>
              <td class="p-3">
                <div class="font-mono text-xs">
                  {{ row.model || '未解析' }}
                </div>
                <div class="text-xs text-slate-400 mt-1">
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
                  :class="resultClass(row.result)"
                >{{ resultLabels[row.result] || row.result }}</span><span
                  class="text-xs text-slate-400 ml-2"
                >{{ row.status_code || '—' }}</span>
              </td>
              <td class="p-3 text-right text-xs tabular-nums">
                {{ duration(row.first_byte_ms) }} / {{ duration(row.elapsed_ms) }}
              </td>
              <td class="p-3 text-right text-xs tabular-nums">
                {{ row.attempt_count }} 次
                <div class="text-slate-400 mt-1">
                  {{ row.total_tokens ?? '—' }}
                </div>
              </td>
              <td class="p-4">
                <Button
                  size="xs"
                  @click="showDetail(row)"
                >
                  查看
                </Button>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
      <div class="md:hidden divide-y divide-slate-100">
        <button
          v-for="row in rows"
          :key="row.request_id"
          class="w-full p-4 text-left space-y-3 cursor-pointer hover:bg-slate-50"
          @click="showDetail(row)"
        >
          <div class="flex justify-between items-start gap-3">
            <span class="text-sm font-medium font-mono break-all">{{ row.model || '未解析模型' }}</span><span
              class="status-pill shrink-0"
              :class="resultClass(row.result)"
            >{{ resultLabels[row.result] || row.result }}</span>
          </div>
          <p class="text-xs text-slate-500 truncate">
            {{ row.account_name || row.account_id || '未调度' }}
          </p>
          <div class="flex flex-wrap justify-between gap-2 text-xs text-slate-500">
            <span>{{ new Date(row.started_at * 1000).toLocaleString() }}</span><span>{{ duration(row.elapsed_ms) }} · {{ row.attempt_count }} 次尝试 ·
              {{ row.total_tokens ?? '—' }} Token</span>
          </div>
        </button>
      </div>
      <div
        v-if="!rows.length"
        class="p-12 text-center text-slate-400 text-sm"
      >
        {{ loading ? '正在加载请求记录…' : !sameFilters ? '尚未取得当前筛选的请求记录' : '当前筛选条件下暂无已完成请求' }}
      </div>
      <div
        class="flex flex-wrap justify-between items-center gap-2 p-4 border-t border-slate-100 text-xs text-slate-500"
      >
        <span v-if="displayed">第 {{ displayed.page }} / {{ pages }} 页 · 每页 {{ requestListPageSize }} 条<span v-if="!sameFilters">（上次筛选结果）</span></span>
        <span v-else>每页 {{ requestListPageSize }} 条</span>
        <div class="flex gap-2">
          <Button
            :disabled="loading || target(-1) === null"
            @click="turn(-1)"
          >
            上一页
          </Button><Button
            :disabled="loading || target(1) === null"
            @click="turn(1)"
          >
            下一页
          </Button>
        </div>
      </div>
    </div>
    <RequestDetail
      :request-id="selectedId"
      :initial-tab="selectedTab"
      :key-names="options?.key_names"
      @close="closeDetail"
    />
  </div>
</template>
