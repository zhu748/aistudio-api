<script setup lang="ts">
import { computed, onMounted, ref } from 'vue'
import { systemApi } from '@/api/system.ts'
import type { ThinkingLevelModel } from '@/types/system.ts'
import { useToastStore } from '@/stores/toast.ts'
import Button from '@/components/ui/Button.vue'
import SegmentedControl from '@/components/ui/SegmentedControl.vue'
import { THINKING_LEVEL_LABELS, THINKING_LEVEL_NAMES } from '@/components/config/schema.ts'
import { BrainCircuit, RefreshCw, Save, Search, Info, RotateCcw, Lock } from 'lucide-vue-next'
import { errorMessage } from '@/utils/errors.ts'
import { usePageRefresh } from '@/composables/usePageRefresh.ts'

const toast = useToastStore()

/** 下拉框「遵循档案 / 默认」的占位值（空串），与 null 档位区分。 */
const INHERIT = ''

interface Draft {
  level: string
  locked: boolean
}

const loading = ref(false)
const refreshing = ref(false)
const saving = ref(false)
const models = ref<ThinkingLevelModel[]>([])
const unlisted = ref<string[]>([])
const drafts = ref(new Map<string, Draft>())
const searchKeyword = ref('')
const filter = ref<'all' | 'set' | 'locked' | 'unsupported'>('all')

function draftOf(m: ThinkingLevelModel): Draft {
  let d = drafts.value.get(m.id)
  if (!d) {
    // 显式值优先；否则以生效值为草稿初值，便于「在档案基础上只改锁定」。
    d = { level: m.level ?? INHERIT, locked: m.effectiveLocked }
    drafts.value.set(m.id, d)
  }
  return d
}

function isDirty(m: ThinkingLevelModel): boolean {
  const d = drafts.value.get(m.id)
  if (!d) return false
  const levelChanged = d.level !== (m.level ?? INHERIT)
  // 锁定：显式值直接比对；未显式（null）时沿用档案视为基线。
  const baseLocked = m.locked ?? m.effectiveLocked
  return levelChanged || d.locked !== baseLocked
}

const supportedLevels = (m: ThinkingLevelModel) => m.supportedLevels.length > 0

const filteredModels = computed(() => {
  const kw = searchKeyword.value.trim().toLowerCase()
  return models.value.filter((m) => {
    if (kw && !m.id.toLowerCase().includes(kw) && !m.displayName.toLowerCase().includes(kw)) {
      return false
    }
    switch (filter.value) {
      case 'set':
        return (m.level !== null && m.level !== undefined) || isDirty(m)
      case 'locked':
        return m.effectiveLocked || (drafts.value.get(m.id)?.locked ?? false)
      case 'unsupported':
        return !supportedLevels(m)
      default:
        return true
    }
  })
})

const filterOptions = computed(() => [
  { value: 'all', label: '全部', count: models.value.length },
  {
    value: 'set',
    label: '已设置',
    count: models.value.filter((m) => m.level !== null && m.level !== undefined).length,
  },
  { value: 'locked', label: '已锁定', count: models.value.filter((m) => m.effectiveLocked).length },
  { value: 'unsupported', label: '不支持', count: models.value.filter((m) => !supportedLevels(m)).length },
])

const dirtyCount = computed(() => models.value.filter(isDirty).length)

function levelLabel(name: string | null | undefined): string {
  if (!name) return '默认'
  return `${THINKING_LEVEL_LABELS[name] ?? name} (${name})`
}

function chipLabel(code: number): string {
  return THINKING_LEVEL_NAMES[code] ?? String(code)
}

/** 下拉框选项：仅列出该模型目录声明的档位。 */
function selectOptions(m: ThinkingLevelModel) {
  const inherited = m.source === 'profile' ? `遵循档案 (${levelLabel(m.effectiveLevel)})` : '遵循模型默认'
  return [
    { value: INHERIT, label: inherited },
    ...m.supportedLevels.map((code) => ({
      value: chipLabel(code),
      label: levelLabel(chipLabel(code)),
    })),
  ]
}

function setLevel(m: ThinkingLevelModel, value: string) {
  const d = draftOf(m)
  drafts.value.set(m.id, { ...d, level: value })
}

function toggleLocked(m: ThinkingLevelModel) {
  const d = draftOf(m)
  drafts.value.set(m.id, { ...d, locked: !d.locked })
}

function resetRow(m: ThinkingLevelModel) {
  drafts.value.set(m.id, { level: m.level ?? INHERIT, locked: m.locked ?? m.effectiveLocked })
}

function resetAll() {
  drafts.value = new Map()
}

function applyPayload(payload: Awaited<ReturnType<typeof systemApi.getThinkingLevelsConfig>>) {
  models.value = payload.models
  unlisted.value = payload.unlisted
  drafts.value = new Map()
}

async function loadConfig(force = false) {
  if (force) refreshing.value = true
  else loading.value = true
  try {
    const res = await systemApi.getThinkingLevelsConfig(force)
    applyPayload(res)
    if (force) toast.success(`已刷新模型目录，共 ${res.models.length} 个模型`)
  } catch (err: unknown) {
    toast.error(errorMessage(err, '获取思考强度设置失败'))
  } finally {
    loading.value = false
    refreshing.value = false
  }
}

async function handleSave() {
  const dirty = models.value.filter(isDirty)
  if (dirty.length === 0) return
  saving.value = true
  try {
    const entries: { model: string; level?: string | null; locked?: boolean }[] = dirty.map((m) => {
      const d = drafts.value.get(m.id)!
      const entry: { model: string; level?: string | null; locked?: boolean } = { model: m.id }
      if (d.level !== (m.level ?? INHERIT)) entry.level = d.level === INHERIT ? null : d.level
      if (d.locked !== (m.locked ?? m.effectiveLocked)) entry.locked = d.locked
      return entry
    })
    const res = await systemApi.updateThinkingLevelsConfig({ models: entries })
    applyPayload(res)
    toast.success(`已保存 ${entries.length} 个模型的思考强度设置`)
  } catch (err: unknown) {
    toast.error(errorMessage(err, '保存思考强度设置失败'))
    // 保存失败后重新拉取，避免草稿与服务端状态脱节。
    void loadConfig()
  } finally {
    saving.value = false
  }
}

onMounted(() => {
  void loadConfig()
})
usePageRefresh(() => loadConfig())
</script>

<template>
  <div class="bg-white border border-slate-200/90 rounded-xl p-5 shadow-2xs space-y-5">
    <!-- Card Header -->
    <div class="flex flex-col sm:flex-row sm:items-center justify-between gap-3 border-b border-slate-100 pb-4">
      <div class="flex items-center gap-2.5">
        <div class="w-8 h-8 rounded-lg bg-slate-900 text-brand-400 flex items-center justify-center shrink-0">
          <BrainCircuit class="w-4 h-4" />
        </div>
        <div>
          <h3 class="font-semibold text-slate-900 text-sm">
            思考强度设置 (Thinking Levels)
          </h3>
          <p class="text-[11px] text-slate-400 mt-0.5">
            按模型单独设置思考强度；开启锁定后忽略客户端传入的档位，始终按此处设置下发
          </p>
        </div>
      </div>

      <div class="flex items-center gap-2">
        <Button
          v-if="dirtyCount > 0"
          variant="ghost"
          size="sm"
          :disabled="saving"
          @click="resetAll"
        >
          <RotateCcw class="w-3.5 h-3.5" />
          <span>撤销</span>
        </Button>
        <Button
          variant="secondary"
          size="sm"
          :loading="refreshing"
          :disabled="saving"
          title="跳过缓存，立即向上游重新拉取模型列表与各模型支持的档位"
          @click="loadConfig(true)"
        >
          <RefreshCw class="w-3.5 h-3.5" />
          <span>刷新</span>
        </Button>
        <Button
          variant="primary"
          size="sm"
          :loading="saving || loading"
          :disabled="dirtyCount === 0"
          @click="handleSave"
        >
          <Save class="w-3.5 h-3.5" />
          <span>{{ dirtyCount > 0 ? `保存更改 (${dirtyCount})` : '保存' }}</span>
        </Button>
      </div>
    </div>

    <!-- 说明 -->
    <div
      class="p-3 bg-brand-50/60 border border-brand-200/70 rounded-lg flex items-start gap-2.5 text-xs text-slate-700 leading-relaxed"
    >
      <Info class="w-4 h-4 text-brand-600 shrink-0 mt-0.5" />
      <div>
        列表来自上游模型目录（每 10 分钟自动同步），新上架的模型会自动出现，无需手动添加。
        「可用档位」由上游声明；「遵循档案 / 默认」表示不在模型级覆盖，沿用
        <code class="font-mono px-1 py-0.5 rounded bg-white border border-brand-200/70 text-brand-700">模型与协议规则</code>
        中命中的档案档位或模型默认档。
      </div>
    </div>

    <!-- 不在目录中的已配置模型 -->
    <div
      v-if="unlisted.length > 0"
      class="p-3 bg-amber-50/80 border border-amber-200/80 rounded-lg flex items-start gap-2.5 text-xs text-amber-900 leading-relaxed"
    >
      <Info class="w-4 h-4 text-amber-600 shrink-0 mt-0.5" />
      <div>
        以下模型已保存设置但不在当前目录中（配置仍保留，重新上架后自动恢复显示）：
        <span
          v-for="id in unlisted"
          :key="id"
          class="inline-block ml-1 px-1.5 py-0.5 rounded bg-white border border-amber-200/80 font-mono"
        >{{ id }}</span>
      </div>
    </div>

    <!-- Toolbar -->
    <div class="flex flex-col sm:flex-row sm:items-center justify-between gap-3">
      <SegmentedControl
        v-model="filter"
        :options="filterOptions"
        size="sm"
        variant="light"
      />
      <div class="relative sm:w-72">
        <Search class="w-3.5 h-3.5 text-slate-400 absolute left-3 top-1/2 -translate-y-1/2" />
        <input
          v-model="searchKeyword"
          type="text"
          placeholder="搜索模型 ID 或名称…"
          class="w-full pl-8 pr-3 py-1.5 text-xs bg-white border border-slate-200 rounded-lg font-mono focus:outline-none focus:ring-2 focus:ring-brand-500/20 focus:border-brand-500 transition-all"
        >
      </div>
    </div>

    <!-- Table -->
    <div class="border border-slate-200 rounded-xl overflow-hidden">
      <div class="overflow-x-auto">
        <table class="w-full text-xs">
          <thead>
            <tr class="bg-slate-50/80 text-left text-[11px] font-semibold text-slate-500 uppercase tracking-wider">
              <th class="px-3 py-2.5">
                模型
              </th>
              <th class="px-3 py-2.5">
                可用档位
              </th>
              <th class="px-3 py-2.5 w-56">
                思考强度
              </th>
              <th class="px-3 py-2.5 w-28">
                锁定
              </th>
              <th class="px-3 py-2.5 w-48">
                当前生效
              </th>
              <th class="px-3 py-2.5 w-16" />
            </tr>
          </thead>
          <tbody class="divide-y divide-slate-100">
            <tr v-if="filteredModels.length === 0">
              <td
                colspan="6"
                class="px-3 py-8 text-center text-slate-400"
              >
                {{ loading ? '加载模型目录中…' : '无匹配模型' }}
              </td>
            </tr>
            <tr
              v-for="m in filteredModels"
              :key="m.id"
              class="transition-colors"
              :class="{ 'bg-brand-50/30': isDirty(m) }"
            >
              <!-- 模型 -->
              <td class="px-3 py-2.5 align-top">
                <div class="flex items-center gap-1.5 min-w-0">
                  <span class="font-mono font-medium text-slate-900 truncate">{{ m.id }}</span>
                  <span
                    v-if="m.isImageModel || m.isVideoModel || m.isAudioModel"
                    class="shrink-0 px-1.5 py-px rounded text-[10px] font-semibold bg-slate-100 text-slate-500 border border-slate-200"
                  >
                    {{ m.isImageModel ? '生图' : m.isVideoModel ? '视频' : '语音' }}
                  </span>
                </div>
                <div class="text-[11px] text-slate-400 truncate mt-0.5">
                  {{ m.displayName }}
                </div>
              </td>

              <!-- 可用档位 -->
              <td class="px-3 py-2.5 align-top">
                <div
                  v-if="supportedLevels(m)"
                  class="flex flex-wrap gap-1"
                >
                  <span
                    v-for="code in m.supportedLevels"
                    :key="code"
                    class="inline-flex items-center gap-1 px-1.5 py-px rounded border text-[10px] font-mono"
                    :class="code === m.defaultLevel
                      ? 'bg-emerald-50 text-emerald-700 border-emerald-200/80'
                      : 'bg-white text-slate-600 border-slate-200'"
                    :title="code === m.defaultLevel ? '上游浏览器默认档位' : ''"
                  >
                    {{ chipLabel(code) }}
                    <span
                      v-if="code === m.defaultLevel"
                      class="text-emerald-600"
                    >●</span>
                  </span>
                </div>
                <span
                  v-else
                  class="text-slate-400"
                >不支持思考档位</span>
              </td>

              <!-- 思考强度 -->
              <td class="px-3 py-2.5 align-top">
                <select
                  v-if="supportedLevels(m)"
                  :value="draftOf(m).level"
                  class="w-full px-2 py-1.5 text-xs bg-white border rounded-lg focus:outline-none focus:ring-2 focus:ring-brand-500/20 focus:border-brand-500 transition-all cursor-pointer"
                  :class="isDirty(m) ? 'border-brand-400' : 'border-slate-200'"
                  @change="setLevel(m, ($event.target as HTMLSelectElement).value)"
                >
                  <option
                    v-for="opt in selectOptions(m)"
                    :key="opt.value"
                    :value="opt.value"
                  >
                    {{ opt.label }}
                  </option>
                </select>
                <span
                  v-else
                  class="text-slate-400"
                >—</span>
              </td>

              <!-- 锁定 -->
              <td class="px-3 py-2.5 align-top">
                <div
                  v-if="supportedLevels(m)"
                  class="flex items-center gap-1.5"
                >
                  <button
                    type="button"
                    role="switch"
                    :aria-checked="draftOf(m).locked"
                    :disabled="!draftOf(m).level && !m.effectiveLevel"
                    class="relative inline-flex h-4.5 w-8 shrink-0 cursor-pointer rounded-full border-2 border-transparent transition-colors duration-200 ease-in-out focus:outline-none disabled:cursor-not-allowed disabled:opacity-40"
                    :class="draftOf(m).locked ? 'bg-brand-600' : 'bg-slate-300'"
                    :title="draftOf(m).level || m.effectiveLevel
                      ? '锁定后忽略客户端传入的档位'
                      : '请先选择档位'"
                    @click="toggleLocked(m)"
                  >
                    <span
                      class="pointer-events-none inline-block h-3.5 w-3.5 transform rounded-full bg-white shadow-2xs transition duration-200 ease-in-out"
                      :class="draftOf(m).locked ? 'translate-x-3.5' : 'translate-x-0'"
                    />
                  </button>
                  <Lock
                    v-if="m.locked === null && m.effectiveLocked && !isDirty(m)"
                    class="w-3 h-3 text-slate-300"
                  />
                </div>
                <span
                  v-else
                  class="text-slate-400"
                >—</span>
              </td>

              <!-- 当前生效 -->
              <td class="px-3 py-2.5 align-top">
                <div class="flex flex-col gap-0.5">
                  <span class="text-slate-700">
                    {{ m.effectiveLevel ? levelLabel(m.effectiveLevel) : '模型默认' }}
                    <Lock
                      v-if="m.effectiveLocked"
                      class="inline w-3 h-3 text-brand-600 -mt-px"
                    />
                  </span>
                  <span class="text-[10px] text-slate-400">
                    来源：
                    <template v-if="m.source === 'model'">本模型</template>
                    <template v-else-if="m.source === 'profile'">模型档案</template>
                    <template v-else>模型默认</template>
                  </span>
                </div>
              </td>

              <!-- 行操作 -->
              <td class="px-3 py-2.5 align-top text-right">
                <button
                  v-if="isDirty(m)"
                  type="button"
                  class="text-[11px] text-slate-400 hover:text-slate-700 cursor-pointer"
                  title="撤销此行的未保存更改"
                  @click="resetRow(m)"
                >
                  撤销
                </button>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
    </div>
  </div>
</template>
