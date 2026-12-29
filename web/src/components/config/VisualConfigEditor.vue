<script setup lang="ts">
import { ref, computed, onScopeDispose, watch } from 'vue'
import { onBeforeRouteLeave, onBeforeRouteUpdate } from 'vue-router'
import { unsupportedModelRules } from './configYamlDraft.ts'
import { useConfigYamlDraft } from './useConfigYamlDraft.ts'
import type { ParsedConfigYaml, ModelProfileItem, ModelDefaultsConfig, CompatConfig } from './types.ts'
import ProfileCard from './ProfileCard.vue'
import ModelOverrideCard from './ModelOverrideCard.vue'
import CompatConfigSection from './CompatConfigSection.vue'
import SchemaDictionaryModal from './SchemaDictionaryModal.vue'
import ConfigSwitch from './ConfigSwitch.vue'
import FieldHelpTip from './FieldHelpTip.vue'
import Button from '@/components/ui/Button.vue'
import { systemApi } from '@/api/system.ts'
import { ApiError, getTokenGeneration } from '@/api/client.ts'
import { useReadOwner } from '@/composables/useReadOwner.ts'
import type { ConfigYamlSource } from '@/types/system.ts'
import { useYamlWrites } from '@/stores/yamlWrites.ts'
import { useToastStore } from '@/stores/toast.ts'
import { useConfirm, type ConfirmOptions } from '@/composables/useConfirm.ts'
import {
  FileCode,
  SlidersHorizontal,
  Save,
  Plus,
  RotateCcw,
  Layers,
  AlertCircle,
  BookOpen,
  Search,
  ChevronsUpDown,
} from 'lucide-vue-next'
import { errorMessage } from '@/utils/errors.ts'
import SegmentedControl from '@/components/ui/SegmentedControl.vue'

const props = defineProps<{
  initialConfig: ConfigYamlSource
  isVisible: () => boolean
  readYaml: (signal: AbortSignal) => Promise<ConfigYamlSource | undefined>
}>()

const toast = useToastStore()
const { confirm, isOpen } = useConfirm()
const session = getTokenGeneration()

const editorTabs = [
  { value: 'visual', label: '可视化面板', icon: SlidersHorizontal },
  { value: 'yaml', label: 'YAML 源码', icon: FileCode },
]

const draft = useConfigYamlDraft(
  () => props.initialConfig,
  () => { if (props.isVisible()) toast.warning('服务器配置已变化，已保留本地修改') },
)
const { activeTab, editorText, yamlLineCount, external, config: parsedConfig, parseError: yamlParseError } = draft
const writes = useYamlWrites()
const saving = computed(() => writes.pending === session)
let active = true
onScopeDispose(() => { active = false })
const ownsEditor = () => active && session === getTokenGeneration()
const fetchingExternal = ref(false)
const dictModalOpen = ref(false)
const filterKeyword = ref('')
const forceAllProfilesExpanded = ref<boolean | undefined>(undefined)

function toggleAllProfiles() {
  forceAllProfilesExpanded.value = !forceAllProfilesExpanded.value
}

const unsupported = computed(() => unsupportedModelRules(parsedConfig.value.model_defaults))

// A row's index moves on deletion; its name can be missing, shared or edited.
// Keep keys per list position across our immutable edits, never in the YAML.
// A freshly loaded document gets fresh keys even if the names are identical.
interface ProfileRow { key: symbol; profile: ModelProfileItem }
const rowsByList = new WeakMap<ModelProfileItem[], ProfileRow[]>()
const profileRows = computed(() => {
  const list = parsedConfig.value.model_defaults?.profiles
  if (!list) return []
  let rows = rowsByList.get(list)
  if (!rows) {
    rows = list.map(profile => ({ key: Symbol(), profile }))
    rowsByList.set(list, rows)
  }
  return rows
})

const lastEdited = ref<symbol>()
watch([filterKeyword, activeTab], () => { lastEdited.value = undefined })

const visibleProfiles = computed(() => {
  const keyword = filterKeyword.value.trim().toLowerCase()
  const matches = (value: unknown) => typeof value === 'string' && value.toLowerCase().includes(keyword)
  const anyMatch = (list: unknown) => Array.isArray(list) && list.some(matches)
  const indexes: number[] = []
  let retained = -1
  profileRows.value.forEach(({ profile: { name, match }, key }, index) => {
    if (!keyword || matches(typeof name === 'number' ? String(name) : name)
      || anyMatch(match?.contains) || anyMatch(match?.prefixes) || anyMatch(match?.exact)) {
      indexes.push(index)
    } else if (key === lastEdited.value) {
      // Don't unmount the active name input on the first non-matching key.
      retained = index
      indexes.push(index)
    }
  })
  return { indexes, retained }
})

// 全量 models 传给 ModelOverrideCard（卡片内部仅做展示层过滤）：
// 过滤子集直接参与「增删改 → emit 全量替换」曾导致——过滤态下新增/
// 删除/修改任一覆盖会把未匹配模型的规则全部静默清空（保存即丢失）。
const allModelOverrides = computed(() => parsedConfig.value.model_defaults?.models || {})

// The editor stays mounted across categories. Retire only the explicit
// recovery action, never a save or its post-write verification.
const recovery = useReadOwner()
function cancelRecovery() {
  recovery.cancel()
  fetchingExternal.value = false
}
watch(props.isVisible, shown => { if (!shown) cancelRecovery() }, { flush: 'sync' })

async function loadExternalYaml() {
  if (!props.isVisible() || saving.value || fetchingExternal.value || external.value === undefined || session !== getTokenGeneration()) return
  const signal = recovery.begin()
  if (!signal) return
  const current = () => recovery.owns(signal) && session === getTokenGeneration()
  fetchingExternal.value = true
  try {
    if (external.value === null) {
      const latest = await props.readYaml(signal)
      if (!current() || isOpen.value) return
      if (!latest?.yaml_revision) throw new Error('未能读取最新配置版本，已保留本地修改')
      draft.receive(latest, true)
    }
    const candidate = external.value
    const original = draft.rawYaml.value
    if (!candidate || !await confirm({
      title: '载入最新配置',
      message: '载入服务器版本会替换当前草稿。请先复制要保留的修改。',
      confirmText: '放弃草稿并载入',
      variant: 'warning',
    }) || !current()) return
    if (draft.rawYaml.value !== original || external.value?.yaml_revision !== candidate.yaml_revision ||
      external.value.yaml_content !== candidate.yaml_content) {
      toast.warning('配置已更新，请核对后重新操作')
      return
    }
    draft.accept(candidate)
  } catch (err) {
    if (current()) toast.error(errorMessage(err, '获取最新配置失败'))
  } finally {
    if (recovery.owns(signal)) fetchingExternal.value = false
    recovery.finish(signal)
  }
}

function updateForm(next: ParsedConfigYaml): boolean {
  try {
    draft.updateForm(next)
    return true
  } catch (err) {
    toast.error(errorMessage(err, '请在 YAML 源码中编辑此处'))
    return false
  }
}

function updateCompat(nextCompat: CompatConfig) {
  updateForm({
    ...parsedConfig.value,
    compat: nextCompat,
  })
}

function updateModelDefault<K extends keyof ModelDefaultsConfig>(key: K, value: Required<ModelDefaultsConfig>[K]) {
  const config = parsedConfig.value
  return updateForm({
    ...config,
    model_defaults: { ...config.model_defaults, [key]: value },
  })
}

function replaceProfiles(rows: ProfileRow[]) {
  const profiles = rows.map(row => row.profile)
  rowsByList.set(profiles, rows)
  return updateModelDefault('profiles', profiles)
}

function handleAddProfile() {
  const newProfile: ModelProfileItem = {
    name: `profile_${profileRows.value.length + 1}`,
    match: {
      prefixes: ['gemini-'],
    },
    safety_settings: {
      Harassment: 5,
      Hate: 5,
      'Sexually Explicit': 5,
      'Dangerous Content': 5,
    },
    drop_unsupported_params: true,
  }
  const key = Symbol()
  if (replaceProfiles([...profileRows.value, { key, profile: newProfile }])) lastEdited.value = key
}

function updateProfile(index: number, updated: ModelProfileItem) {
  const rows = profileRows.value.slice()
  const key = rows[index].key
  rows[index] = { key, profile: updated }
  if (replaceProfiles(rows)) lastEdited.value = key
}

// Visual edits replace the document. A refresh can reuse a row's index or
// model key while the confirmation for its previous contents is still open.
async function confirmVisualChange(options: ConfirmOptions, apply: () => void) {
  const original = parsedConfig.value
  if (!await confirm(options)) return
  if (parsedConfig.value !== original || activeTab.value !== 'visual') {
    toast.warning('配置已更新，请核对后重新操作')
    return
  }
  apply()
}

function deleteProfile(index: number) {
  const rows = profileRows.value
  if (!rows[index]) return
  return confirmVisualChange({
    title: '删除模型规则组',
    message: `确定要删除第 ${index + 1} 组「${rows[index].profile.name ?? 'unnamed_profile'}」吗？`,
    confirmText: '确认删除',
  }, () => replaceProfiles(rows.filter((_, i) => i !== index)))
}

function deleteModel(key: string) {
  return confirmVisualChange({
    title: '删除单模型覆盖规则',
    message: `确定要删除模型「${key}」的专用覆盖规则吗？`,
    confirmText: '确认删除',
  }, () => {
    const next = { ...allModelOverrides.value }
    delete next[key]
    updateModelDefault('models', next)
  })
}

function handleResetDefaults() {
  return confirmVisualChange({
    title: '重置模型默认规则',
    message: '确定要将模型分组规则重置为官方推荐默认预设吗？（您的 API Keys、调度器与配额配置将被完整保留）',
    confirmText: '确认重置',
    variant: 'warning',
  }, () => {
    const nextDoc: ParsedConfigYaml = {
      ...parsedConfig.value,
      model_defaults: {
        drop_unsupported_params: false,
        profiles: [
          {
            name: 'image_models',
            match: {
              contains: ['image', 'imagen'],
            },
            is_image_model: true,
            disable_safety_settings: true,
          },
          {
            name: 'video_models',
            match: {
              prefixes: ['veo-'],
              contains: ['veo', 'omni'],
            },
            disable_safety_settings: true,
          },
          {
            name: 'gemma_models',
            match: {
              prefixes: ['gemma-'],
            },
            safety_settings: {
              Harassment: 5,
              Hate: 5,
              'Sexually Explicit': 5,
              'Dangerous Content': 5,
            },
          },
          {
            name: 'gemini_models',
            match: {
              prefixes: ['gemini-'],
            },
            safety_settings: {
              Harassment: 5,
              Hate: 5,
              'Sexually Explicit': 5,
              'Dangerous Content': 5,
            },
            drop_unsupported_params: true,
          },
        ],
        models: {},
      },
    }
    if (!updateForm(nextDoc)) return
    toast.info('已载入推荐默认规则，请点击右上角「保存并热重载」使其生效')
  })
}

async function handleSave() {
  if (!ownsEditor() || saving.value) return
  let reconcile = false
  try {
    const submitted = draft.prepareSave()
    if (!submitted) {
      toast.info('没有需要保存的修改')
      return
    }
    writes.pending = session
    const result = await systemApi.updateConfigYaml(submitted.text, submitted.baseRevision)
    if (result?.ok !== true || typeof result.yaml_revision !== 'string' || !/^[0-9a-f]{64}$/.test(result.yaml_revision)) {
      throw new Error('未收到有效的保存回执')
    }
    reconcile = true
    if (ownsEditor()) {
      draft.saved(submitted, result.yaml_revision)
      toast.success('配置已保存并完成热重载')
    }
  } catch (err: unknown) {
    // A timeout or lost reply may follow a committed PUT. Re-read, never replay.
    reconcile = saving.value && (!(err instanceof ApiError) || err.status === 0 || err.status === 408 || err.status >= 500)
    if (!ownsEditor()) return
    if (err instanceof ApiError && err.status === 409) draft.rejectedStaleSave()
    if (reconcile) toast.warning('未能确认配置保存结果，请核对最新配置')
    else toast.error(errorMessage(err, '保存配置失败'))
  } finally {
    if (writes.pending === session) writes.pending = null
    if (reconcile && session === getTokenGeneration()) writes.revision++
  }
}

function handleYamlKeydown(e: KeyboardEvent) {
  if (e.key !== 'Tab' || e.shiftKey || e.altKey || e.ctrlKey || e.metaKey || e.isComposing) return
  e.preventDefault()
  const target = e.target as HTMLTextAreaElement
  const { value, selectionStart: start, selectionEnd: end, selectionDirection } = target
  const from = start === end ? start : value.slice(0, start).lastIndexOf('\n') + 1
  const replacement = '  ' + value.slice(from, end).replace(/\n(?!$)/g, '\n  ')
  target.setRangeText(replacement, from, end, 'end')
  if (start !== end) target.setSelectionRange(from, from + replacement.length, selectionDirection)
  editorText.value = target.value
}

// A single text node makes every newline reflow the entire gutter. Keep most
// blocks unchanged when editing, without mounting a DOM element per line.
const lineNumbers = computed(() => {
  const blocks: string[] = []
  const size = 128
  const lines = yamlLineCount.value
  for (let i = 0; i < lines; i += size) {
    blocks.push(Array.from({ length: Math.min(size, lines - i) }, (_, n) => i + n + 1).join('\n'))
  }
  return blocks
})

const yamlTextareaRef = ref<HTMLTextAreaElement | null>(null)
const yamlGutterRef = ref<HTMLDivElement | null>(null)

// Local to this editor. A visual edit or a newly accepted document (even
// one that fails to parse) invalidates the old LF-based offsets.
let yamlPosition: Pick<HTMLTextAreaElement,
  'scrollTop' | 'scrollLeft' | 'selectionStart' | 'selectionEnd' | 'selectionDirection'> | undefined
watch([parsedConfig, yamlParseError], () => { yamlPosition = undefined }, { flush: 'sync' })

function switchTab(tab: 'visual' | 'yaml') {
  if (tab === activeTab.value) return
  try {
    draft.selectTab(tab)
  } catch (err) {
    toast.error('当前 YAML 无法切换至可视化视图: ' + errorMessage(err, 'YAML 解析失败'))
    return
  }
  // Capture after a successful parse, before unmount. Uncommitted IME
  // text may have different offsets from the draft we just parsed.
  const source = yamlTextareaRef.value
  if (tab === 'visual' && source && source.value === editorText.value) {
    const { scrollTop, scrollLeft, selectionStart, selectionEnd, selectionDirection } = source
    yamlPosition = { scrollTop, scrollLeft, selectionStart, selectionEnd, selectionDirection }
  }
}

watch(yamlTextareaRef, source => {
  if (!source || !yamlPosition) return
  const pos = yamlPosition
  yamlPosition = undefined
  if (!ownsEditor() || !props.isVisible()) return
  // v-model must finish setting the value first. Leave focus on the switch.
  source.setSelectionRange(pos.selectionStart, pos.selectionEnd, pos.selectionDirection)
  if (pos.scrollLeft) source.scrollLeft = pos.scrollLeft
  if (pos.scrollTop) {
    source.scrollTop = pos.scrollTop
    syncYamlScroll()
  }
}, { flush: 'post' })

function syncYamlScroll() {
  if (yamlGutterRef.value && yamlTextareaRef.value) {
    yamlGutterRef.value.scrollTop = yamlTextareaRef.value.scrollTop
  }
}

function confirmLeave() {
  cancelRecovery()
  // A logout/401 has already retired this editor. Its draft cannot veto
  // navigation to the login page after the management layout is removed.
  if (!ownsEditor() || !draft.dirty.value) return true
  return confirm({
    title: '存在未保存的配置修改',
    message: '当前配置有未保存的修改，离开本页将丢失修改，确定离开吗？',
    confirmText: '放弃修改并离开',
    variant: 'warning',
  })
}

// A jump to a different settings entry replaces the editor too.
onBeforeRouteLeave(confirmLeave)
onBeforeRouteUpdate(confirmLeave)
</script>

<template>
  <div class="bg-white border border-slate-200/90 rounded-xl p-5 shadow-2xs space-y-5">
    <!-- Header & Mode Switcher -->
    <div class="flex flex-col sm:flex-row sm:items-center justify-between gap-3 border-b border-slate-100 pb-4">
      <div class="flex items-center gap-2.5">
        <div class="w-8 h-8 rounded-lg bg-slate-900 text-brand-400 flex items-center justify-center shrink-0">
          <SlidersHorizontal class="w-4 h-4" />
        </div>
        <div>
          <h3 class="font-semibold text-slate-900 text-sm">
            模型规则、协议映射与配置文件 (config.yaml)
          </h3>
          <p class="text-[11px] text-slate-400 mt-0.5">
            支持可视化编辑兼容层映射、模型安全策略与生成参数，或直接编辑底层 YAML 并热重载
          </p>
        </div>
      </div>

      <!-- Controls & Actions -->
      <div class="flex items-center gap-2 flex-wrap">
        <Button
          variant="secondary"
          size="sm"
          title="查看所有配置项详细规范与推荐说明"
          @click="dictModalOpen = true"
        >
          <BookOpen class="w-3.5 h-3.5 text-brand-600" />
          <span>参数字典</span>
        </Button>

        <SegmentedControl
          :model-value="activeTab"
          :options="editorTabs"
          container-class="flex items-center bg-slate-100 p-1 rounded-lg text-xs font-medium"
          item-class="px-2.5 py-1 rounded-md transition-all flex items-center gap-1.5 cursor-pointer"
          @update:model-value="switchTab($event as 'visual' | 'yaml')"
        />

        <Button
          variant="ghost"
          size="sm"
          title="重置模型分组为官方推荐规则"
          :disabled="activeTab !== 'visual' || Boolean(unsupported)"
          @click="handleResetDefaults"
        >
          <RotateCcw class="w-3.5 h-3.5" />
          <span class="hidden md:inline">重置默认</span>
        </Button>

        <Button
          variant="primary"
          size="sm"
          :loading="saving"
          @click="handleSave"
        >
          <Save class="w-3.5 h-3.5" />
          <span>保存并热重载</span>
        </Button>
      </div>
    </div>

    <div
      v-if="external !== undefined"
      class="p-3 bg-amber-50 border border-amber-200 rounded-lg text-xs text-amber-900"
    >
      服务器配置已变化，尚未覆盖本地草稿。请先在 YAML 源码中复制要保留的修改，再载入最新配置并合并。
      <Button
        variant="secondary"
        size="xs"
        :loading="fetchingExternal"
        :disabled="saving"
        @click="loadExternalYaml"
      >
        载入最新配置
      </Button>
    </div>

    <!-- Error Banner if YAML is invalid -->
    <div
      v-if="yamlParseError"
      class="p-3.5 bg-rose-50 border border-rose-200 rounded-lg text-xs text-rose-800 flex items-start gap-2.5"
    >
      <AlertCircle class="w-4 h-4 text-rose-600 shrink-0 mt-0.5" />
      <div>
        <div class="font-semibold">
          YAML 语法解析错误
        </div>
        <div class="mt-0.5 font-mono text-[11px]">
          {{ yamlParseError }}
        </div>
      </div>
    </div>

    <!-- Mode 1: Visual Form Editor -->
    <div
      v-if="activeTab === 'visual' && unsupported"
      class="text-xs text-amber-800"
    >
      当前表单不支持 {{ unsupported }} 的结构，请切换至「YAML 源码」查看或编辑。原文已保留。
    </div>
    <div
      v-else-if="activeTab === 'visual'"
      class="space-y-6"
    >
      <!-- OpenAI / Claude Protocol Compatibility Mapping Section -->
      <CompatConfigSection
        :compat="parsedConfig.compat"
        @update:compat="updateCompat"
      />

      <!-- Global Drop Unsupported Params Switch -->
      <div class="p-4 bg-slate-50/80 border border-slate-200/80 rounded-xl flex flex-col sm:flex-row sm:items-center justify-between gap-3">
        <div>
          <div class="text-xs font-bold text-slate-900 flex items-center gap-1.5">
            <span>全局自动过滤不支持参数 (drop_unsupported_params)</span>
            <span class="text-[10px] text-brand-700 bg-brand-50 px-1.5 py-0.5 rounded font-mono border border-brand-200/60 font-semibold whitespace-nowrap shrink-0">全局默认</span>
            <FieldHelpTip schema-key="system.drop_unsupported_params" />
          </div>
          <p class="text-[11px] text-slate-400 mt-0.5">
            自动过滤下游客户端传入的未知安全类别或模型不支持的工具，避免上游 400 报错阻断
          </p>
        </div>
        <div class="shrink-0">
          <ConfigSwitch
            :model-value="Boolean(parsedConfig.model_defaults?.drop_unsupported_params)"
            label="启用全局自动过滤"
            @update:model-value="updateModelDefault('drop_unsupported_params', $event)"
          />
        </div>
      </div>

      <!-- Search Filter Bar for Profiles & Overrides -->
      <div class="relative">
        <Search class="w-3.5 h-3.5 text-slate-400 absolute left-3.5 top-1/2 -translate-y-1/2 pointer-events-none" />
        <input
          v-model="filterKeyword"
          type="text"
          placeholder="快速筛选模型规则组或单模型覆盖名称（如：image、gemini、gemma）…"
          class="w-full pl-9 pr-4 py-2 bg-slate-50 border border-slate-200 rounded-lg text-xs outline-none focus:bg-white focus:border-brand-500 focus:ring-2 focus:ring-brand-500/20 font-mono transition-all"
        >
      </div>

      <!-- Section 1: Model Profiles -->
      <div class="space-y-3.5">
        <div class="flex flex-wrap items-center justify-between gap-2.5 border-b border-slate-100 pb-2.5">
          <div>
            <h4 class="text-xs font-bold text-slate-900 flex items-center gap-2 flex-wrap">
              <Layers class="w-4 h-4 text-brand-600 shrink-0" />
              <span>模型分组规则 (Model Profiles)</span>
              <span class="px-1.5 py-0.5 text-[10px] font-mono bg-slate-100 text-slate-600 rounded tabular-nums whitespace-nowrap shrink-0">
                {{ visibleProfiles.indexes.length }} 组
              </span>
            </h4>
          </div>

          <div class="flex items-center gap-2 shrink-0">
            <Button
              variant="ghost"
              size="xs"
              @click="toggleAllProfiles"
            >
              <ChevronsUpDown class="w-3.5 h-3.5 text-slate-400" />
              <span class="whitespace-nowrap">{{ forceAllProfilesExpanded ? '折叠全部' : '展开全部' }}</span>
            </Button>
            <Button
              variant="secondary"
              size="xs"
              @click="handleAddProfile"
            >
              <Plus class="w-3.5 h-3.5" />
              <span class="whitespace-nowrap">添加规则组</span>
            </Button>
          </div>
        </div>

        <div
          v-if="visibleProfiles.indexes.length"
          class="space-y-3"
        >
          <p
            v-if="visibleProfiles.retained !== -1"
            class="text-xs text-amber-800"
          >
            第 {{ visibleProfiles.retained + 1 }} 组不再匹配筛选，暂时保留以便继续编辑。
          </p>
          <ProfileCard
            v-for="index in visibleProfiles.indexes"
            :key="profileRows[index].key"
            :profile="profileRows[index].profile"
            :index="index"
            :force-expanded="forceAllProfilesExpanded"
            @update:profile="updateProfile(index, $event)"
            @delete="deleteProfile(index)"
          />
        </div>
        <div
          v-else-if="filterKeyword.trim()"
          class="p-6 text-center text-slate-400 text-xs border border-dashed border-slate-200 rounded-xl"
        >
          未找到匹配 "{{ filterKeyword }}" 的模型分组规则
        </div>
        <div
          v-else
          class="p-8 text-center text-slate-400 text-xs border border-dashed border-slate-200 rounded-xl"
        >
          未配置任何模型分组规则。点击上方按钮添加规则。
        </div>
      </div>

      <!-- Section 2: Specific Model Overrides -->
      <ModelOverrideCard
        :models="allModelOverrides"
        :filter-keyword="filterKeyword"
        @update:models="updateModelDefault('models', $event)"
        @delete="deleteModel"
      />
    </div>

    <!-- Mode 2: Raw YAML Code Editor -->
    <div
      v-else
      class="space-y-2"
    >
      <div class="flex items-center justify-between text-xs text-slate-400 font-mono">
        <div class="flex items-center gap-2">
          <span>config.yaml 完整源码</span>
          <span class="px-1.5 py-0.5 rounded bg-slate-100 text-slate-600 text-[10px] tabular-nums">
            {{ yamlLineCount }} 行
          </span>
        </div>
        <span class="hidden sm:inline">Tab 缩进两格 · Shift+Tab 离开编辑框</span>
      </div>

      <div class="flex bg-slate-950 rounded-xl border border-slate-800 overflow-hidden focus-within:ring-2 focus-within:ring-brand-500">
        <!-- Synchronized Line Number Gutter -->
        <div
          ref="yamlGutterRef"
          aria-hidden="true"
          class="pt-4 pb-8 px-3 bg-slate-900/70 border-r border-slate-800/90 text-right font-mono text-xs leading-[1.625] text-slate-600 select-none overflow-hidden shrink-0 tabular-nums"
          style="height: 492px"
        >
          <div
            v-for="(numbers, index) in lineNumbers"
            :key="index"
            class="whitespace-pre"
          >
            {{ numbers }}
          </div>
        </div>

        <textarea
          ref="yamlTextareaRef"
          v-model="editorText"
          aria-label="YAML 配置源码，Tab 缩进两格，Shift+Tab 离开编辑框"
          spellcheck="false"
          wrap="off"
          placeholder="正在加载 config.yaml…"
          class="flex-1 min-w-0 p-4 font-mono text-xs leading-[1.625] bg-transparent text-slate-100 outline-none resize-none overflow-auto whitespace-pre"
          style="height: 492px"
          @scroll="syncYamlScroll"
          @keydown="handleYamlKeydown"
        />
      </div>
    </div>

    <!-- Schema Specification Dictionary Modal -->
    <SchemaDictionaryModal v-model="dictModalOpen" />
  </div>
</template>
