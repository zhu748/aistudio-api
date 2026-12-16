<script setup lang="ts">
import { computed, onMounted, onScopeDispose, ref, shallowRef, watch } from 'vue'
import { useSettingsCardReady, useSettingsTable } from '@/composables/settingsReturn.ts'
import { systemApi } from '@/api/system.ts'
import type { ThinkingLevelModel, ThinkingLevelsConfig } from '@/types/system.ts'
import { chipLabel, useThinkingLevelDrafts } from './useThinkingLevelDrafts.ts'
import { useToastStore } from '@/stores/toast.ts'
import SettingsCardHeader from './SettingsCardHeader.vue'
import Button from '@/components/ui/Button.vue'
import SegmentedControl from '@/components/ui/SegmentedControl.vue'
import { THINKING_LEVEL_LABELS } from '@/components/config/schema.ts'
import { BrainCircuit, RefreshCw, Save, Search, Info, RotateCcw, Lock } from 'lucide-vue-next'
import { errorMessage } from '@/utils/errors.ts'
import { refreshSuperseded, usePageRefresh } from '@/composables/usePageRefresh.ts'
import { useThinkingWrites } from '@/stores/thinkingWrites.ts'
import { ApiError, getTokenGeneration } from '@/api/client.ts'
import { useSettingsRead } from '@/composables/useSettingsRead.ts'
import { useReadOwner } from '@/composables/useReadOwner.ts'

const props = defineProps<{ visible: boolean; yamlWrites: number }>()
const emit = defineEmits<{ saved: [] }>()
const toast = useToastStore()

/** 下拉框「遵循档案 / 默认」的占位值（空串），与 null 档位区分。 */
const INHERIT = ''

const readFailed = ref(false)
const reading = ref<'load' | 'refresh' | null>(null)
const session = getTokenGeneration()
const writes = useThinkingWrites()
const saving = computed(() => writes.pending?.session === session)
const setLevelTable = useSettingsTable('thinking')
// The directory and unlisted overrides are one immutable server snapshot, not drafts.
const snapshot = shallowRef<ThinkingLevelsConfig | null>(null)
useSettingsCardReady(() => readFailed.value ? false : snapshot.value ? true : undefined)
const models = computed(() => snapshot.value?.models ?? [])
// Choosing the displayed baseline is still an edit while that baseline may be stale.
const drafts = useThinkingLevelDrafts(() => saving.value || !!reading.value || readFailed.value)
const { level, locked, isDirty, resetRow, resetAll } = drafts
const searchKeyword = ref('')
const filter = ref<'all' | 'set' | 'locked' | 'unsupported'>('all')

const supportedLevels = (m: ThinkingLevelModel) => m.supportedLevels.length > 0

// 没有具名档位时仍可解除现有锁（含仅锁预算）或撤回本次选择。
function canToggleLock(m: ThinkingLevelModel) {
  return !!(level.value(m) || m.effectiveLevel || locked.value(m) || locked.dirty(m))
}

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
        return m.effectiveLocked || locked.dirty(m)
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
// The PUT has no revision guard. Never submit from an unread or stale snapshot.
const canSave = computed(() => !!snapshot.value && !saving.value && !reading.value && !readFailed.value && dirtyCount.value > 0)

function levelLabel(name: string | null | undefined): string {
  if (!name) return '默认'
  return `${THINKING_LEVEL_LABELS[name] ?? name} (${name})`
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

const reads = useReadOwner()
let active = true
const current = () => active && session === getTokenGeneration()
onScopeDispose(() => { active = false })

// Validate the entire response before replacing any rows or consuming submitted
// edits. Unknown integer codes and older configured names remain displayable.
function accept(payload: ThinkingLevelsConfig & { ok?: boolean }, saved = false) {
  const ids = new Set<string>()
  const validRow = (m: ThinkingLevelModel) => {
    if (typeof m?.id !== 'string') return false
    const id = m.id.trim().replace(/^models\//, '').toLowerCase()
    if (!id || ids.has(id)) return false
    ids.add(id)
    return typeof m.displayName === 'string' &&
      Array.isArray(m.supportedLevels) && m.supportedLevels.every(Number.isSafeInteger) &&
      new Set(m.supportedLevels).size === m.supportedLevels.length &&
      (m.defaultLevel === null || Number.isSafeInteger(m.defaultLevel)) &&
      (m.level === null || typeof m.level === 'string') &&
      (m.locked === null || typeof m.locked === 'boolean') &&
      (m.effectiveLevel === null || typeof m.effectiveLevel === 'string') &&
      typeof m.effectiveLocked === 'boolean' && ['model', 'profile', 'default'].includes(m.source) &&
      typeof m.isImageModel === 'boolean' && typeof m.isVideoModel === 'boolean' && typeof m.isAudioModel === 'boolean'
  }
  if (!Array.isArray(payload?.models) || !Array.isArray(payload.unlisted) ||
    ((saved || 'ok' in payload) && payload.ok !== true) ||
    !payload.unlisted.every(id => typeof id === 'string') || new Set(payload.unlisted).size !== payload.unlisted.length ||
    !payload.models.every(validRow)) {
    throw new Error(saved ? '保存回执不完整，正在重新读取思考强度设置' : '思考强度设置响应不完整')
  }
  if (saved) drafts.settle(true)
  snapshot.value = payload
  drafts.receive(payload.models)
  readFailed.value = false
}

let queued = false
async function loadConfig(sameVisit: () => boolean, force: boolean) {
  if (!current()) return refreshSuperseded
  const signal = reads.begin()
  if (!signal) return refreshSuperseded
  const owns = () => current() && reads.owns(signal)
  reading.value = force ? 'refresh' : 'load'
  try {
    // A new page can render immediately. Subsequent reads wait for the PUT
    // and can serve as its verification, even across category switches.
    const pending = writes.pending
    const wait = pending?.session === session && (snapshot.value || readFailed.value) ? pending.done : undefined
    queued = !!wait
    if (wait) await wait
    if (!owns()) return refreshSuperseded
    const res = await systemApi.getThinkingLevelsConfig(force, signal)
    if (!owns()) return refreshSuperseded
    accept(res)
    if (force && props.visible && sameVisit()) toast.success(`已读取模型目录，共 ${res.models.length} 个模型`)
    return true
  } catch (err: unknown) {
    if (!owns()) return refreshSuperseded
    readFailed.value = true
    if (props.visible && sameVisit()) toast.error(errorMessage(err, '获取思考强度设置失败'))
    return false
  } finally {
    if (owns()) {
      queued = false
      reading.value = null
    }
    reads.finish(signal)
  }
}

async function handleSave() {
  if (!current() || !props.visible || !canSave.value) return
  const payload = drafts.submit(models.value)
  if (!payload.models.length) return
  try {
    const request = systemApi.updateThinkingLevelsConfig(payload)
    writes.pending = { session, done: request.then(() => {}, () => {}) }
    const res = await request
    if (session !== getTokenGeneration()) return
    if (!active) {
      writes.revision++
      return
    }
    accept(res, true)
    emit('saved')
    toast.success(`已保存 ${payload.models.length} 个模型的思考强度设置`)
  } catch (err: unknown) {
    if (session !== getTokenGeneration()) return
    const uncertain = !(err instanceof ApiError) || err.status === 0 || err.status === 408 || err.status >= 500
    if (uncertain) writes.revision++
    if (!active) return
    drafts.settle(false)
    if (uncertain) toast.warning('未能确认保存结果，请核对思考强度设置')
    else {
      toast.error(errorMessage(err, '保存思考强度设置失败'))
      // The server may have rejected a choice no longer available in the directory.
      if (!reading.value) void reconcile()
    }
  } finally {
    if (writes.pending?.session === session) writes.pending = null
  }
}

const { refresh, reconcile, force } = useSettingsRead(() => props.visible, loadConfig)
onMounted(() => { void refresh() })
usePageRefresh(() => props.visible ? refresh(saving.value) : undefined)
watch([() => writes.revision, saving], ([revision, busy], [previous]) => {
  if (revision !== previous) {
    if (!queued) void reconcile()
  } else if (!busy && !reading.value && !readFailed.value) {
    // A definite rejection leaves the baseline intact. Retire any no-op edits.
    drafts.receive(models.value)
  }
})
// YAML edits can change effective values even when the card is hidden.
watch(() => props.yamlWrites, reconcile)
</script>

<template>
  <div class="surface-card rounded-2xl p-4 sm:p-5 space-y-5">
    <!-- Card Header -->
    <SettingsCardHeader
      title="思考强度设置 (Thinking Levels)"
      description="按模型单独设置思考强度；锁定生效后忽略客户端传入的档位，以「当前生效」栏为准"
      :icon="BrainCircuit"
    >
      <template #actions>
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
          :loading="reading === 'refresh'"
          :disabled="saving || !!reading"
          title="跳过缓存，立即向上游重新拉取模型列表与各模型支持的档位"
          @click="force"
        >
          <RefreshCw class="w-3.5 h-3.5" />
          <span>刷新</span>
        </Button>
        <Button
          variant="primary"
          size="sm"
          :loading="saving"
          :disabled="!canSave"
          @click="handleSave"
        >
          <Save class="w-3.5 h-3.5" />
          <span>{{ dirtyCount > 0 ? `保存更改 (${dirtyCount})` : '保存' }}</span>
        </Button>
      </template>
    </SettingsCardHeader>

    <div
      v-if="readFailed"
      :role="reading ? 'status' : 'alert'"
      class="flex flex-wrap items-center justify-between gap-2 rounded-lg border border-amber-200 bg-amber-50 p-3 text-xs leading-relaxed text-amber-900"
    >
      <p v-if="reading">
        正在重新读取思考强度设置…{{ snapshot ? '暂时显示上次读取的目录。' : '' }}
      </p>
      <p v-else>
        读取思考强度设置失败。{{ snapshot ? '下方是上次读取的目录，已保留本页修改。请重新读取并核对后再保存。' : '尚未取得模型目录。' }}
        也可使用顶部刷新按钮重试。
      </p>
      <Button
        size="xs"
        :loading="!!reading"
        :disabled="saving"
        @click="refresh()"
      >
        重试读取
      </Button>
    </div>
    <p
      v-else-if="saving && snapshot"
      role="status"
      class="text-xs text-slate-600"
    >
      正在保存思考强度设置。可继续编辑，保存结束后请核对当前生效值。
    </p>
    <p
      v-else-if="reading || !snapshot"
      role="status"
      class="text-xs text-slate-600"
    >
      {{ snapshot ? '正在核对思考强度设置，暂时显示上次读取的目录。' : '正在读取模型目录…' }}
    </p>

    <!-- The last child during the read gains a margin when the table mounts.
         Do not animate it after restoring the scroll position, even with reduced motion. -->
    <div
      class="transition-none p-3 bg-brand-50/60 border border-brand-200/70 rounded-lg flex items-start gap-2.5 text-xs text-slate-700 leading-relaxed"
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
      v-if="snapshot?.unlisted.length"
      class="p-3 bg-amber-50/80 border border-amber-200/80 rounded-lg flex items-start gap-2.5 text-xs text-amber-900 leading-relaxed"
    >
      <Info class="w-4 h-4 text-amber-600 shrink-0 mt-0.5" />
      <div>
        以下模型已保存设置但不在当前目录中（配置仍保留，重新上架后自动恢复显示）：
        <span
          v-for="id in snapshot.unlisted"
          :key="id"
          class="inline-block ml-1 px-1.5 py-0.5 rounded bg-white border border-amber-200/80 font-mono"
        >{{ id }}</span>
      </div>
    </div>

    <!-- Toolbar -->
    <div
      v-if="snapshot"
      class="flex flex-col sm:flex-row sm:items-center justify-between gap-3"
    >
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
    <div
      v-if="snapshot"
      class="border border-slate-200 rounded-xl overflow-hidden"
    >
      <div
        :ref="setLevelTable"
        class="overflow-x-auto"
      >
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
                {{ models.length ? '无匹配模型' : '目录中暂无模型' }}
              </td>
            </tr>
            <!-- Server rows are replaced, not mutated. Include every displayed draft value, even paused choices. -->
            <tr
              v-for="m in filteredModels"
              :key="m.id"
              v-memo="[m, level.value(m), level.paused(m), locked.value(m), drafts.edited(m)]"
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
                  :value="level.value(m)"
                  class="w-full px-2 py-1.5 text-xs bg-white border rounded-lg focus:outline-none focus:ring-2 focus:ring-brand-500/20 focus:border-brand-500 transition-all cursor-pointer"
                  :class="isDirty(m) ? 'border-brand-400' : 'border-slate-200'"
                  @change="level.set(m, ($event.target as HTMLSelectElement).value)"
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
                <p
                  v-if="level.paused(m)"
                  class="mt-1 text-[10px] text-amber-700"
                >
                  原选档位 {{ level.paused(m) }} 暂不可用，不会提交。
                </p>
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
                    :aria-checked="locked.value(m)"
                    :disabled="!canToggleLock(m)"
                    class="relative inline-flex h-4.5 w-8 shrink-0 cursor-pointer rounded-full border-2 border-transparent transition-colors duration-200 ease-in-out focus:outline-none disabled:cursor-not-allowed disabled:opacity-40"
                    :class="locked.value(m) ? 'bg-brand-600' : 'bg-slate-300'"
                    :title="locked.value(m) ? '取消锁定' : canToggleLock(m) ? '设置锁定' : '请先选择档位'"
                    @click="locked.set(m, !locked.value(m))"
                  >
                    <span
                      class="pointer-events-none inline-block h-3.5 w-3.5 transform rounded-full bg-white shadow-2xs transition duration-200 ease-in-out"
                      :class="locked.value(m) ? 'translate-x-3.5' : 'translate-x-0'"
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
                  <span
                    v-if="(m.level && !m.effectiveLevel) || (m.locked && !m.effectiveLocked)"
                    class="text-[10px] text-amber-700"
                  >已保存的档位或锁定未生效</span>
                </div>
              </td>

              <!-- 行操作 -->
              <td class="px-3 py-2.5 align-top text-right">
                <button
                  v-if="drafts.edited(m)"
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
