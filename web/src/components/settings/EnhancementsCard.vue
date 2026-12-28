<script setup lang="ts">
import { computed, onMounted, onScopeDispose, ref } from 'vue'
import { useSettingsCardReady } from '@/composables/settingsReturn.ts'
import type { CacheReplayStats, EnhancementsConfig } from '@/types/system.ts'
import { systemApi } from '@/api/system.ts'
import { useToastStore } from '@/stores/toast.ts'
import Button from '@/components/ui/Button.vue'
import ConfigSwitch from '@/components/config/ConfigSwitch.vue'
import { Layers, Save, Info } from 'lucide-vue-next'
import { errorMessage } from '@/utils/errors.ts'

const emit = defineEmits<{ saved: [] }>()
const toast = useToastStore()

interface FormState {
  hideNativeThinking: boolean
  cacheReplayEnabled: boolean
  ttlSeconds: number
  maxEntries: number
}

const current = ref<FormState | null>(null)
const draft = ref<FormState>({
  hideNativeThinking: false,
  cacheReplayEnabled: false,
  ttlSeconds: 600,
  maxEntries: 20,
})
const stats = ref<CacheReplayStats>({
  stream_active: 0,
  stream_ready: 0,
  complete_active: 0,
  complete_ready: 0,
})
const revision = ref<string | null>(null)
const busy = ref(false)
const problem = ref('')
let active = true

useSettingsCardReady(() => current.value ? true : problem.value ? false : undefined)
onScopeDispose(() => { active = false })

const editable = computed(() => !!revision.value && !busy.value)
const dirty = computed(() => {
  if (!current.value) return false
  return current.value.hideNativeThinking !== draft.value.hideNativeThinking
    || current.value.cacheReplayEnabled !== draft.value.cacheReplayEnabled
    || current.value.ttlSeconds !== draft.value.ttlSeconds
    || current.value.maxEntries !== draft.value.maxEntries
})
const canSave = computed(() => editable.value && dirty.value)

function accept(res: EnhancementsConfig) {
  if (typeof res?.yaml_revision !== 'string' || !/^[0-9a-f]{64}$/.test(res.yaml_revision)) {
    throw new Error('未能安全读取增强配置或版本，请检查 config.yaml 原文后重试')
  }
  const next: FormState = {
    hideNativeThinking: !!res.hide_native_thinking?.enabled,
    cacheReplayEnabled: !!res.cache_replay?.enabled,
    ttlSeconds: Number(res.cache_replay?.ttl_seconds ?? 600),
    maxEntries: Number(res.cache_replay?.max_entries ?? 20),
  }
  current.value = next
  draft.value = { ...next }
  if (res.cache_replay?.stats) {
    stats.value = { ...res.cache_replay.stats }
  }
  revision.value = res.yaml_revision
  problem.value = ''
}

async function loadConfig() {
  if (!active || busy.value) return
  busy.value = true
  try {
    const res = await systemApi.getEnhancementsConfig()
    if (active) accept(res)
  } catch (err) {
    if (active) {
      revision.value = null
      problem.value = errorMessage(err, '获取输出增强与缓存回放配置失败')
    }
  } finally {
    busy.value = false
  }
}

async function handleSave() {
  if (!active || !canSave.value || !revision.value) return
  const ttl = Math.round(Number(draft.value.ttlSeconds))
  const maxN = Math.round(Number(draft.value.maxEntries))
  if (!Number.isFinite(ttl) || ttl < 30 || ttl > 3600) {
    toast.error('缓存保留时长必须是 30~3600 秒的整数')
    return
  }
  if (!Number.isFinite(maxN) || maxN < 1 || maxN > 100) {
    toast.error('最大缓存条目必须是 1~100 的整数')
    return
  }
  busy.value = true
  try {
    const res = await systemApi.updateEnhancementsConfig({
      base_revision: revision.value,
      hide_native_thinking: { enabled: draft.value.hideNativeThinking },
      cache_replay: {
        enabled: draft.value.cacheReplayEnabled,
        ttl_seconds: ttl,
        max_entries: maxN,
      },
    })
    if (active) {
      accept(res)
      emit('saved')
      toast.success('输出增强与断连缓存回放配置已保存')
    }
  } catch (err) {
    if (active) {
      revision.value = null
      problem.value = errorMessage(err, '未能确认保存结果')
    }
  } finally {
    busy.value = false
  }
}

onMounted(() => { void loadConfig() })
</script>

<template>
  <div class="bg-white border border-slate-200/90 rounded-xl p-5 shadow-2xs space-y-5">
    <div class="flex flex-col sm:flex-row sm:items-center justify-between gap-3 border-b border-slate-100 pb-4">
      <div class="flex items-center gap-2.5">
        <div class="w-8 h-8 rounded-lg bg-slate-900 text-brand-400 flex items-center justify-center shrink-0">
          <Layers class="w-4 h-4" />
        </div>
        <div>
          <h3 class="font-semibold text-slate-900 text-sm">
            输出增强与断连缓存回放
          </h3>
          <p class="text-[11px] text-slate-400 mt-0.5">
            透明内容指纹回放（适配未改造客户端）与全局隐藏 Google 原生思维链（关闭 mode=1）
          </p>
        </div>
      </div>

      <div class="flex items-center gap-2">
        <Button
          v-if="current && !problem"
          size="sm"
          :disabled="busy"
          @click="loadConfig()"
        >
          刷新状态
        </Button>
        <Button
          variant="primary"
          size="sm"
          :loading="busy"
          :disabled="!canSave"
          @click="handleSave"
        >
          <Save class="w-3.5 h-3.5" />
          <span>保存增强配置</span>
        </Button>
      </div>
    </div>

    <div
      v-if="problem"
      role="alert"
      class="space-y-2 rounded-lg border border-amber-200 bg-amber-50 p-3 text-xs text-amber-900"
    >
      <p>{{ problem }}</p>
      <Button
        size="xs"
        :disabled="busy"
        @click="loadConfig()"
      >
        重试读取配置
      </Button>
    </div>

    <div class="p-3.5 bg-slate-50/70 border border-slate-200/80 rounded-xl space-y-3">
      <ConfigSwitch
        :disabled="!editable"
        :model-value="draft.hideNativeThinking"
        label="隐藏原生思维链（关闭 mode=1）"
        description="开启后发往 Google 上游时仅把 gc[16][0] 的展示开关由 1 改为 0，完整保留思考档位与预算，不影响内部思考能力，避免原生英文摘要顶掉 RP 预设思维链"
        @update:model-value="(v) => { if (editable) draft.hideNativeThinking = v }"
      />
    </div>

    <div class="p-3.5 bg-slate-50/70 border border-slate-200/80 rounded-xl space-y-3">
      <ConfigSwitch
        :disabled="!editable"
        :model-value="draft.cacheReplayEnabled"
        label="启用透明断连缓存回放（Cache Replay）"
        description="按通道、API Key、模型、请求内容与增强开关生成指纹；客户端切后台/网络抖动断连后后台继续收完，重发相同请求直接秒回放（一次性消费，不污染重 Roll；若客户端携带 x-aistudio-run-key 则走显式续接协议）"
        @update:model-value="(v) => { if (editable) draft.cacheReplayEnabled = v }"
      />

      <div class="grid grid-cols-1 sm:grid-cols-2 gap-3 pt-1">
        <label class="block text-xs text-slate-700 space-y-1">
          <span class="font-medium">缓存保留时长（秒，30–3600）</span>
          <input
            v-model.number="draft.ttlSeconds"
            type="number"
            min="30"
            max="3600"
            :disabled="!editable"
            class="w-full px-3 py-1.5 text-xs bg-white border border-slate-200 rounded-lg font-mono focus:outline-none focus:ring-2 focus:ring-brand-500/20 focus:border-brand-500"
          >
        </label>
        <label class="block text-xs text-slate-700 space-y-1">
          <span class="font-medium">最大缓存条目（流式/非流式各上限，1–100）</span>
          <input
            v-model.number="draft.maxEntries"
            type="number"
            min="1"
            max="100"
            :disabled="!editable"
            class="w-full px-3 py-1.5 text-xs bg-white border border-slate-200 rounded-lg font-mono focus:outline-none focus:ring-2 focus:ring-brand-500/20 focus:border-brand-500"
          >
        </label>
      </div>

      <div class="flex flex-wrap items-center gap-2 text-[11px] font-mono text-slate-600 tabular-nums pt-1">
        <span class="rounded border border-slate-200 bg-white px-2 py-0.5">流式续收中 {{ stats.stream_active }}</span>
        <span class="rounded border border-emerald-200 bg-emerald-50 text-emerald-700 px-2 py-0.5">流式待回放 {{ stats.stream_ready }}</span>
        <span class="rounded border border-slate-200 bg-white px-2 py-0.5">非流式续收中 {{ stats.complete_active }}</span>
        <span class="rounded border border-emerald-200 bg-emerald-50 text-emerald-700 px-2 py-0.5">非流式待回放 {{ stats.complete_ready }}</span>
      </div>
    </div>

    <div class="p-3 bg-brand-50/60 border border-brand-200/70 rounded-lg flex items-start gap-2.5 text-xs text-slate-700 leading-relaxed">
      <Info class="w-4 h-4 text-brand-600 shrink-0 mt-0.5" />
      <p>
        单条回放缓存上限 16 MiB；报错、空候选与已取消流不会进入回放池。切换「隐藏原生思维链」开关会自动改变回放指纹，关闭缓存回放开关后立即清理已完成条目。
      </p>
    </div>
  </div>
</template>
