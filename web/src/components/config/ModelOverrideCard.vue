<script setup lang="ts">
import { computed, nextTick, ref, shallowRef, useId, watch } from 'vue'
import type { ModelOverrideMap, ModelOverrideItem, ThinkingConfig } from './types.ts'
import {
  TOOL_SUGGESTIONS,
  IMAGE_MODE_OPTIONS,
  THINKING_LEVEL_OPTIONS,
  MEDIA_RESOLUTION_OPTIONS,
  thinkingLevelForSelect,
} from './schema.ts'
import ConfigSelect from './ConfigSelect.vue'
import ConfigTagList from './ConfigTagList.vue'
import ConfigSafetyGrid from './ConfigSafetyGrid.vue'
import ConfigSwitch from './ConfigSwitch.vue'
import FieldHelpTip from './FieldHelpTip.vue'
import AddModelOverride from './AddModelOverride.vue'
import { Trash2, ChevronDown, ChevronRight, Layers, Cpu, Wrench } from 'lucide-vue-next'

const props = defineProps<{
  /** 全量覆盖表：变更操作基于它构造 next 后整体 emit（过滤仅作展示层，
   *  过滤子集参与变更曾会把未匹配模型的规则全部静默清空） */
  models: ModelOverrideMap
  /** 展示层过滤关键词（由父级搜索框传入，仅影响列表渲染） */
  filterKeyword?: string
}>()

const emit = defineEmits<{
  'update:models': [val: ModelOverrideMap]
  delete: [key: string]
}>()

const expandedMap = ref<Record<string, boolean>>({})
const list = ref<HTMLElement>()
const targetId = useId()
// The parent may refuse an edit (e.g. an anchored YAML map). Only offer a
// shortcut to the exact new row that came back, never a same-name reload.
const added = shallowRef<{ key: string; versions: WeakSet<ModelOverrideItem> }>()
const latest = computed(() => {
  const row = added.value
  return row?.versions.has(props.models[row.key]) ? row.key : undefined
})

// A filter exception requires an explicit click. Keep it during immutable
// edits of that row, not across another search or a replaced document.
const revealed = ref<WeakSet<ModelOverrideItem>>()
watch(() => props.filterKeyword, () => { revealed.value = undefined })
const keyword = computed(() => (props.filterKeyword || '').trim().toLowerCase())
const matches = (key: string) => key.toLowerCase().includes(keyword.value)

/** 展示层过滤：仅决定列表渲染哪些键；所有变更操作仍基于全量 props.models */
const visibleModels = computed(() => {
  const rows = Object.entries(props.models || {})
  return keyword.value ? rows.filter(([key, item]) => matches(key) || revealed.value?.has(item)) : rows
})

const outside = computed(() => latest.value && !matches(latest.value) && !revealed.value?.has(props.models[latest.value]))

async function locate() {
  const key = latest.value
  if (!key) return
  if (outside.value) {
    revealed.value ??= new WeakSet()
    revealed.value.add(props.models[key])
  }
  expandedMap.value[key] = true
  await nextTick()
  if (key !== latest.value) return
  const target = list.value?.querySelector<HTMLButtonElement>(`#${targetId}`)
  target?.focus({ preventScroll: true })
  target?.scrollIntoView({ block: 'center', inline: 'nearest' })
}

function toggleExpand(modelKey: string) {
  expandedMap.value[modelKey] = !expandedMap.value[modelKey]
}

function handleAddModel(name: string) {
  if (props.models?.[name]) return
  const item = {}
  added.value = { key: name, versions: new WeakSet([item]) }
  expandedMap.value[name] = true
  emit('update:models', { ...props.models, [name]: item })
}

function updateModelField<K extends keyof ModelOverrideItem>(
  modelKey: string,
  field: K,
  val: ModelOverrideItem[K],
) {
  const current = props.models[modelKey]
  const item = { ...current, [field]: val }
  if (latest.value === modelKey) added.value?.versions.add(item)
  if (revealed.value?.has(current)) revealed.value.add(item)
  emit('update:models', { ...props.models, [modelKey]: item })
}

function updateModelGenField(modelKey: string, key: string, val: unknown) {
  const currentGen = { ...props.models[modelKey]?.generation_config_defaults }
  if (val === null || val === undefined) {
    delete (currentGen as Record<string, unknown>)[key]
  } else {
    ;(currentGen as Record<string, unknown>)[key] = val
  }
  updateModelField(modelKey, 'generation_config_defaults', Object.keys(currentGen).length ? currentGen : undefined)
}

function updateModelThinkingConfig(modelKey: string, level: string | null) {
  const currentGen = { ...props.models[modelKey]?.generation_config_defaults }
  if (level === null) {
    delete currentGen.thinking_config
  } else {
    const prevThinking = currentGen.thinking_config || { mode: 1 }
    currentGen.thinking_config = { ...prevThinking, level: level as ThinkingConfig['level'] }
  }
  updateModelField(modelKey, 'generation_config_defaults', Object.keys(currentGen).length ? currentGen : undefined)
}

// 思考强度所在的 wire 下标（generationConfig[16]）。锁定后客户端传入的
// thinkingLevel / reasoningEffort 会被忽略，始终按该模型的档案档位下发。
const THINKING_CONFIG_SLOT = 16

function isSlotLocked(indexes: number[] | undefined, slot: number): boolean {
  return (indexes || []).includes(slot)
}

function toggleLockedSlot(modelKey: string, slot: number, on: boolean) {
  const current = props.models?.[modelKey]?.lock_generation_config_indexes || []
  const next = on
    ? [...current.filter((idx) => idx !== slot), slot].sort((a, b) => a - b)
    : current.filter((idx) => idx !== slot)
  updateModelField(modelKey, 'lock_generation_config_indexes', next)
}
</script>

<template>
  <div class="space-y-3.5">
    <div class="flex flex-col sm:flex-row sm:items-center justify-between gap-3 border-b border-slate-100 pb-2.5">
      <div>
        <h4 class="text-xs font-bold text-slate-900 flex items-center gap-2">
          <Layers class="w-4 h-4 text-brand-600" />
          <span>单模型覆盖规则 (Model Overrides)</span>
        </h4>
      </div>

      <AddModelOverride @add="handleAddModel" />
    </div>

    <div
      v-if="latest"
      class="flex items-center gap-2 text-xs text-slate-600"
    >
      <span
        role="status"
        class="min-w-0 truncate"
        :title="latest"
      >上次添加{{ outside ? '（筛选外）' : '' }}：{{ latest }}</span>
      <button
        type="button"
        class="shrink-0 text-brand-700 font-semibold underline underline-offset-2 py-1.5"
        @click="locate"
      >
        {{ outside ? '临时显示并定位' : '定位规则' }}
      </button>
    </div>

    <!-- Override List -->
    <div
      v-if="visibleModels.length"
      ref="list"
      class="space-y-3"
    >
      <div
        v-for="[modelKey, override] in visibleModels"
        :key="modelKey"
        v-memo="[override, expandedMap[modelKey], modelKey === latest, !!revealed?.has(override)]"
        class="bg-white border border-slate-200/90 rounded-xl shadow-2xs"
      >
        <!-- Header -->
        <div
          class="px-4 py-2.5 bg-slate-50/70 flex items-center justify-between gap-3 cursor-pointer select-none hover:bg-slate-100/60 transition-colors"
          :class="expandedMap[modelKey] ? 'border-b border-slate-100 rounded-t-xl' : 'rounded-xl'"
          @click="toggleExpand(modelKey)"
        >
          <div class="min-w-0 flex items-center gap-2 font-mono text-xs font-bold text-slate-900">
            <button
              :id="modelKey === latest ? targetId : undefined"
              type="button"
              :aria-label="modelKey"
              :aria-expanded="!!expandedMap[modelKey]"
              class="text-slate-400 p-0.5"
            >
              <ChevronDown
                v-if="expandedMap[modelKey]"
                class="w-4 h-4"
              />
              <ChevronRight
                v-else
                class="w-4 h-4"
              />
            </button>
            <span class="break-all text-brand-700 bg-brand-50 px-2 py-0.5 rounded border border-brand-200/60">
              {{ modelKey }}
            </span>
            <span
              v-if="revealed?.has(override)"
              class="shrink-0 text-amber-800"
            >
              筛选外
            </span>
            <span
              v-if="override.is_image_model"
              class="px-1.5 py-0.5 text-[10px] font-semibold rounded bg-sky-50 text-sky-700 border border-sky-200/70"
            >
              生图模型
            </span>
          </div>

          <button
            type="button"
            class="p-1.5 text-slate-400 hover:text-rose-600 hover:bg-rose-50 rounded-lg transition-colors cursor-pointer"
            title="删除此模型覆盖"
            @click.stop="emit('delete', modelKey)"
          >
            <Trash2 class="w-3.5 h-3.5" />
          </button>
        </div>

        <!-- Body -->
        <div
          v-if="expandedMap[modelKey]"
          class="p-4 space-y-4"
        >
          <!-- Image Model Switch -->
          <ConfigSwitch
            :model-value="Boolean(override.is_image_model)"
            label="作为生图模型 (is_image_model)"
            description="将该模型设为生图模式，启用多模态图片编码与专用处理管线"
            schema-key="profile.is_image_model"
            @update:model-value="updateModelField(modelKey, 'is_image_model', $event)"
          />

          <!-- Generation Config Defaults -->
          <div class="p-3.5 bg-slate-50/70 border border-slate-200/70 rounded-xl space-y-3">
            <div class="flex items-center gap-1.5 text-xs font-bold text-slate-800">
              <Cpu class="w-4 h-4 text-brand-600" />
              <span>生成参数覆盖</span>
              <FieldHelpTip schema-key="generation.defaults" />
            </div>

            <div class="grid grid-cols-1 sm:grid-cols-2 md:grid-cols-3 gap-3">
              <ConfigSelect
                :model-value="override.generation_config_defaults?.image_output_mode"
                label="图片输出模式"
                :options="IMAGE_MODE_OPTIONS"
                schema-key="generation.image_output_mode"
                @update:model-value="updateModelGenField(modelKey, 'image_output_mode', $event)"
              />

              <ConfigSelect
                :model-value="thinkingLevelForSelect(override.generation_config_defaults?.thinking_config?.level)"
                label="思考强度等级"
                :options="THINKING_LEVEL_OPTIONS"
                schema-key="generation.thinking_level"
                @update:model-value="updateModelThinkingConfig(modelKey, $event as string | null)"
              />

              <ConfigSelect
                :model-value="override.generation_config_defaults?.media_resolution"
                label="多模态输入分辨率"
                :options="MEDIA_RESOLUTION_OPTIONS"
                schema-key="generation.media_resolution"
                @update:model-value="updateModelGenField(modelKey, 'media_resolution', $event)"
              />
            </div>

            <div class="pt-1">
              <ConfigSwitch
                :model-value="isSlotLocked(override.lock_generation_config_indexes, THINKING_CONFIG_SLOT)"
                :disabled="!override.generation_config_defaults?.thinking_config?.level"
                label="锁定思考强度"
                description="忽略客户端传入的档位，始终按上方「思考强度等级」下发（需先选择等级）"
                schema-key="generation.lock_thinking_level"
                @update:model-value="toggleLockedSlot(modelKey, THINKING_CONFIG_SLOT, $event)"
              />
            </div>

            <div class="grid grid-cols-1 sm:grid-cols-2 gap-3 pt-1">
              <ConfigSwitch
                :model-value="Boolean(override.drop_unsupported_params)"
                label="自动过滤不支持的参数"
                description="自动过滤未知安全类别与不兼容工具"
                schema-key="profile.drop_unsupported_params"
                @update:model-value="updateModelField(modelKey, 'drop_unsupported_params', $event)"
              />

              <ConfigSwitch
                :model-value="Boolean(override.disable_safety_settings)"
                label="完全关闭安全规则"
                description="生图模型通常开启此项以避免被安全机制误拦截"
                schema-key="safety.disable_safety_settings"
                @update:model-value="updateModelField(modelKey, 'disable_safety_settings', $event)"
              />
            </div>

            <!-- Clear Indexes -->
            <div class="pt-1">
              <ConfigTagList
                :model-value="override.clear_generation_config_indexes || []"
                label="清空特定字段下标"
                description="针对该模型发送前清除的 wire 数组索引 (如 7, 13, 17)"
                :is-number="true"
                placeholder="输入数字下标按回车"
                schema-key="generation.clear_indexes"
                @update:model-value="updateModelField(modelKey, 'clear_generation_config_indexes', $event as number[])"
              />
            </div>
          </div>

          <!-- Tools -->
          <div class="p-3.5 bg-slate-50/70 border border-slate-200/70 rounded-xl space-y-2">
            <div class="flex items-center gap-1.5 text-xs font-bold text-slate-800">
              <Wrench class="w-4 h-4 text-brand-600" />
              <span>模型专用工具</span>
              <FieldHelpTip schema-key="profile.default_tools" />
            </div>
            <ConfigTagList
              :model-value="override.default_tools || []"
              label="覆盖通用 profile 的工具列表"
              description="客户端未显式传 tools 时挂载的专用工具"
              :suggestions="TOOL_SUGGESTIONS"
              @update:model-value="updateModelField(modelKey, 'default_tools', $event as string[])"
            />
          </div>

          <!-- Safety Settings -->
          <div v-if="!override.disable_safety_settings">
            <ConfigSafetyGrid
              :model-value="override.safety_settings || {}"
              @update:model-value="updateModelField(modelKey, 'safety_settings', $event)"
            />
          </div>
        </div>
      </div>
    </div>

    <div
      v-else
      class="p-6 text-center text-slate-400 text-xs border border-dashed border-slate-200 rounded-xl bg-slate-50/40"
    >
      <template v-if="filterKeyword?.trim()">
        未找到匹配 "{{ filterKeyword }}" 的单模型覆盖规则
      </template>
      <template v-else>
        暂无单模型覆盖配置，全部模型遵循上方 Profiles 分组规则。
      </template>
    </div>
  </div>
</template>
