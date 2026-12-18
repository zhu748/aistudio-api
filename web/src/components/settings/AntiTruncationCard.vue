<script setup lang="ts">
import { computed, onMounted, onScopeDispose, ref } from 'vue'
import { useSettingsCardReady } from '@/composables/settingsReturn.ts'
import type { AntiTruncationConfig, AvailableModelItem, TagStopConfig } from '@/types/system.ts'
import { transportPatch, type TransportForm } from './transportDraft.ts'
import { systemApi } from '@/api/system.ts'
import { useToastStore } from '@/stores/toast.ts'
import Button from '@/components/ui/Button.vue'
import ConfigSwitch from '@/components/config/ConfigSwitch.vue'
import {
  ShieldCheck,
  Save,
  Search,
  Info,
  Check,
  Boxes,
} from 'lucide-vue-next'
import { errorMessage } from '@/utils/errors.ts'

const toast = useToastStore()
const defaultTagStop = (): TagStopConfig => ({ enabled: false, tag: 'tucao', count: 2, exempt_tag: '' })

const current = ref<TransportForm | null>(null)
const draft = ref<TransportForm>({
  enabled: false,
  variants_enabled: false,
  models: [],
  preset_tool_name: '',
  meow_compat: false,
  tag_stop: defaultTagStop(),
})
const revision = ref<string | null>(null)
const busy = ref(false)
const problem = ref('')
useSettingsCardReady(() => current.value ? true : problem.value ? false : undefined)
const reconciled = ref(false)
const availableModels = ref<AvailableModelItem[]>([])
const searchKeyword = ref('')
let active = true
onScopeDispose(() => { active = false })

const editable = computed(() => !!revision.value && !busy.value)
const changes = computed(() => current.value ? transportPatch(current.value, draft.value) : {})
const canSave = computed(() => editable.value && Object.keys(changes.value).length > 0)

const filteredModels = computed(() => {
  const kw = searchKeyword.value.trim().toLowerCase()
  if (!kw) return availableModels.value
  return availableModels.value.filter(
    (m) =>
      m.id.toLowerCase().includes(kw) ||
      m.displayName.toLowerCase().includes(kw),
  )
})

const selectedCount = computed(() => draft.value.models.length)

function isSelected(id: string): boolean {
  return draft.value.models.includes(id)
}

function setSwitch(key: 'enabled' | 'variants_enabled' | 'meow_compat', value: boolean) {
  if (active && editable.value) draft.value[key] = value
}

function setPresetToolName(value: string) {
  if (active && editable.value) draft.value.preset_tool_name = value
}

function updateTagStop<K extends keyof TagStopConfig>(key: K, value: TagStopConfig[K]) {
  if (!active || !editable.value) return
  draft.value.tag_stop = { ...(draft.value.tag_stop ?? defaultTagStop()), [key]: value }
}

function toggleModel(id: string) {
  if (!editable.value || !draft.value.variants_enabled) return
  draft.value.models = isSelected(id)
    ? draft.value.models.filter(m => m !== id)
    : [...draft.value.models, id]
}

function normalizeTagStop(raw?: TagStopConfig): TagStopConfig {
  if (!raw || typeof raw !== 'object') return defaultTagStop()
  return {
    enabled: raw.enabled === true,
    tag: typeof raw.tag === 'string' && raw.tag.trim() ? raw.tag.trim() : 'tucao',
    count: typeof raw.count === 'number' && Number.isInteger(raw.count) && raw.count > 0 ? raw.count : 2,
    exempt_tag: typeof raw.exempt_tag === 'string' ? raw.exempt_tag.trim() : '',
  }
}

function accept(res: AntiTruncationConfig, keepDraft: boolean) {
  if (typeof res?.yaml_revision !== 'string' || !/^[0-9a-f]{64}$/.test(res.yaml_revision) ||
    typeof res.enabled !== 'boolean' || typeof res.variants?.enabled !== 'boolean' ||
    !Array.isArray(res.variants.models) || !res.variants.models.every(id => typeof id === 'string') ||
    !Array.isArray(res.available_models) || !res.available_models.every(m =>
      typeof m?.id === 'string' && typeof m.displayName === 'string')) {
    throw new Error('未能安全读取传输配置或版本，请检查 config.yaml 原文后重试')
  }
  const next: TransportForm = {
    enabled: res.enabled,
    variants_enabled: res.variants.enabled,
    models: res.variants.models,
    preset_tool_name: typeof res.preset_tool_name === 'string' ? res.preset_tool_name : '',
    meow_compat: res.meow_compat === true,
    tag_stop: normalizeTagStop(res.tag_stop),
  }
  const edits = keepDraft && current.value ? transportPatch(current.value, draft.value, next) : {}
  draft.value = {
    ...next,
    ...edits,
    tag_stop: edits.tag_stop ? { ...edits.tag_stop } : { ...next.tag_stop! },
  }
  current.value = next
  availableModels.value = res.available_models
  revision.value = res.yaml_revision
  problem.value = ''
  reconciled.value = keepDraft
}

async function loadConfig(keepDraft = false) {
  if (!active || busy.value) return
  busy.value = true
  try {
    const res = await systemApi.getAntiTruncationConfig()
    if (active) accept(res, keepDraft)
  } catch (err) {
    if (active) {
      revision.value = null
      problem.value = errorMessage(err, '获取抗截断配置失败')
    }
  } finally { busy.value = false }
}

async function handleSave() {
  if (!active || !canSave.value || !revision.value) return
  busy.value = true
  try {
    const res = await systemApi.updateAntiTruncationConfig({ ...changes.value, base_revision: revision.value })
    if (active) {
      accept(res, false)
      toast.success('抗截断传输配置已保存')
    }
  } catch (err) {
    if (active) {
      // A lost response can mean a committed write. Reload before resubmitting.
      revision.value = null
      problem.value = errorMessage(err, '未能确认保存结果')
    }
  } finally { busy.value = false }
}

onMounted(() => { void loadConfig() })
</script>

<template>
  <div class="bg-white border border-slate-200/90 rounded-xl p-5 shadow-2xs space-y-5">
    <!-- Card Header -->
    <div class="flex flex-col sm:flex-row sm:items-center justify-between gap-3 border-b border-slate-100 pb-4">
      <div class="flex items-center gap-2.5">
        <div class="w-8 h-8 rounded-lg bg-slate-900 text-brand-400 flex items-center justify-center shrink-0">
          <ShieldCheck class="w-4 h-4" />
        </div>
        <div>
          <h3 class="font-semibold text-slate-900 text-sm">
            抗截断传输 (Anti-Truncation Transport)
          </h3>
          <p class="text-[11px] text-slate-400 mt-0.5">
            将模型正文封装至工具调用参数以绕开上游内容审查截断，网关侧自动无感还原
          </p>
        </div>
      </div>

      <div class="flex items-center gap-2">
        <Button
          v-if="current && !problem"
          size="sm"
          :disabled="busy"
          @click="loadConfig(canSave)"
        >
          刷新传输配置
        </Button>
        <Button
          variant="primary"
          size="sm"
          :loading="busy"
          :disabled="!canSave"
          @click="handleSave"
        >
          <Save class="w-3.5 h-3.5" />
          <span>保存抗截断配置</span>
        </Button>
      </div>
    </div>

    <div
      v-if="problem"
      role="alert"
      class="space-y-2 rounded-lg border border-amber-200 bg-amber-50 p-3 text-xs text-amber-900"
    >
      <p>{{ problem }}。{{ current ? '草稿已保留，请读取最新配置后核对。' : '未读取有效配置前无法编辑或保存。' }}</p>
      <div class="flex flex-wrap gap-2">
        <Button
          v-if="current"
          size="xs"
          :disabled="busy"
          @click="loadConfig(true)"
        >
          保留修改并读取最新传输配置
        </Button>
        <Button
          size="xs"
          :disabled="busy"
          @click="loadConfig()"
        >
          {{ current ? '放弃草稿并载入最新值' : '重试读取传输配置' }}
        </Button>
      </div>
    </div>
    <p
      v-else-if="reconciled"
      role="status"
      class="text-xs text-slate-600"
    >
      {{ canSave ? '已载入最新配置并保留你改动的选项。请核对后再保存。' : '已载入最新配置；当前选项与服务器一致。' }}
    </p>

    <!-- Mode Switches -->
    <div class="grid grid-cols-1 md:grid-cols-2 gap-4">
      <div class="p-3.5 bg-slate-50/70 border border-slate-200/80 rounded-xl">
        <ConfigSwitch
          :disabled="!editable"
          :model-value="draft.enabled"
          label="全局开启（所有模型）"
          description="显示当前生效值；若已设置 AISTUDIO_ANTI_TRUNCATION，环境变量优先于配置文件"
          @update:model-value="setSwitch('enabled', $event)"
        />
      </div>
      <div class="p-3.5 bg-slate-50/70 border border-slate-200/80 rounded-xl">
        <ConfigSwitch
          :disabled="!editable"
          :model-value="draft.variants_enabled"
          label="模型变体模式（按模型挂载后缀）"
          description="为下方勾选的模型暴露 -at-stream（流式）与 -at（非流式）两个变体"
          @update:model-value="setSwitch('variants_enabled', $event)"
        />
      </div>
    </div>

    <!-- Preset Compatibility & Tag Stop -->
    <div class="grid grid-cols-1 lg:grid-cols-2 gap-4">
      <div class="p-3.5 bg-slate-50/70 border border-slate-200/80 rounded-xl space-y-3">
        <div class="space-y-1.5">
          <label class="block text-xs font-semibold text-slate-700">
            预设正文工具名（可选）
          </label>
          <input
            :value="draft.preset_tool_name ?? ''"
            :disabled="!editable"
            type="text"
            placeholder="留空使用内置 router_emit，如 game_content / soliumbra_reply"
            class="w-full px-3 py-1.5 text-xs bg-white border border-slate-200 rounded-lg font-mono focus:outline-none focus:ring-2 focus:ring-brand-500/20 focus:border-brand-500 transition-all"
            @input="setPresetToolName(($event.target as HTMLInputElement).value)"
          >
          <p class="text-[11px] text-slate-400">
            复用预设已声明的单必填字符串工具（支持任意字段名）或 <code class="font-mono">soliumbra_reply</code> 多栏工具
          </p>
        </div>
        <ConfigSwitch
          :disabled="!editable"
          :model-value="draft.meow_compat ?? false"
          label="小猫兼容模式（Meowssiah 2.1.5+）"
          description="含 soliumbra_reply 时按预设顺序与字段别名还原；无工具请求自动回退内置传输工具"
          @update:model-value="setSwitch('meow_compat', $event)"
        />
      </div>

      <div class="p-3.5 bg-slate-50/70 border border-slate-200/80 rounded-xl space-y-3">
        <ConfigSwitch
          :disabled="!editable"
          :model-value="draft.tag_stop?.enabled ?? false"
          label="自定义标签截停"
          description="按精确无属性 &lt;标签&gt;…&lt;/标签&gt; 最外层成对次数裁剪并立即停流，保留命中结束标签"
          @update:model-value="updateTagStop('enabled', $event)"
        />
        <div
          class="grid grid-cols-3 gap-2 transition-opacity"
          :class="{ 'opacity-50 pointer-events-none': !editable || !(draft.tag_stop?.enabled) }"
        >
          <div class="space-y-1">
            <label class="block text-[11px] font-medium text-slate-600">
              截停标签
            </label>
            <input
              :value="draft.tag_stop?.tag ?? 'tucao'"
              :disabled="!editable || !(draft.tag_stop?.enabled)"
              type="text"
              placeholder="tucao"
              class="w-full px-2.5 py-1.5 text-xs bg-white border border-slate-200 rounded-lg font-mono focus:outline-none focus:ring-2 focus:ring-brand-500/20 focus:border-brand-500"
              @input="updateTagStop('tag', ($event.target as HTMLInputElement).value)"
            >
          </div>
          <div class="space-y-1">
            <label class="block text-[11px] font-medium text-slate-600">
              完整次数
            </label>
            <input
              :value="draft.tag_stop?.count ?? 2"
              :disabled="!editable || !(draft.tag_stop?.enabled)"
              type="number"
              min="1"
              step="1"
              class="w-full px-2.5 py-1.5 text-xs bg-white border border-slate-200 rounded-lg font-mono tabular-nums focus:outline-none focus:ring-2 focus:ring-brand-500/20 focus:border-brand-500"
              @input="updateTagStop('count', Math.max(1, Number.parseInt(($event.target as HTMLInputElement).value || '1', 10) || 1))"
            >
          </div>
          <div class="space-y-1">
            <label class="block text-[11px] font-medium text-slate-600">
              豁免标签（可选）
            </label>
            <input
              :value="draft.tag_stop?.exempt_tag ?? ''"
              :disabled="!editable || !(draft.tag_stop?.enabled)"
              type="text"
              placeholder="planning~"
              class="w-full px-2.5 py-1.5 text-xs bg-white border border-slate-200 rounded-lg font-mono focus:outline-none focus:ring-2 focus:ring-brand-500/20 focus:border-brand-500"
              @input="updateTagStop('exempt_tag', ($event.target as HTMLInputElement).value)"
            >
          </div>
        </div>
      </div>
    </div>

    <!-- Variant Explanation -->
    <div
      v-if="draft.variants_enabled"
      class="p-3 bg-brand-50/60 border border-brand-200/70 rounded-lg flex items-start gap-2.5 text-xs text-slate-700 leading-relaxed"
    >
      <Info class="w-4 h-4 text-brand-600 shrink-0 mt-0.5" />
      <div>
        勾选模型后，客户端模型列表将额外暴露 <code class="font-mono px-1 py-0.5 rounded bg-white border border-brand-200/70 text-brand-700">&lt;model&gt;-at-stream</code>（流式逐段还原）与
        <code class="font-mono px-1 py-0.5 rounded bg-white border border-brand-200/70 text-brand-700">&lt;model&gt;-at</code>（完整缓冲下发）。也可通过请求头 <code class="font-mono">X-Anti-Truncation: 1/0</code> 按次覆盖。
      </div>
    </div>

    <!-- Model Multi-Select -->
    <div
      class="p-4 bg-slate-50/70 border border-slate-200/80 rounded-xl space-y-3 transition-opacity"
      :class="{ 'opacity-50 pointer-events-none': !editable || !draft.variants_enabled }"
    >
      <div class="flex items-center justify-between gap-3">
        <div class="flex items-center gap-1.5 text-xs font-semibold text-slate-700">
          <Boxes class="w-3.5 h-3.5 text-brand-600" />
          <span>选择暴露抗截断变体的模型</span>
        </div>
        <span
          v-if="selectedCount > 0"
          class="inline-flex items-center gap-1 px-2 py-0.5 rounded-md text-[11px] font-mono tabular-nums font-semibold bg-brand-50 text-brand-700 border border-brand-200/70"
        >
          已选 {{ selectedCount }} 个
        </span>
      </div>

      <!-- Search -->
      <div class="relative">
        <Search class="w-3.5 h-3.5 text-slate-400 absolute left-3 top-1/2 -translate-y-1/2" />
        <input
          v-model="searchKeyword"
          :disabled="!editable || !draft.variants_enabled"
          type="text"
          placeholder="搜索模型 ID 或名称…"
          class="w-full pl-8 pr-3 py-1.5 text-xs bg-white border border-slate-200 rounded-lg font-mono focus:outline-none focus:ring-2 focus:ring-brand-500/20 focus:border-brand-500 transition-all"
        >
      </div>

      <!-- Selected Tags -->
      <div
        v-if="selectedCount > 0"
        class="flex flex-wrap gap-1.5"
      >
        <span
          v-for="id in draft.models"
          :key="id"
          class="inline-flex items-center gap-1 px-2 py-0.5 rounded-md text-[11px] font-mono font-medium bg-white text-slate-800 border border-slate-200 shadow-2xs"
        >
          <span>{{ id }}</span>
          <button
            type="button"
            class="text-slate-400 hover:text-rose-600 cursor-pointer ml-0.5"
            :disabled="!editable || !draft.variants_enabled"
            @click="toggleModel(id)"
          >
            ×
          </button>
        </span>
      </div>

      <!-- Model Checkbox List -->
      <div class="max-h-72 overflow-y-auto bg-white border border-slate-200 rounded-lg divide-y divide-slate-100">
        <div
          v-if="filteredModels.length === 0"
          class="px-3 py-6 text-center text-xs text-slate-400"
        >
          {{ !current && busy ? '加载模型列表中…' : '无匹配模型' }}
        </div>
        <button
          v-for="m in filteredModels"
          :key="m.id"
          type="button"
          class="w-full flex items-center justify-between gap-3 px-3 py-2 text-left hover:bg-slate-50 cursor-pointer transition-colors"
          :class="{ 'bg-brand-50/40': isSelected(m.id) }"
          :disabled="!editable || !draft.variants_enabled"
          @click="toggleModel(m.id)"
        >
          <div class="min-w-0">
            <div class="text-xs font-medium text-slate-900 font-mono truncate">
              {{ m.id }}
            </div>
            <div class="text-[11px] text-slate-400 truncate">
              {{ m.displayName }}
            </div>
          </div>
          <span
            class="w-[18px] h-[18px] shrink-0 rounded border flex items-center justify-center transition-all"
            :class="isSelected(m.id)
              ? 'bg-brand-600 border-brand-600 text-white'
              : 'border-slate-300 text-transparent'"
          >
            <Check class="w-3 h-3" />
          </span>
        </button>
      </div>
    </div>
  </div>
</template>
