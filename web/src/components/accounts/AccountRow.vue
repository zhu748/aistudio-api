<script setup lang="ts">
import { ref, computed, inject, watch } from 'vue'
import { accountClock } from './quotaReset.ts'
import type { AccountWithStats } from '@/types/accounts.ts'
import AccountActivateButton from './AccountActivateButton.vue'
import ModelQuotaGrid from './ModelQuotaGrid.vue'
import {
  CheckCircle2,
  Clock,
  RotateCcw,
  AlertCircle,
  RefreshCw,
  Globe,
  ShieldAlert,
  ExternalLink,
} from 'lucide-vue-next'
import { useAccountsStore } from '@/stores/accounts.ts'
import { AI_STUDIO_VERIFY_URL } from '@/utils/constants.ts'

const props = defineProps<{
  account: AccountWithStats
  active: boolean
  forceExpanded?: boolean
  quotaVisit?: number
  selectable?: boolean
  selected?: boolean
}>()

const emit = defineEmits<{
  delete: []
  editName: []
  editGroup: []
  clearCooldown: []
  clearModel: [model: string]
  toggleQuota: []
  select: []
  details: []
}>()

const modelsExpanded = ref(false)

watch(
  [() => props.forceExpanded, () => props.quotaVisit, () => props.account.edit_instance, () => props.account.created_at],
  ([expanded]) => { modelsExpanded.value = !!expanded },
  { immediate: true },
)

const todayRequests = computed(() => {
  const reqs = props.account.model_requests
  if (!reqs) return '—'
  return Object.values(reqs).reduce((sum, count) => sum + (Number(count) || 0), 0)
})

const modelCount = computed(() => {
  return Object.keys(props.account.model_requests || {}).length
})

const accountsStore = useAccountsStore()
const activeLabel = () => accountsStore.activeStatus === 'stale' ? '上次激活' : '当前激活'
const detectingEmail = ref(false)
const detectingTier = ref(false)
const togglingEnabled = ref(false)

const accountTier = computed(() => {
  return props.account.tier || 'Free'
})

const proxyShort = computed(() => {
  const p = props.account.proxy_url
  if (!p) return ''
  try {
    const u = new URL(p)
    return u.host
  } catch {
    return p.length > 22 ? `${p.slice(0, 22)}…` : p
  }
})

const isEnabled = computed(() => {
  return props.account.enabled !== false
})

async function handleToggleEnabled() {
  togglingEnabled.value = true
  try {
    await accountsStore.toggleAccountEnabled(props.account, !isEnabled.value)
  } finally {
    togglingEnabled.value = false
  }
}

async function handleDetectEmail() {
  detectingEmail.value = true
  try {
    await accountsStore.detectAccountEmail(props.account.id)
  } finally {
    detectingEmail.value = false
  }
}

async function handleDetectTier() {
  detectingTier.value = true
  try {
    await accountsStore.detectAccountTier(props.account.id)
  } finally {
    detectingTier.value = false
  }
}

const clearingUnsupported = ref<string | null>(null)
const unsupportedModels = computed(() => {
  const raw = props.account.unsupported_models
  if (!raw) return []
  return Object.entries(raw).map(([model, info]) => ({ model, reason: info?.reason || '该账号暂不支持此模型' }))
})

async function handleClearUnsupported(model: string) {
  clearingUnsupported.value = model
  try {
    await accountsStore.clearModelUnsupported(props.account.id, model)
  } finally {
    clearingUnsupported.value = null
  }
}

const dripModelNames = computed(() => {
  const raw = props.account.model_drip_mode
  if (!raw) return []
  return Object.entries(raw).filter(([, active]) => !!active).map(([model]) => model.replace(/^models\//, ''))
})

const clock = inject(accountClock, null)
const networkAvoidSeconds = computed(() => {
  const until = props.account.network_avoid_until
  if (typeof until !== 'number' || !Number.isFinite(until)) return 0
  return Math.max(0, Math.ceil(until - (clock?.value ?? Date.now()) / 1000))
})
</script>

<template>
  <div
    class="relative rounded-xl border bg-white px-2.5 py-3 transition-colors sm:px-3.5"
    :class="[
      account.verification_required
        ? 'border-orange-300 bg-orange-50/35'
        : !isEnabled
          ? 'border-slate-200/80 bg-slate-50/70'
          : account.session_expired
            ? 'border-rose-300 bg-rose-50/20'
            : active
              ? 'border-brand-200 bg-white ring-1 ring-brand-500/15 shadow-2xs'
              : 'border-slate-200/90 hover:border-slate-300',
    ]"
  >
    <!-- Sub-Account Blade Row -->
    <div class="account-summary flex min-w-0 flex-col justify-between gap-3 2xl:flex-row 2xl:items-center">
      <!-- Left Zone: Switch + Index + Identity + Badges -->
      <div class="flex min-w-0 items-start gap-2.5">
        <!-- 换实例时只重建复选框，避免按下鼠标或空格后松开选中新账号。 -->
        <input
          v-if="selectable"
          :key="`${account.edit_instance}:${account.created_at}`"
          type="checkbox"
          :checked="selected"
          :disabled="!!accountsStore.batchAction"
          :aria-label="`选择账号 ${account.email || account.name || account.id}`"
          class="mt-0.5 size-4 shrink-0 accent-brand-600"
          @change="emit('select')"
        >
        <!-- Enable/Disable Switch -->
        <button
          type="button"
          role="switch"
          :aria-checked="isEnabled"
          :aria-label="`启用账号 ${account.email || account.name || account.id}`"
          :disabled="togglingEnabled || !!accountsStore.batchAction"
          class="relative mt-0.5 inline-flex h-4.5 w-8 shrink-0 cursor-pointer rounded-full border-2 border-transparent transition-colors duration-200 ease-in-out focus-visible:ring-2 focus-visible:ring-brand-600 focus-visible:ring-offset-2"
          :class="[
            isEnabled ? 'bg-brand-600' : 'bg-slate-300',
            { 'opacity-50 cursor-wait': togglingEnabled },
          ]"
          title="启用或禁用此账号参与网关调度"
          @click="handleToggleEnabled"
        >
          <span
            class="pointer-events-none inline-block h-3.5 w-3.5 transform rounded-full bg-white shadow-2xs ring-0 transition duration-200 ease-in-out"
            :class="isEnabled ? 'translate-x-3.5' : 'translate-x-0'"
          />
        </button>

        <!-- User Index Badge: u/0, u/1... -->
        <span
          class="px-2 py-0.5 rounded-md text-[11px] font-mono font-bold shrink-0 tabular-nums max-w-20 truncate"
          :class="[
            account.verification_required
              ? 'bg-orange-100 text-orange-800 border border-orange-200'
              : !isEnabled
                ? 'bg-slate-200 text-slate-500'
                : account.session_expired
                  ? 'bg-rose-100 text-rose-800 border border-rose-200'
                  : active
                    ? 'bg-brand-50 text-brand-800 border border-brand-100'
                    : 'bg-slate-100 text-slate-700 border border-slate-200/80',
          ]"
        >
          u/{{ account.auth_user }}
        </span>

        <!-- 每行常驻的五个操作图标用静态单路径，避免为每个图标重复挂载组件。 -->
        <div class="min-w-0 flex-1">
          <div class="flex min-w-0 flex-wrap items-center gap-1.5">
            <button
              :id="`account-detail-${account.id}`"
              type="button"
              aria-haspopup="dialog"
              class="max-w-full min-w-0 cursor-pointer truncate rounded-sm text-left text-sm font-semibold text-slate-900 hover:text-brand-700 lg:max-w-72"
              :title="`${account.email || account.name || 'Google Account'} · 查看账号详情与最近调用`"
              @click="emit('details')"
            >
              {{ account.email || account.name || 'Google Account' }}
            </button>

            <button
              :id="`account-edit-${account.id}`"
              type="button"
              class="flex size-6 shrink-0 items-center justify-center rounded-md text-slate-500 transition-colors hover:bg-slate-100 hover:text-brand-700"
              aria-label="编辑备注名称与独立代理"
              title="编辑备注名称与独立代理"
              @click="emit('editName')"
            >
              <svg
                class="w-3 h-3 fill-none stroke-current stroke-2 [stroke-linecap:round] [stroke-linejoin:round]"
                aria-hidden="true"
                viewBox="0 0 24 24"
              >
                <path d="m3 21 1.5-5.5L17 3q1.5-1.5 3 0l1 1q1.5 1.5 0 3L8.5 19.5ZM15 5l4 4" />
              </svg>
            </button>

            <!-- Benefit Tier Badge: Free / Plus / Pro_Trial / Pro / Ultra -->
            <button
              type="button"
              class="px-1.5 py-0.5 rounded text-[10px] font-mono font-semibold shrink-0 transition-opacity hover:opacity-80 cursor-pointer border"
              :class="[
                accountTier === 'Ultra' || accountTier === 'Ultra_20X'
                  ? 'bg-sky-50 text-sky-700 border-sky-200'
                  : accountTier === 'Pro'
                    ? 'bg-amber-50 text-amber-700 border-amber-200'
                    : accountTier === 'Pro_Trial'
                      ? 'bg-orange-50 text-orange-700 border-orange-200 border-dashed'
                      : accountTier === 'Plus'
                        ? 'bg-emerald-50 text-emerald-700 border-emerald-200'
                        : 'bg-slate-100 text-slate-600 border-slate-200/80',
                { 'opacity-50 cursor-wait': detectingTier },
              ]"
              :disabled="detectingTier || !!accountsStore.batchAction"
              title="点击重新探测此子账号的订阅等级 (Free / Plus / Pro_Trial / Pro / Ultra)"
              @click="handleDetectTier"
            >
              {{ detectingTier ? '探测中…' : accountTier }}
            </button>

            <button
              type="button"
              class="inline-flex min-w-0 max-w-full items-center gap-1 rounded border border-slate-200/80 bg-slate-50 px-1.5 py-0.5 text-[11px] font-medium text-slate-600 hover:bg-slate-100"
              title="点击修改所属分组"
              aria-haspopup="dialog"
              @click="emit('editGroup')"
            >
              <svg
                class="size-2.5 shrink-0 text-slate-500 fill-none stroke-current stroke-2 [stroke-linecap:round] [stroke-linejoin:round]"
                aria-hidden="true"
                viewBox="0 0 24 24"
              >
                <path d="M3 3h9l10 10-9 9L3 12ZM7.5 7.5h.2" />
              </svg>
              <span class="min-w-0 max-w-30 truncate">{{ account.group || 'default' }}</span>
            </button>

            <!-- Per-Account Proxy Badge -->
            <span
              v-if="account.proxy_url"
              class="inline-flex items-center gap-0.5 px-1.5 py-0.5 rounded text-[10px] font-mono font-medium text-sky-700 bg-sky-50 border border-sky-200/70 shrink-0"
              :title="`独立代理: ${account.proxy_url}`"
            >
              <Globe class="w-2.5 h-2.5 text-sky-500" />
              <span>{{ proxyShort }}</span>
            </span>

            <!-- Per-Model Unsupported Isolation Badges -->
            <button
              v-for="item in unsupportedModels"
              :key="item.model"
              type="button"
              :disabled="clearingUnsupported === item.model || !!accountsStore.batchAction"
              class="inline-flex items-center gap-1 px-1.5 py-0.5 rounded text-[10px] font-mono font-medium text-rose-700 bg-rose-50 border border-rose-200/80 hover:bg-rose-100 cursor-pointer shrink-0 disabled:opacity-50"
              :title="`${item.reason} · 点击解除该模型隔离`"
              @click="handleClearUnsupported(item.model)"
            >
              <span>不支持: {{ item.model }} ×</span>
            </button>

            <span
              v-if="dripModelNames.length > 0"
              class="inline-flex items-center gap-0.5 px-1.5 py-0.5 rounded text-[10px] font-medium text-sky-700 bg-sky-50 border border-sky-200/80 shrink-0"
              :title="`滴流模式模型: ${dripModelNames.join(', ')}（暂失粘性，连续 3 次干净成功后自动退出）`"
            >
              <span>滴流中{{ dripModelNames.length > 1 ? ` ${dripModelNames.length}` : '' }}</span>
            </span>

            <span
              v-if="networkAvoidSeconds > 0"
              class="inline-flex items-center gap-0.5 px-1.5 py-0.5 rounded text-[10px] font-medium text-amber-800 bg-amber-50 border border-amber-200/80 shrink-0"
              :title="`因近期网络异常暂避粘性选择，剩余约 ${networkAvoidSeconds}s`"
            >
              <span>网络规避 {{ networkAvoidSeconds }}s</span>
            </span>

            <span
              v-if="(account.auth_errors || 0) > 0"
              class="inline-flex items-center gap-0.5 px-1.5 py-0.5 rounded text-[10px] font-medium text-rose-700 bg-rose-50 border border-rose-200/80 shrink-0"
              title="存在认证报错，粘性调度会暂让给健康账号"
            >
              <span>认证报错 {{ account.auth_errors }}</span>
            </span>
          </div>

          <div class="mt-1 flex min-w-0 flex-wrap items-center gap-x-1.5 gap-y-0.5 font-mono text-[11px] text-slate-600">
            <span
              v-if="account.email && account.name && account.name !== account.email"
              class="text-slate-500 truncate max-w-[180px]"
            >{{ account.name }} ·</span>
            <span
              v-else-if="!account.email"
              class="text-amber-700 bg-amber-50 px-1 py-px rounded text-[10px] border border-amber-200/60 shrink-0"
            >未记录邮箱</span>
            <span
              class="truncate max-w-full"
              :title="account.id"
            >ID: {{ account.id }}</span>
          </div>
        </div>
      </div>

      <!-- Right Zone: Telemetry Readout + Status Pill + Action Cluster -->
      <div class="flex min-w-0 flex-wrap items-center gap-2.5 border-t border-slate-100 pt-2.5 sm:justify-between 2xl:shrink-0 2xl:justify-end 2xl:border-0 2xl:pt-0">
        <!-- Tabular Telemetry -->
        <div
          class="flex flex-wrap items-center gap-2 text-xs tabular-nums"
          title="账号调用数含调度重试事件，最终客户端调用请查看请求记录"
        >
          <span class="text-slate-600">今日 <strong class="text-slate-900">{{ todayRequests }}</strong></span>
          <span class="text-slate-300">·</span>
          <span class="text-slate-500">累计 <strong class="text-slate-700">{{ account.requests ?? '—' }}</strong></span>
          <span class="inline-flex items-center justify-center rounded-md border border-emerald-200/70 bg-emerald-50 px-1.5 py-0.5 text-[11px] font-medium text-emerald-700 tabular-nums transition-colors">
            成功 {{ account.success ?? '—' }}
          </span>
          <span
            class="inline-flex items-center justify-center rounded-md border px-1.5 py-0.5 text-[11px] font-medium tabular-nums transition-colors"
            :class="(account.rate_limited || 0) > 0
              ? 'border-amber-200/70 bg-amber-50 text-amber-700'
              : 'border-slate-200/70 bg-slate-100 text-slate-600'"
          >
            429: {{ account.rate_limited ?? '—' }}
          </span>
        </div>

        <!-- Status Pill -->
        <div
          v-if="account.verification_required"
          class="inline-flex items-center gap-1 text-[11px] font-semibold text-orange-700 bg-orange-50 px-2 py-0.5 rounded-md border border-orange-200 whitespace-nowrap"
          title="Google 要求先完成账号验证，已自动停用；前往 aistudio.google.com/verify-account 验证后重新启用即可恢复调度"
        >
          <ShieldAlert class="w-3 h-3 text-orange-600" />
          <span>待验证</span>
        </div>
        <div
          v-else-if="!isEnabled"
          class="inline-flex items-center gap-1 text-[11px] font-medium text-slate-500 bg-slate-100 px-2 py-0.5 rounded-md border border-slate-200"
        >
          <span>已停用</span>
        </div>
        <div
          v-else-if="account.session_expired"
          class="inline-flex items-center gap-1 text-[11px] font-semibold text-rose-700 bg-rose-50 px-2 py-0.5 rounded-md border border-rose-200"
          title="该账号登录态已失效，更新凭据后可点击恢复"
        >
          <AlertCircle class="w-3 h-3 text-rose-600" />
          <span>凭据失效</span>
        </div>
        <div
          v-else-if="active && account.availability !== 'partial'"
          class="inline-flex items-center gap-1 text-[11px] font-semibold text-emerald-700 bg-emerald-50 px-2 py-0.5 rounded-md border border-emerald-200"
        >
          <CheckCircle2 class="w-3 h-3" />
          <span>{{ activeLabel() }}</span>
        </div>
        <div
          v-else-if="account.availability === 'partial' || account.is_available === false"
          class="inline-flex items-center gap-1 text-[11px] font-semibold text-amber-700 bg-amber-50 px-2 py-0.5 rounded-md border border-amber-200"
        >
          <Clock class="w-3 h-3" />
          <span>{{ active ? activeLabel() + ' · 模型冷却' : '部分模型冷却' }}</span>
        </div>
        <div
          v-else
          class="px-2 py-0.5 text-[11px] text-slate-500 bg-slate-50 border border-slate-200/70 rounded-md font-medium"
          :title="accountsStore.scheduleUnconfirmed ? '调度状态未知，请刷新' : '调度就绪，不检查本地凭据'"
        >
          {{ accountsStore.scheduleUnconfirmed ? '未知' : '就绪' }}
        </div>

        <!-- Compact Action Cluster -->
        <div class="flex min-w-0 flex-wrap items-center gap-1 2xl:border-l 2xl:border-slate-100 2xl:pl-2">
          <a
            v-if="account.verification_required"
            :href="AI_STUDIO_VERIFY_URL"
            target="_blank"
            rel="noopener noreferrer"
            class="px-2 py-1 text-[11px] font-medium text-orange-700 bg-orange-50 hover:bg-orange-100 border border-orange-200 rounded-md transition-colors inline-flex items-center gap-1 whitespace-nowrap"
            title="打开 Google AI Studio 账号验证页面，验证后重新开启左侧开关即可恢复"
          >
            <ExternalLink class="w-3 h-3" />
            <span>去验证</span>
          </a>

          <button
            v-if="account.session_expired && !account.verification_required"
            type="button"
            class="px-2 py-1 text-[11px] font-medium text-rose-700 bg-rose-50 hover:bg-rose-100 border border-rose-200 rounded-md transition-colors cursor-pointer flex items-center gap-1"
            title="解除失效状态并重新探测激活"
            @click="emit('clearCooldown')"
          >
            <RefreshCw class="w-3 h-3" />
            <span>恢复</span>
          </button>

          <AccountActivateButton
            v-if="!active && !account.session_expired && isEnabled"
            :account="account"
          />

          <button
            type="button"
            class="flex min-h-8 cursor-pointer items-center gap-1 rounded-md border px-2 text-[11px] font-medium transition-colors"
            :class="
              modelsExpanded
                ? 'text-brand-700 bg-brand-50 border-brand-200'
                : 'text-slate-500 bg-white border-slate-200/80 hover:bg-slate-50 hover:text-slate-800'
            "
            data-quota-control
            :aria-expanded="modelsExpanded"
            title="展开/收起各模型今日配额明细"
            @click="modelsExpanded = !modelsExpanded; emit('toggleQuota')"
          >
            <svg
              class="w-3 h-3 fill-none stroke-current stroke-2 [stroke-linecap:round] [stroke-linejoin:round]"
              aria-hidden="true"
              viewBox="0 0 24 24"
            >
              <path d="m12 2 10 5-10 5L2 7Zm-10 10 10 5 10-5M2 17l10 5 10-5" />
            </svg>
            <span>配额</span>
            <span
              v-if="modelCount > 0"
              class="rounded bg-slate-100 px-1 text-[10px] tabular-nums"
            >{{ modelCount }}</span>
          </button>

          <button
            type="button"
            class="flex size-8 items-center justify-center rounded-md text-slate-500 transition-colors hover:bg-slate-100 hover:text-brand-700"
            aria-label="探测真实邮箱与订阅等级"
            :class="{ 'opacity-50 cursor-not-allowed': detectingEmail }"
            title="探测真实邮箱与订阅等级"
            :disabled="detectingEmail || !!accountsStore.batchAction"
            @click="handleDetectEmail"
          >
            <svg
              class="w-3.5 h-3.5 fill-none stroke-current stroke-2 [stroke-linecap:round] [stroke-linejoin:round]"
              aria-hidden="true"
              viewBox="0 0 24 24"
            >
              <path d="M4 4h16q2 0 2 2v12q0 2-2 2H4q-2 0-2-2V6q0-2 2-2ZM2 7l10 6 10-6" />
            </svg>
          </button>

          <button
            v-if="(account.rate_limited || 0) > 0 && !account.session_expired"
            type="button"
            class="flex size-8 items-center justify-center rounded-md text-amber-700 transition-colors hover:bg-amber-50"
            aria-label="清除此账号 429 锁定"
            title="清除此账号 429 锁定"
            @click="emit('clearCooldown')"
          >
            <RotateCcw class="w-3.5 h-3.5" />
          </button>

          <button
            type="button"
            class="flex size-8 items-center justify-center rounded-md text-slate-500 transition-colors hover:bg-rose-50 hover:text-rose-700"
            aria-label="删除此子账号"
            title="删除此子账号"
            @click="emit('delete')"
          >
            <svg
              class="w-3.5 h-3.5 fill-none stroke-current stroke-2 [stroke-linecap:round] [stroke-linejoin:round]"
              aria-hidden="true"
              viewBox="0 0 24 24"
            >
              <path d="M3 6h18M9 6V3h6v3M5 6l1 15h12l1-15m-9 4v7m4-7v7" />
            </svg>
          </button>
        </div>
      </div>
    </div>

    <!-- Level 3: Per-Model Independent Quota/Rate Limits -->
    <ModelQuotaGrid
      v-if="modelsExpanded"
      :key="`${account.edit_instance}:${account.created_at}`"
      data-quota-control
      :account="account"
      @clear-model="emit('clearModel', $event)"
    />
  </div>
</template>
