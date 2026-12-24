<script setup lang="ts">
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue'
import { systemApi } from '@/api/system.ts'
import { useToastStore } from '@/stores/toast.ts'
import type { CookieKeepaliveConfig, CookieKeepaliveSnapshot } from '@/types/keepalive.ts'
import SettingsCardHeader from './SettingsCardHeader.vue'
import Button from '@/components/ui/Button.vue'
import ConfigSwitch from '@/components/config/ConfigSwitch.vue'
import {
  RefreshCw,
  Save,
  ShieldAlert,
  ShieldCheck,
  Clock,
  AlertCircle,
} from 'lucide-vue-next'

const props = defineProps<{ visible: boolean }>()
const emit = defineEmits<{ saved: [] }>()
const toast = useToastStore()

const loading = ref(false)
const saving = ref(false)
const runningManual = ref(false)
const error = ref('')
const snapshot = ref<CookieKeepaliveSnapshot | null>(null)
const config = ref<CookieKeepaliveConfig | null>(null)
const draftEnabled = ref(true)
const draftInterval = ref<string | number>('15')
const draftAllowRotate = ref(true)

let abortCtl: AbortController | null = null
let pollTimer: number | null = null

const envOverrides = computed(() => config.value?.env_overrides || {})
const hasEnvOverride = computed(() => Object.keys(envOverrides.value).length > 0)
const parsedInterval = computed(() => {
  const raw = String(draftInterval.value ?? '').trim()
  if (!/^\d+$/.test(raw)) return undefined
  const n = Number.parseInt(raw, 10)
  return Number.isFinite(n) && n >= 1 && n <= 1440 ? n : undefined
})
const dirty = computed(() => {
  if (!config.value) return false
  return draftEnabled.value !== config.value.enabled
    || parsedInterval.value !== config.value.interval_minutes
    || draftAllowRotate.value !== config.value.allow_direct_rotate
})
const canSave = computed(() => !!config.value && !saving.value && parsedInterval.value !== undefined && dirty.value)

function applyConfig(cfg: CookieKeepaliveConfig) {
  config.value = cfg
  draftEnabled.value = cfg.enabled
  draftInterval.value = String(cfg.interval_minutes)
  draftAllowRotate.value = cfg.allow_direct_rotate
}

async function load(refreshConfig = true) {
  if (abortCtl) abortCtl.abort()
  const ctl = new AbortController()
  abortCtl = ctl
  loading.value = true
  error.value = ''
  try {
    const [status, cfg] = await Promise.all([
      systemApi.getCookieKeepaliveStatus(ctl.signal),
      refreshConfig ? systemApi.getCookieKeepaliveConfig(ctl.signal) : Promise.resolve(config.value),
    ])
    if (ctl.signal.aborted) return
    snapshot.value = status
    if (cfg) applyConfig(cfg)
    else applyConfig(status.config)
  } catch (err) {
    if (ctl.signal.aborted) return
    error.value = err instanceof Error ? err.message : '无法读取 Cookie 保活状态'
  } finally {
    if (!ctl.signal.aborted) loading.value = false
  }
}

async function save() {
  if (!canSave.value || parsedInterval.value === undefined) return
  saving.value = true
  error.value = ''
  try {
    const next = await systemApi.updateCookieKeepaliveConfig({
      enabled: draftEnabled.value,
      interval_minutes: parsedInterval.value,
      allow_direct_rotate: draftAllowRotate.value,
      base_revision: config.value?.yaml_revision,
    })
    applyConfig(next)
    emit('saved')
    toast.success(next.enabled ? 'Cookie 自动保活已保存并生效' : 'Cookie 自动保活已暂停')
    await load(false)
  } catch (err) {
    error.value = err instanceof Error ? err.message : '保存 Cookie 保活配置失败'
    toast.error(error.value)
  } finally {
    saving.value = false
  }
}

async function runNow() {
  if (runningManual.value || snapshot.value?.running) return
  runningManual.value = true
  error.value = ''
  try {
    const res = await systemApi.runCookieKeepalive({ force: false })
    if (res.error) {
      toast.warning(res.error)
    } else {
      toast.success(`续期完成：成功 ${res.ok_count}，跳过 ${res.skipped_count}，失败 ${res.failed_count}，更新 ${res.changed_count}`)
    }
    await load(false)
  } catch (err) {
    error.value = err instanceof Error ? err.message : '手动触发 Cookie 续期失败'
    toast.error(error.value)
  } finally {
    runningManual.value = false
  }
}

function stopPoll() {
  if (pollTimer !== null) {
    window.clearInterval(pollTimer)
    pollTimer = null
  }
}

function startPoll() {
  stopPoll()
  pollTimer = window.setInterval(() => {
    if (props.visible && !document.hidden && !saving.value && !runningManual.value) {
      void load(false)
    }
  }, 15000)
}

watch(() => props.visible, (visible) => {
  if (visible) {
    void load(true)
    startPoll()
  } else {
    stopPoll()
  }
})

onMounted(() => {
  if (props.visible) {
    void load(true)
    startPoll()
  }
})

onBeforeUnmount(() => {
  stopPoll()
  if (abortCtl) abortCtl.abort()
})
</script>

<template>
  <div class="surface-card rounded-2xl p-4 sm:p-5 space-y-5">
    <SettingsCardHeader
      title="Cookie 自动保活与续期"
      description="按间隔自动执行 RotateCookies + 页面预热探活（捕获 Set-Cookie），支持同会话去重与代次防覆盖；不会清空 429 冷却或滴灌状态"
      :icon="ShieldCheck"
    >
      <template #actions>
        <span
          class="inline-flex items-center gap-1 px-2 py-0.5 rounded-md text-[11px] font-semibold border"
          :class="snapshot?.running
            ? 'bg-sky-50 text-sky-700 border-sky-200'
            : config?.enabled
              ? 'bg-emerald-50 text-emerald-700 border-emerald-200'
              : 'bg-slate-50 text-slate-500 border-slate-200'"
        >
          <Clock class="w-3 h-3" />
          {{ snapshot?.running ? '续期中' : config ? (config.enabled ? '已启用' : '已暂停') : '未读取' }}
        </span>
        <Button
          variant="secondary"
          size="sm"
          :loading="runningManual"
          :disabled="loading || snapshot?.running"
          @click="runNow"
        >
          <RefreshCw class="w-3.5 h-3.5" />
          <span>立即续期</span>
        </Button>
        <Button
          variant="primary"
          size="sm"
          :loading="saving"
          :disabled="!canSave"
          @click="save"
        >
          <Save class="w-3.5 h-3.5" />
          <span>保存并生效</span>
        </Button>
      </template>
    </SettingsCardHeader>

    <div
      v-if="error"
      role="alert"
      class="p-3 bg-rose-50 border border-rose-200 rounded-lg flex items-start gap-2 text-xs text-rose-800"
    >
      <AlertCircle class="w-4 h-4 shrink-0 mt-0.5 text-rose-600" />
      <span>{{ error }}</span>
    </div>

    <div
      v-if="hasEnvOverride"
      class="p-3 bg-amber-50/80 border border-amber-200/80 rounded-lg flex items-start gap-2.5 text-xs text-amber-900 leading-relaxed"
    >
      <ShieldAlert class="w-4 h-4 text-amber-600 shrink-0 mt-0.5" />
      <div>
        检测到环境变量覆盖：
        <span class="font-mono font-semibold">{{ Object.values(envOverrides).join('、') }}</span>。
        环境变量存在时，重启或读取仍以环境变量为最终生效值。
      </div>
    </div>

    <!-- Settings Controls -->
    <div class="grid grid-cols-1 sm:grid-cols-3 gap-4">
      <div class="rounded-xl border border-slate-200/80 bg-slate-50/60 px-3.5 py-2.5 flex items-center">
        <ConfigSwitch
          v-model="draftEnabled"
          label="启用自动保活"
          description="后台按周期续期已启用账号"
          :disabled="!config || saving"
          class="w-full"
        />
      </div>

      <div class="rounded-xl border border-slate-200/80 bg-slate-50/60 px-3.5 py-2.5 space-y-1">
        <label
          for="cookie-keepalive-interval"
          class="block text-xs font-semibold text-slate-900"
        >
          续期间隔（分钟）
        </label>
        <input
          id="cookie-keepalive-interval"
          v-model="draftInterval"
          type="number"
          min="1"
          max="1440"
          step="1"
          :disabled="!config || saving"
          class="w-full rounded-lg border border-slate-200 bg-white px-2.5 py-1 text-xs font-mono text-slate-900 focus:border-brand-400 focus:outline-none focus:ring-2 focus:ring-brand-500/20 disabled:opacity-60"
        >
        <p
          v-if="parsedInterval === undefined"
          class="text-[10px] text-rose-600"
        >
          请输入 1–1440 的整数
        </p>
      </div>

      <div class="rounded-xl border border-slate-200/80 bg-slate-50/60 px-3.5 py-2.5 flex items-center">
        <ConfigSwitch
          v-model="draftAllowRotate"
          label="直连 RotateCookies"
          description="关闭后仅做页面预热保活"
          :disabled="!config || saving"
          class="w-full"
        />
      </div>
    </div>

    <!-- Last Run Metrics -->
    <div
      v-if="snapshot"
      class="grid grid-cols-2 sm:grid-cols-5 gap-2 text-xs"
    >
      <div class="rounded-lg border border-slate-200/70 bg-white px-3 py-2">
        <div class="text-[10px] text-slate-500">
          最近运行
        </div>
        <div
          class="font-mono font-semibold text-slate-900 truncate"
          :title="snapshot.last_run_text || ''"
        >
          {{ snapshot.last_run_text ? snapshot.last_run_text.slice(11) : '尚未运行' }}
        </div>
        <div
          v-if="snapshot.last_duration_ms !== undefined && snapshot.last_duration_ms !== null"
          class="text-[10px] text-slate-400 font-mono"
        >
          {{ snapshot.last_duration_ms }} ms
        </div>
      </div>
      <div class="rounded-lg border border-emerald-200/70 bg-emerald-50/50 px-3 py-2">
        <div class="text-[10px] text-emerald-700">
          成功
        </div>
        <div class="font-mono font-bold text-emerald-800">
          {{ snapshot.ok }}
        </div>
      </div>
      <div class="rounded-lg border border-slate-200/70 bg-slate-50/60 px-3 py-2">
        <div class="text-[10px] text-slate-600">
          跳过
        </div>
        <div class="font-mono font-bold text-slate-700">
          {{ snapshot.skipped }}
        </div>
      </div>
      <div class="rounded-lg border border-sky-200/70 bg-sky-50/50 px-3 py-2">
        <div class="text-[10px] text-sky-700">
          凭据更新
        </div>
        <div class="font-mono font-bold text-sky-800">
          {{ snapshot.changed }}
        </div>
      </div>
      <div class="rounded-lg border border-rose-200/70 bg-rose-50/50 px-3 py-2">
        <div class="text-[10px] text-rose-700">
          失败
        </div>
        <div class="font-mono font-bold text-rose-800">
          {{ snapshot.failed }}
        </div>
      </div>
    </div>

    <!-- Recent Errors -->
    <div
      v-if="snapshot && snapshot.errors.length > 0"
      class="rounded-xl border border-rose-200/80 bg-rose-50/40 p-3 space-y-1.5"
    >
      <div class="text-[11px] font-semibold text-rose-800">
        最近保活异常（最多保留 20 条）
      </div>
      <ul class="max-h-32 overflow-y-auto space-y-1 text-[11px] font-mono text-rose-900">
        <li
          v-for="(item, idx) in snapshot.errors.slice().reverse().slice(0, 6)"
          :key="`${item.time}-${item.account_id}-${idx}`"
          class="break-all"
        >
          <span class="text-rose-500">{{ item.time }}</span>
          <span class="mx-1 font-semibold">{{ item.account_id }}</span>
          <span>{{ item.error }}</span>
        </li>
      </ul>
    </div>
  </div>
</template>
