<script setup lang="ts">
import { computed, watch } from 'vue'
import { Activity, ArrowRight, CalendarDays, ChartNoAxesCombined, CheckCheck, Cpu, RotateCcw, Timer } from 'lucide-vue-next'
import { useAccountsStore } from '@/stores/accounts.ts'
import { useSystemStore } from '@/stores/system.ts'
import { usePolling } from '@/composables/usePolling.ts'
import { refreshSuperseded, usePageRefresh } from '@/composables/usePageRefresh.ts'
import { dashboardTimeFormat, formatMsAsSeconds, formatPercent } from '@/components/dashboard/metricFormat.ts'
import AccountHealth from '@/components/dashboard/AccountHealth.vue'
import UsageBreakdown from '@/components/dashboard/UsageBreakdown.vue'
import ModelStatsTable from '@/components/dashboard/ModelStatsTable.vue'
import QuickApiExamples from '@/components/dashboard/QuickApiExamples.vue'
import RequestTrend from '@/components/dashboard/RequestTrend.vue'
import StatCard from '@/components/ui/StatCard.vue'
import Button from '@/components/ui/Button.vue'

const accountsStore = useAccountsStore()
const systemStore = useSystemStore()
const stats = computed(() => systemStore.stats)
const ranges = [
  { value: 'today', label: '今日' },
  { value: '24h', label: '24 小时' },
  { value: '7d', label: '7 天' },
  { value: '14d', label: '14 天' },
  { value: 'custom', label: '自定义' },
] as const
// Use the response bounds: typing custom dates does not apply them to the page.
const period = computed(() => {
  if (!stats.value) return ''
  const dateFormat = dashboardTimeFormat()
  return [stats.value.since, stats.value.until].map(time => dateFormat.format(time * 1000)).join(' 至 ')
})
const checkedAt = computed(() => systemStore.statsUpdatedAt === undefined
  ? '' : new Date(systemStore.statsUpdatedAt).toLocaleTimeString('zh-CN', { hourCycle: 'h23' }))
const successRate = computed(() => {
  const total = systemStore.totalRequests
  return formatPercent(total ? (systemStore.totalSuccess / total) * 100 : null)
})

async function handleQuickSwitch() {
  await systemStore.forceNextAccount(accountsStore.fetchDashboard)
}

async function handleQuickResetCooldown() {
  await systemStore.clearCooldown({}, accountsStore.fetchDashboard)
}

const readPool = () => accountsStore.fetchDashboard('join')
async function loadData() {
  const read = systemStore.beginStatsRead()
  const [accounts, metrics] = await Promise.all([readPool(), read.result])
  return accounts === undefined || !read.isCurrent() ? refreshSuperseded : accounts && metrics
}

const poolPollInterval = 10000
usePolling(readPool, poolPollInterval, { initialDelayMs: accountsStore.initialPoolDelay('dashboard', poolPollInterval) })
const statsPollInterval = 30000
usePolling(systemStore.fetchStats, statsPollInterval, { initialDelayMs: systemStore.initialStatsDelay(statsPollInterval) })
usePageRefresh(loadData)
watch(() => systemStore.historyGeneration, systemStore.fetchStats)
watch(
  () => systemStore.statsRange,
  (value) => {
    if (value !== 'custom') void systemStore.applyStatsRange()
  },
)
</script>

<template>
  <div class="space-y-4 sm:space-y-5">
    <div class="flex flex-wrap items-center justify-between gap-x-3 gap-y-2">
      <div>
        <h2 class="flex items-center gap-2 text-lg font-semibold">
          调用概览
          <span
            v-if="stats"
            class="inline-flex items-center gap-1.5 rounded-full bg-brand-100/80 px-2.5 py-1 text-xs font-medium text-brand-800"
          >
            <Activity class="size-3.5" />
            {{ stats.active }} 正在执行
          </span>
        </h2>
        <p
          v-if="stats"
          class="text-xs tabular-nums text-slate-500"
        >
          {{ systemStore.loading ? '统计更新中，暂显上次结果' : `统计读取于 ${checkedAt}` }}
        </p>
      </div>
      <div
        role="group"
        aria-label="统计时间范围"
        class="hidden gap-1 rounded-xl border border-slate-200 bg-white p-1 text-xs font-medium sm:flex"
      >
        <button
          v-for="range in ranges"
          :key="range.value"
          type="button"
          :aria-pressed="systemStore.statsRange === range.value"
          class="inline-flex items-center gap-1.5 rounded-lg px-3 py-2 transition-colors"
          :class="systemStore.statsRange === range.value ? 'bg-brand-600 text-white' : 'text-slate-600 hover:bg-slate-50'"
          @click="systemStore.statsRange = range.value"
        >
          <CalendarDays
            v-if="range.value === 'custom'"
            class="size-3.5"
          />
          {{ range.label }}
        </button>
      </div>
      <select
        v-model="systemStore.statsRange"
        aria-label="统计时间范围"
        class="field-input sm:hidden"
      >
        <option
          v-for="range in ranges"
          :key="range.value"
          :value="range.value"
        >
          {{ range.label }}
        </option>
      </select>
    </div>
    <form
      v-if="systemStore.statsRange === 'custom'"
      class="surface-card flex flex-wrap items-end gap-3 p-4"
      @submit.prevent="systemStore.applyStatsRange()"
    >
      <label class="field-label grow">
        统计开始时间
        <input
          v-model="systemStore.customSince"
          type="datetime-local"
          class="field-input"
        >
      </label>
      <label class="field-label grow">
        统计结束时间
        <input
          v-model="systemStore.customUntil"
          type="datetime-local"
          class="field-input"
        >
      </label>
      <Button
        type="submit"
        variant="primary"
      >
        查询
      </Button>
      <p
        v-if="systemStore.statsRangeError"
        role="alert"
        class="w-full text-sm text-rose-700"
      >
        {{ systemStore.statsRangeError }}
      </p>
    </form>
    <p
      v-if="systemStore.statsError"
      role="alert"
      class="rounded-xl bg-rose-50 p-3 text-sm text-rose-700 wrap-anywhere"
    >
      {{ systemStore.statsError }}{{ stats ? ' · 当前展示上次成功获取的数据。' : '' }}
    </p>
    <p
      v-if="stats && !stats.history_enabled"
      class="rounded-xl bg-amber-50 p-3 text-sm text-amber-800"
    >
      请求历史采集已关闭，无法读取已保存的记录或生成调用统计。
    </p>
    <template v-if="stats">
      <dl class="grid grid-cols-2 gap-3 sm:gap-4 xl:grid-cols-4">
        <StatCard
          label="总调用数"
          :icon="ChartNoAxesCombined"
          tone="violet"
          :value="stats.totals.requests.toLocaleString()"
        >
          <span>重试占比 {{ formatPercent(stats.totals.retry_rate) }}</span>
          <span>上游尝试 {{ (stats.totals.attempts || 0).toLocaleString() }} 次</span>
        </StatCard>
        <StatCard
          label="调用成功率"
          :icon="CheckCheck"
          tone="green"
          :value="successRate"
        >
          <span class="text-emerald-700">成功 {{ stats.totals.success.toLocaleString() }}</span>
          <span :class="{ 'text-rose-700': stats.totals.errors }">异常 {{ stats.totals.errors.toLocaleString() }}</span>
          <span :class="{ 'text-amber-700': stats.totals.rate_limited }">429 限流 {{ stats.totals.rate_limited.toLocaleString() }}</span>
        </StatCard>
        <StatCard
          label="Token 总量"
          :icon="Cpu"
          tone="blue"
          :value="stats.totals.total_tokens.toLocaleString()"
        >
          <span>输入 {{ stats.totals.prompt_tokens.toLocaleString() }}</span>
          <span>输出 {{ stats.totals.completion_tokens.toLocaleString() }}</span>
        </StatCard>
        <StatCard
          label="总耗时 P95"
          :icon="Timer"
          tone="orange"
          :value="formatMsAsSeconds(stats.totals.latency_p95_ms)"
        >
          首包 P50 {{ formatMsAsSeconds(stats.totals.first_byte_p50_ms) }}
        </StatCard>
      </dl>
      <div class="flex flex-wrap justify-between gap-2 text-xs leading-relaxed text-slate-500">
        <p class="flex items-center gap-1.5">
          <CalendarDays class="size-3.5 shrink-0" />
          {{ period }}
        </p>
        <p class="flex gap-3 tabular-nums">
          <span>思考 Token {{ (stats.totals.reasoning_tokens || 0).toLocaleString() }}</span>
          <span>缓存 Token {{ (stats.totals.cached_tokens || 0).toLocaleString() }}</span>
        </p>
        <Button
          v-if="stats.totals.rate_limited > 0"
          size="xs"
          variant="outline"
          :loading="systemStore.resettingCooldown"
          title="清除所有账号的 429 冷却锁定"
          @click="handleQuickResetCooldown"
        >
          <RotateCcw
            v-if="!systemStore.resettingCooldown"
            class="size-3.5"
          />重置全部冷却
        </Button>
      </div>
    </template>
    <div class="grid gap-4 sm:gap-5 min-[1180px]:grid-cols-[minmax(0,2fr)_minmax(310px,1fr)]">
      <RequestTrend
        v-if="stats"
        :stats="stats"
      />
      <p
        v-else
        role="status"
        class="surface-card grid min-h-52 place-items-center text-sm text-slate-500"
      >
        {{ systemStore.loading ? '正在加载调用统计…' : '暂时无法读取调用统计，请重试。' }}
      </p>
      <AccountHealth @switch="handleQuickSwitch" />
    </div>
    <template v-if="stats">
      <ModelStatsTable
        :stats="stats.models"
        :since="stats.since"
        :until="stats.until"
      />
      <div class="grid gap-5 xl:grid-cols-2">
        <UsageBreakdown
          :stats="stats"
          by="accounts"
        />
        <UsageBreakdown
          :stats="stats"
          by="keys"
        />
      </div>
      <p class="text-xs leading-relaxed text-slate-500">
        统计来自保留期内已有最终结果的请求（最多 {{ stats.history_days || 14 }} 天）。等待交付的调用及其用量暂不计入统计，点击查看记录时仍可看到这些调用。清空历史也会清除相应统计。
      </p>
    </template>
    <details class="surface-card group p-5">
      <summary class="flex list-none items-center justify-between font-semibold">
        API 接入示例
        <ArrowRight class="size-4 text-brand-600 transition-transform group-open:rotate-90" />
      </summary>
      <div class="mt-5">
        <QuickApiExamples />
      </div>
    </details>
  </div>
</template>
