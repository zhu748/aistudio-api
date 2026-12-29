<script setup lang="ts">
import { computed, ref, shallowRef } from 'vue'
import { stringifyQuery, useLink, useRouter, type RouteLocationRaw } from 'vue-router'
import { useAccountsStore } from '@/stores/accounts.ts'
import { systemApi } from '@/api/system.ts'
import type { AccountWithStats } from '@/types/accounts.ts'
import type { TierQuotaConfig, TierQuotaMatch, TierQuotaRule, TierQuotaTierConfig } from '@/types/system.ts'
import { formatAccountTime } from '@/utils/format.ts'
import { cacheHitRate } from '@/utils/requests.ts'
import { Clock, Flame, RotateCcw, Brain, Database } from 'lucide-vue-next'

const props = defineProps<{
  account: AccountWithStats
}>()

const emit = defineEmits<{
  clearModel: [model: string]
}>()

const accounts = useAccountsStore()
const viewMode = ref<'used' | 'all'>('used')
const rulesLoading = ref(false)
const rulesError = ref('')
const tierQuotas = ref<TierQuotaConfig | null>(null)
const resetHint = ref('')

function formatTokens(n: number): string {
  if (n >= 1_000_000) return `${(n / 1_000_000).toFixed(n % 1_000_000 === 0 ? 0 : 1)}M`
  if (n >= 1_000) return `${(n / 1_000).toFixed(n % 1_000 === 0 ? 0 : 1)}K`
  return String(n)
}

function formatResetFromSeconds(secs: number): string {
  const s = Math.max(0, Math.round(secs))
  const h = Math.floor(s / 3600)
  const m = Math.floor((s % 3600) / 60)
  return `约 ${h}h${m}m 后重置`
}

const fallbackResetHint = computed(() => {
  if (resetHint.value) return resetHint.value
  try {
    const now = new Date()
    const parts = new Intl.DateTimeFormat('en-US', {
      timeZone: 'America/Los_Angeles',
      hour12: false,
      hour: '2-digit',
      minute: '2-digit',
    }).formatToParts(now)
    const hh = Number(parts.find(p => p.type === 'hour')?.value ?? '0') % 24
    const mm = Number(parts.find(p => p.type === 'minute')?.value ?? '0')
    const remMins = Math.max(1, (24 * 60) - (hh * 60 + mm))
    return `约 ${Math.floor(remMins / 60)}h${remMins % 60}m 后重置 (PT 午夜)`
  } catch {
    return 'PT 午夜重置'
  }
})

function describeRuleMatch(match: string | TierQuotaMatch | undefined): string {
  if (!match) return '—'
  if (typeof match === 'string') return match
  const parts: string[] = []
  if (Array.isArray(match.exact) && match.exact.length) parts.push(`精确: ${match.exact.join(', ')}`)
  if (Array.isArray(match.prefixes) && match.prefixes.length) parts.push(`前缀: ${match.prefixes.join(', ')}`)
  if (Array.isArray(match.contains) && match.contains.length) parts.push(`包含: ${match.contains.join(', ')}`)
  return parts.join(' / ') || '—'
}

const configuredRules = computed(() => {
  const raw = tierQuotas.value
  if (!raw) return []
  const tier = props.account.tier || 'Free'
  const matchedKey = Object.keys(raw).find(k => k.toLowerCase() === tier.toLowerCase())
  const tCfg = matchedKey ? raw[matchedKey] as TierQuotaTierConfig : undefined
  if (!tCfg || typeof tCfg !== 'object') return []
  const rows: { key: string; matchLabel: string; dailyLimit: number; dailyTokenLimit: number }[] = []
  for (const [k, v] of Object.entries(tCfg)) {
    if (k === 'default_limit' || k === 'default_token_limit' || !v || typeof v !== 'object') continue
    const rule = v as TierQuotaRule
    rows.push({
      key: k,
      matchLabel: describeRuleMatch(rule.match),
      dailyLimit: Number(rule.daily_limit || 0),
      dailyTokenLimit: Number(rule.daily_token_limit || 0),
    })
  }
  if (typeof tCfg.default_limit === 'number' && tCfg.default_limit > 0) {
    rows.push({
      key: 'default_limit（兜底）',
      matchLabel: '未命中上述规则的模型',
      dailyLimit: tCfg.default_limit,
      dailyTokenLimit: Number(tCfg.default_token_limit || 0),
    })
  }
  return rows
})

async function switchToAllRules() {
  viewMode.value = 'all'
  if (tierQuotas.value || rulesLoading.value) return
  rulesLoading.value = true
  rulesError.value = ''
  try {
    const res = await systemApi.getRotatorConfig()
    tierQuotas.value = res.tier_quotas && Object.keys(res.tier_quotas).length
      ? res.tier_quotas
      : (res.defaults?.tier_quotas ?? null)
    if (res.reset_info?.seconds_until_reset) {
      resetHint.value = `${formatResetFromSeconds(res.reset_info.seconds_until_reset)} (PT 午夜)`
    }
  } catch {
    rulesError.value = '加载参考配额规则失败，请前往「系统设置 → 调度与配额」查看'
  } finally {
    rulesLoading.value = false
  }
}

// This grid is only shown on /accounts. Its links always point to
// /requests, with no params, active state or hash. Keep a real href for
// each model, but share the router's click handling across the grid.
const router = useRouter()
const destination = shallowRef<RouteLocationRaw>('/requests')
const { navigate } = useLink({ to: destination })

function requestLink(model: string) {
  return { path: '/requests', query: { model, account_id: props.account.id } }
}

function requestHref(model: string) {
  const to = requestLink(model)
  return router.options.stringifyQuery ? router.resolve(to).href
    : router.options.history.createHref(to.path + '?' + stringifyQuery(to.query))
}

function openRequests(event: MouseEvent, model: string) {
  destination.value = requestLink(model)
  return navigate(event)
}

const modelRows = computed(() => {
  const today = props.account.today_models || {}
  return Object.entries(props.account.model_requests || {}).map(([modelKey, reqCount]) => ({
    modelKey,
    reqCount,
    detail: today[modelKey] || null,
  }))
})
</script>

<template>
  <div class="mt-3 space-y-2.5 rounded-lg border border-slate-200 bg-slate-50/80 p-2.5 sm:p-3">
    <div class="flex flex-wrap items-center justify-between gap-2 text-xs font-semibold text-slate-700">
      <div class="flex flex-wrap items-center gap-2">
        <span class="flex items-center gap-1.5">
          <Flame class="w-3.5 h-3.5 text-brand-600" />
          <span>{{ accounts.quotaUnconfirmed && account.model_requests ? '用量待核实' : '模型今日用量' }} · 本地参考额度</span>
        </span>
        <div class="inline-flex rounded-md border border-slate-200 bg-white p-0.5 text-[10px] font-medium">
          <button
            type="button"
            class="px-1.5 py-0.5 rounded cursor-pointer transition-colors"
            :class="viewMode === 'used' ? 'bg-brand-50 text-brand-700' : 'text-slate-500 hover:text-slate-700'"
            @click="viewMode = 'used'"
          >
            今日已用
          </button>
          <button
            type="button"
            class="px-1.5 py-0.5 rounded cursor-pointer transition-colors"
            :class="viewMode === 'all' ? 'bg-brand-50 text-brand-700' : 'text-slate-500 hover:text-slate-700'"
            @click="switchToAllRules"
          >
            全部已配规则
          </button>
        </div>
      </div>
      <div class="flex flex-wrap items-center gap-x-3 gap-y-0.5 font-mono text-[11px] font-normal text-slate-600 tabular-nums">
        <span class="inline-flex items-center gap-1 text-slate-500">
          <Clock class="w-3 h-3" />
          <span>{{ fallbackResetHint }}</span>
        </span>
        <span>最近活跃: {{ formatAccountTime(account.last_used) }}</span>
      </div>
    </div>

    <template v-if="viewMode === 'all'">
      <div
        v-if="rulesLoading"
        class="py-2 text-[11px] text-slate-500"
      >
        正在加载 {{ account.tier || 'Free' }} 档位参考配额规则…
      </div>
      <div
        v-else-if="rulesError"
        class="py-2 text-[11px] text-amber-700"
      >
        {{ rulesError }}
      </div>
      <div
        v-else-if="configuredRules.length"
        class="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-3 gap-2 pt-0.5"
      >
        <div
          v-for="rule in configuredRules"
          :key="rule.key"
          class="p-2.5 bg-white rounded-lg border border-slate-200/90 text-xs tabular-nums space-y-1"
        >
          <div class="flex items-center justify-between gap-1 font-mono">
            <span class="truncate text-[11px] font-semibold text-slate-800">{{ rule.key }}</span>
            <span class="shrink-0 rounded bg-slate-100 px-1.5 py-0.5 text-[10px] font-medium text-slate-700">
              {{ rule.dailyLimit }} 次/日
            </span>
          </div>
          <div
            class="text-[10px] text-slate-500 truncate"
            :title="rule.matchLabel"
          >
            {{ rule.matchLabel }}
          </div>
          <div class="text-[10px] font-mono text-slate-400">
            {{ rule.dailyTokenLimit > 0 ? `Token 上限: ${formatTokens(rule.dailyTokenLimit)}` : 'Token 上限: 未设' }}
          </div>
        </div>
      </div>
      <div
        v-else
        class="py-1 text-[11px] text-slate-500"
      >
        当前档位暂无已配置的参考配额规则（请在「系统设置 → 调度与配额」中配置或同步默认值）。
      </div>
    </template>

    <template v-else>
      <div
        v-if="modelRows.length"
        class="grid grid-cols-1 sm:grid-cols-2 lg:grid-cols-3 gap-2 pt-0.5"
      >
        <div
          v-for="{ modelKey, reqCount, detail } in modelRows"
          :key="modelKey"
          class="p-2.5 bg-white rounded-lg border border-slate-200/90 flex flex-col justify-between text-xs shadow-2xs gap-1.5 tabular-nums"
        >
          <div>
            <div class="flex flex-wrap items-center justify-between gap-1 font-mono">
              <span
                class="min-w-0 max-w-full truncate text-[11px] font-semibold text-slate-900"
                :title="modelKey"
              >
                {{ modelKey.replace(/^models\//, '') }}
              </span>
              <div class="shrink-0 flex items-center gap-1">
                <span
                  v-if="account.verification_required || account.enabled === false || account.session_expired"
                  class="text-xs"
                  :class="account.verification_required ? 'text-orange-700 font-medium' : 'text-slate-500'"
                >{{ account.verification_required ? '待验证' : account.enabled === false ? '已停用' : '凭据失效' }}</span>
                <button
                  v-else-if="account.model_cooldowns && account.model_cooldowns[modelKey]"
                  type="button"
                  class="px-1.5 py-0.5 rounded text-[10px] font-medium bg-rose-50 text-rose-700 hover:bg-rose-100 border border-rose-200 cursor-pointer flex items-center gap-0.5"
                  :title="detail?.last_limit_reason ? `${detail.last_limit_reason}${detail.shared_cooldown_from ? `（与 ${detail.shared_cooldown_from} 共享冷却）` : ''}（点击重置冷却）` : (detail?.shared_cooldown_from ? '与 ' + detail.shared_cooldown_from + ' 共享冷却，点击重置整组' : '点击重置该模型及共享配额模型的冷却')"
                  @click="emit('clearModel', modelKey)"
                >
                  <RotateCcw class="w-2.5 h-2.5" />
                  <span>{{ detail?.shared_cooldown_from ? '共享冷却' : (detail?.limit_badge || '429') }} ({{ account.model_cooldowns[modelKey] }}s)</span>
                </button>
                <span
                  v-else-if="account.model_drip_mode && account.model_drip_mode[modelKey]"
                  class="px-1.5 py-0.5 rounded text-[10px] font-semibold bg-sky-50 text-sky-700 border border-sky-200"
                  title="滴流模式下暂失粘性，连续 3 次干净成功后自动恢复粘性"
                >
                  滴流
                </span>
                <span
                  v-else-if="account.model_rate_limited && account.model_rate_limited[modelKey]"
                  class="px-1.5 py-0.5 rounded text-[10px] font-semibold bg-amber-50 text-amber-700 border border-amber-200"
                >
                  429: {{ account.model_rate_limited[modelKey] }}
                </span>
                <span
                  v-else-if="accounts.quotaUnconfirmed"
                  class="text-xs text-slate-600"
                >未知</span>
                <span
                  v-else
                  class="px-1.5 py-0.5 rounded text-[10px] font-semibold bg-emerald-50 text-emerald-700 border border-emerald-200"
                >
                  就绪
                </span>
              </div>
            </div>

            <!-- Usage & Quota Progress Bar -->
            <div
              v-if="detail"
              class="mt-2 space-y-1 font-mono text-[10px]"
            >
              <div class="flex justify-between text-slate-500">
                <span>调度调用 <strong class="text-slate-800">{{ reqCount }}</strong> / 参考
                  {{ detail.configured_quota }}</span>
                <span>{{ Math.round(detail.quota_used_percent) }}%</span>
              </div>
              <div class="w-full bg-slate-100 rounded-full h-1.5 overflow-hidden">
                <div
                  class="h-1.5 rounded-full transition-all duration-300"
                  :class="[
                    detail.quota_used_percent >= 100
                      ? 'bg-amber-500'
                      : detail.quota_used_percent >= 80
                        ? 'bg-amber-400'
                        : 'bg-brand-500',
                  ]"
                  :style="{
                    width: `${Math.min(100, Math.round(detail.quota_used_percent))}%`,
                  }"
                />
              </div>
              <div
                v-if="detail.daily_token_limit"
                class="flex justify-between text-slate-400"
              >
                <span>Token <strong class="text-slate-600">{{ formatTokens(detail.total_tokens) }}</strong> / 参考
                  {{ formatTokens(detail.daily_token_limit) }}</span>
                <span>{{ Math.round((detail.total_tokens / detail.daily_token_limit) * 100) }}%</span>
              </div>
              <div
                v-else-if="detail.total_tokens > 0"
                class="text-slate-400"
              >
                Token 已用 <strong class="text-slate-600">{{ formatTokens(detail.total_tokens) }}</strong>（未设上限）
              </div>
            </div>
            <div
              v-else
              class="mt-1.5 text-[10px] text-slate-500 font-mono"
            >
              今日调用: <strong class="text-slate-800">{{ reqCount }}</strong> 次
            </div>
          </div>

          <div
            v-if="detail"
            class="text-xs text-slate-500 flex flex-wrap gap-x-3 gap-y-1"
          >
            <span>成功 {{ detail.success }}</span><span>今日 429 {{ detail.rate_limited }}</span><span>错误 {{ detail.errors }}</span><a
              :href="requestHref(modelKey)"
              class="text-brand-700 hover:underline"
              @click="openRequests($event, modelKey)"
            >
              请求记录 ↗
            </a>
          </div>
          <!-- Token breakdown pills if available -->
          <div
            v-if="detail && (detail.reasoning_tokens > 0 || detail.cached_tokens > 0)"
            class="pt-1.5 border-t border-slate-100 flex items-center gap-1.5 flex-wrap font-mono text-[10px]"
          >
            <span
              v-if="detail.reasoning_tokens > 0"
              class="inline-flex items-center gap-0.5 text-brand-700 bg-brand-50 px-1.5 py-0.5 rounded border border-brand-200/50"
              title="思考推理 Token"
            >
              <Brain class="w-2.5 h-2.5" />
              <span>{{ detail.reasoning_tokens.toLocaleString() }}</span>
            </span>
            <span
              v-if="detail.cached_tokens > 0"
              class="inline-flex items-center gap-0.5 text-sky-700 bg-sky-50 px-1.5 py-0.5 rounded border border-sky-200/50"
              title="命中缓存 Token"
            >
              <Database class="w-2.5 h-2.5" />
              <span>{{ detail.cached_tokens.toLocaleString() }}<template v-if="cacheHitRate(detail.cached_tokens, detail.prompt_tokens)"> {{ cacheHitRate(detail.cached_tokens, detail.prompt_tokens) }}</template></span>
            </span>
          </div>
        </div>
      </div>
      <div
        v-else
        class="py-1 text-[11px] text-slate-600"
      >
        {{ account.model_requests && !accounts.quotaUnconfirmed ? '今日暂无模型调用记录' : '模型用量暂不可用' }}
      </div>
    </template>
  </div>
</template>

