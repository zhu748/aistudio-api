<script setup lang="ts">
import { computed, ref, watch } from 'vue'
import type { ModelProfileItem, ThinkingConfig, GenerationConfigDefaults } from './types.ts'
import {
  TOOL_SUGGESTIONS,
  IMAGE_MODE_OPTIONS,
  THINKING_LEVEL_OPTIONS,
  MEDIA_RESOLUTION_OPTIONS,
  thinkingLevelForSelect,
} from './schema.ts'
import ConfigSwitch from './ConfigSwitch.vue'
import ConfigSelect from './ConfigSelect.vue'
import ConfigInput from './ConfigInput.vue'
import ConfigTagList from './ConfigTagList.vue'
import ConfigSafetyGrid from './ConfigSafetyGrid.vue'
import FieldHelpTip from './FieldHelpTip.vue'
import {
  ChevronDown,
  ChevronRight,
  Trash2,
  Cpu,
  Wrench,
  Layers,
} from 'lucide-vue-next'

const props = withDefaults(defineProps<{
  profile: ModelProfileItem
  index: number
  forceExpanded?: boolean
}>(), { forceExpanded: undefined })

const emit = defineEmits<{
  'update:profile': [val: ModelProfileItem]
  delete: []
}>()

const expanded = ref(props.forceExpanded ?? (props.index === 0))

const matchFields = [
  { key: 'contains', title: '包含', label: '包含关键词', hint: '如 image', placeholder: '输入关键词并按回车' },
  { key: 'prefixes', title: '前缀', label: '前缀匹配', hint: '如 gemini-, gemma-', placeholder: '输入前缀并按回车' },
  { key: 'exact', title: '精确', label: '精确匹配', hint: '特定模型全称', placeholder: '输入完整模型名并按回车' },
] as const

// The gateway ignores non-text selectors. Don't turn a scalar into a tag
// per character or discard unrecognised entries on the next form edit.
const conditions = computed(() => matchFields.map(field => {
  const raw = props.profile.match?.[field.key]
  const values = Array.isArray(raw) ? raw.filter(value => typeof value === 'string') : []
  const editable = raw == null || (Array.isArray(raw) && raw.length === values.length)
  return { ...field, values, editable }
}))

watch(
  () => props.forceExpanded,
  (val) => {
    if (val !== undefined) {
      expanded.value = val
    }
  },
)

function updateField<K extends keyof ModelProfileItem>(key: K, val: ModelProfileItem[K]) {
  const next = { ...props.profile, [key]: val }
  emit('update:profile', next)
}

function updateGenerationConfig<K extends keyof NonNullable<ModelProfileItem['generation_config_defaults']>>(
  key: K,
  val: NonNullable<ModelProfileItem['generation_config_defaults']>[K]
) {
  const currentGen = props.profile.generation_config_defaults || {}
  const nextGen = { ...currentGen, [key]: val }
  updateField('generation_config_defaults', nextGen)
}

function updateThinkingConfig(level: 'MINIMAL' | 'LOW' | 'MEDIUM' | 'HIGH' | 'VERY_HIGH' | 'EXTRA_HIGH' | null) {
  const currentGen = props.profile.generation_config_defaults || {}
  const currentThinking = currentGen.thinking_config || { mode: 1 }
  if (level === null) {
    updateGenerationConfig('thinking_config', null)
  } else {
    updateGenerationConfig('thinking_config', { ...currentThinking, level })
  }
}

// 思考强度所在的 wire 下标（generationConfig[16]）。锁定后客户端传入的
// thinkingLevel / reasoningEffort 会被忽略，始终按档案档位下发。
const THINKING_CONFIG_SLOT = 16

function isSlotLocked(indexes: number[] | undefined, slot: number): boolean {
  return (indexes || []).includes(slot)
}

function toggleLockedSlot(slot: number, on: boolean) {
  const current = props.profile.lock_generation_config_indexes || []
  const next = on
    ? [...current.filter((idx) => idx !== slot), slot].sort((a, b) => a - b)
    : current.filter((idx) => idx !== slot)
  updateField('lock_generation_config_indexes', next)
}
</script>

<template>
  <div class="bg-white border border-slate-200/90 rounded-xl shadow-2xs transition-all">
    <!-- Header / Toggle -->
    <div
      class="px-4 py-3 bg-slate-50/70 flex items-center justify-between gap-3 cursor-pointer select-none hover:bg-slate-100/60 transition-colors"
      :class="expanded ? 'border-b border-slate-100 rounded-t-xl' : 'rounded-xl'"
      @click="expanded = !expanded"
    >
      <div class="flex items-center gap-2.5 min-w-0">
        <button
          type="button"
          class="text-slate-400 p-0.5 rounded hover:bg-slate-200/60 transition-colors"
        >
          <ChevronDown
            v-if="expanded"
            class="w-4 h-4"
          />
          <ChevronRight
            v-else
            class="w-4 h-4"
          />
        </button>

        <div class="w-6 h-6 rounded-md bg-slate-900 text-brand-400 flex items-center justify-center font-mono font-bold text-xs shrink-0 tabular-nums">
          {{ index + 1 }}
        </div>

        <div class="truncate">
          <div class="flex items-center gap-2 flex-wrap">
            <span class="font-bold text-slate-900 text-xs font-mono">
              {{ profile.name === '' ? 'unnamed_profile' : profile.name ?? 'unnamed_profile' }}
            </span>
            <span
              v-if="profile.is_image_model"
              class="px-1.5 py-0.5 text-[10px] font-semibold rounded bg-sky-50 text-sky-700 border border-sky-200/70"
            >
              生图管线
            </span>
            <span
              v-if="profile.disable_safety_settings"
              class="px-1.5 py-0.5 text-[10px] font-medium rounded bg-emerald-50 text-emerald-700 border border-emerald-200/70"
            >
              关闭安全规则
            </span>
            <span
              v-if="profile.drop_unsupported_params"
              class="px-1.5 py-0.5 text-[10px] font-medium rounded bg-slate-100 text-slate-600 border border-slate-200/70"
            >
              过滤未知参数
            </span>
          </div>
          <div class="text-[11px] text-slate-400 font-mono flex items-center gap-2 mt-0.5 truncate">
            <template
              v-for="field in conditions"
              :key="field.key"
            >
              <span v-if="field.values.length">{{ field.title }}: {{ field.values.join(', ') }}</span>
            </template>
          </div>
        </div>
      </div>

      <div
        class="flex items-center gap-2 shrink-0"
        @click.stop
      >
        <button
          type="button"
          class="p-1.5 text-slate-400 hover:text-rose-600 hover:bg-rose-50 rounded-lg transition-colors cursor-pointer"
          title="删除该规则预设"
          @click="emit('delete')"
        >
          <Trash2 class="w-3.5 h-3.5" />
        </button>
      </div>
    </div>

    <!-- Body -->
    <div
      v-if="expanded"
      class="p-4 space-y-4"
    >
      <!-- Profile Name & Image Model Toggle -->
      <div class="grid grid-cols-1 md:grid-cols-2 gap-4 items-end">
        <ConfigInput
          :model-value="profile.name"
          label="规则分组名称"
          description="可选，不参与模型匹配"
          placeholder="例如: image_models"
          schema-key="profile.name"
          @update:model-value="updateField('name', String($event || ''))"
        />

        <ConfigSwitch
          :model-value="Boolean(profile.is_image_model)"
          label="作为生图模型"
          description="启用多模态图片编码与生图处理管线"
          schema-key="profile.is_image_model"
          @update:model-value="updateField('is_image_model', $event)"
        />
      </div>

      <!-- Match Conditions -->
      <div class="p-3.5 bg-slate-50/70 border border-slate-200/70 rounded-xl space-y-3">
        <div class="flex items-center gap-1.5 text-xs font-bold text-slate-800">
          <Layers class="w-4 h-4 text-brand-600" />
          <span>模型匹配规则</span>
          <FieldHelpTip schema-key="match.rules" />
        </div>
        <div class="grid grid-cols-1 md:grid-cols-3 gap-3">
          <template
            v-for="field in conditions"
            :key="field.key"
          >
            <ConfigTagList
              v-if="field.editable"
              :model-value="field.values"
              :label="field.label"
              :description="field.hint"
              :placeholder="field.placeholder"
              @update:model-value="updateField('match', { ...profile.match, [field.key]: $event })"
            />
            <p
              v-else
              class="text-xs text-amber-800"
            >
              {{ field.label }}不是纯文本列表，请在 YAML 源码中编辑此项。
            </p>
          </template>
        </div>
      </div>

      <!-- Default Tools -->
      <div class="p-3.5 bg-slate-50/70 border border-slate-200/70 rounded-xl space-y-2">
        <div class="flex items-center gap-1.5 text-xs font-bold text-slate-800">
          <Wrench class="w-4 h-4 text-brand-600" />
          <span>默认内置工具</span>
          <FieldHelpTip schema-key="profile.default_tools" />
        </div>
        <ConfigTagList
          :model-value="profile.default_tools || []"
          label="已启用的默认工具"
          description="客户端未显式传 tools 时，默认自动挂载的工具"
          :suggestions="TOOL_SUGGESTIONS"
          @update:model-value="updateField('default_tools', $event as string[])"
        />
      </div>

      <!-- Generation Config Defaults -->
      <div class="p-3.5 bg-slate-50/70 border border-slate-200/70 rounded-xl space-y-3">
        <div class="flex items-center gap-1.5 text-xs font-bold text-slate-800">
          <Cpu class="w-4 h-4 text-brand-600" />
          <span>生成参数默认值</span>
          <FieldHelpTip schema-key="generation.defaults" />
        </div>
        <div class="grid grid-cols-1 sm:grid-cols-2 md:grid-cols-3 gap-3">
          <ConfigSelect
            :model-value="profile.generation_config_defaults?.image_output_mode"
            label="图片输出模式"
            :options="IMAGE_MODE_OPTIONS"
            schema-key="generation.image_output_mode"
            @update:model-value="updateGenerationConfig('image_output_mode', $event as string | null)"
          />

          <ConfigSelect
            :model-value="thinkingLevelForSelect(profile.generation_config_defaults?.thinking_config?.level)"
            label="思考强度等级"
            :options="THINKING_LEVEL_OPTIONS"
            schema-key="generation.thinking_level"
            @update:model-value="updateThinkingConfig($event as NonNullable<ThinkingConfig['level']> | null)"
          />

          <ConfigSelect
            :model-value="profile.generation_config_defaults?.media_resolution"
            label="多模态输入分辨率"
            :options="MEDIA_RESOLUTION_OPTIONS"
            schema-key="generation.media_resolution"
            @update:model-value="updateGenerationConfig('media_resolution', $event as GenerationConfigDefaults['media_resolution'])"
          />
        </div>

        <div class="pt-1">
          <ConfigSwitch
            :model-value="isSlotLocked(profile.lock_generation_config_indexes, THINKING_CONFIG_SLOT)"
            :disabled="!profile.generation_config_defaults?.thinking_config?.level"
            label="锁定思考强度"
            description="忽略客户端传入的档位，始终按上方「思考强度等级」下发（需先选择等级）"
            schema-key="generation.lock_thinking_level"
            @update:model-value="toggleLockedSlot(THINKING_CONFIG_SLOT, $event)"
          />
        </div>

        <div class="grid grid-cols-1 sm:grid-cols-2 gap-3 pt-1">
          <ConfigSwitch
            :model-value="Boolean(profile.drop_unsupported_params)"
            label="自动过滤不支持的参数"
            description="自动过滤未知安全类别与不兼容工具，避免报错"
            schema-key="profile.drop_unsupported_params"
            @update:model-value="updateField('drop_unsupported_params', $event)"
          />

          <ConfigSwitch
            :model-value="Boolean(profile.disable_safety_settings)"
            label="完全关闭安全规则"
            description="生图模型开启以避免误拦截"
            schema-key="safety.disable_safety_settings"
            @update:model-value="updateField('disable_safety_settings', $event)"
          />
        </div>

        <div class="pt-1">
          <ConfigTagList
            :model-value="profile.clear_generation_config_indexes || []"
            label="清空特定字段下标"
            description="发送前清除的 wire 数组索引 (如 7, 13, 17)"
            :is-number="true"
            placeholder="输入数字下标按回车"
            schema-key="generation.clear_indexes"
            @update:model-value="updateField('clear_generation_config_indexes', $event as number[])"
          />
        </div>
      </div>

      <!-- Safety Settings (If not completely disabled) -->
      <div v-if="!profile.disable_safety_settings">
        <ConfigSafetyGrid
          :model-value="profile.safety_settings || {}"
          @update:model-value="updateField('safety_settings', $event)"
        />
      </div>
    </div>
  </div>
</template>
